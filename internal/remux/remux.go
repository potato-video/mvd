// Package remux repackages an MKV's video and one of its audio tracks as
// HLS, in fragmented MP4 segments, for browsers that won't open MKV
// (Safari, and so iPhones and iPads). ffmpeg does it with -c copy, which
// decodes nothing, so it's light enough for the router. One remux runs at
// a time, a couple of minutes ahead of the player at most, writing to the
// cache folder on the drive.
//
// The playlist is made here, from the file's keyframes (mkv.go), so it's
// whole from the start; ffmpeg cuts a segment at every keyframe, so
// segment N always starts at keyframe N. A seek past what ffmpeg has made
// starts it again there: with the original timestamps kept (-copyts) and
// each fragment's time absolute (frag_discont), what it makes then is what
// it would have made reading through.
package remux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Source is what to remux: a file, and which of its audio tracks (by
// position among them; -1 for none).
type Source struct {
	Path  string
	Audio int
	Codec string // the video's: h264, hevc (tagged hvc1, which Apple wants, in place of MKV's none)
	FPS   string // its frame rate, "24000/1001", for timing it without a decoder
}

func (s Source) key() string { return s.Path + "\x00" + strconv.Itoa(s.Audio) }

// ErrBusy is a remux asked for while someone else's is running.
var ErrBusy = errors.New("another remux is running; try again when it's finished")

// Manager runs the remuxes, one at a time.
type Manager struct {
	FFmpeg string // its path
	Dir    string // where segments go: on the drive, never /tmp (RAM on OpenWRT)

	Idle   time.Duration // a remux nobody's asked anything of for this long is stopped
	Ahead  float64       // seconds ffmpeg may get ahead of the player before it's paused
	Behind float64       // seconds of segments kept behind the player
	Wait   time.Duration // how long a request waits for its segment

	mu  sync.Mutex
	cur *session

	inputArgs []string // for tests: "-readrate", to slow it down

	decodersOnce sync.Once
	decoders     map[string]bool // the video codecs this ffmpeg can decode in software
	setts        bool            // whether it has the setts bitstream filter
}

// New makes a manager for ffmpeg at path, keeping its segments in dir,
// which it empties.
func New(ffmpeg, dir string) *Manager {
	os.RemoveAll(dir) // what an earlier run left
	return &Manager{FFmpeg: ffmpeg, Dir: dir, Idle: 2 * time.Minute, Ahead: 120, Behind: 120, Wait: 30 * time.Second}
}

// FFmpeg is ffmpeg's path, "" when it isn't on the PATH.
func FFmpeg() string {
	p, _ := exec.LookPath("ffmpeg")
	return p
}

// session is one source being remuxed, by one owner.
type session struct {
	m     *Manager
	src   Source
	owner string
	ix    *Index
	dir   string

	mu      sync.Mutex
	run     *run      // ffmpeg as it is now; nil when not running
	asked   int       // the segment last asked for
	asks    int       // requests so far: only the latest may start ffmpeg again
	used    time.Time // when it was last asked for anything
	failed  error     // set when ffmpeg can't do this file
	stopped bool
	init    bool // init.mp4 is in place, whole
}

// run is one ffmpeg, from one segment on.
type run struct {
	cmd     *exec.Cmd
	from    int   // the segment it started at
	made    int   // the last segment it has finished
	listed  int   // the last segment of ffmpeg's playlist checked against ours
	read    int64 // how far into ffmpeg's playlist that is
	paused  bool  // stopped with SIGSTOP, for being far enough ahead
	exited  chan struct{}
	err     error // how it exited, once exited is closed
	killing atomic.Bool
	stderr  *tail
}

// done says whether ffmpeg has exited.
func (r *run) done() bool {
	select {
	case <-r.exited:
		return true
	default:
		return false
	}
}

// Playlist starts remuxing src for owner, from t seconds in, if it isn't
// already, and returns its playlist. A remux of something else by another
// owner is ErrBusy, unless it's gone idle; one by the same owner is
// stopped, since they've moved on.
func (m *Manager) Playlist(src Source, owner string, t float64, base, query string) ([]byte, error) {
	s, err := m.session(src, owner, true)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used = time.Now()
	if s.failed != nil {
		return nil, s.failed
	}
	if s.run == nil {
		n := s.ix.Segment(t)
		s.asked = n
		if err := s.start(n); err != nil {
			return nil, err
		}
	}
	return s.ix.Playlist(base, query, t), nil
}

// File returns the path of init.mp4 or a segment ("00012.m4s") of src's
// remux once ffmpeg has made it, starting ffmpeg again where it's needed.
// It waits until ctx is done (the player gave up on it) at most.
func (m *Manager) File(ctx context.Context, src Source, owner, name string) (string, error) {
	s, err := m.session(src, owner, false)
	if err != nil {
		return "", err
	}
	n := -1
	if name != "init.mp4" {
		num, ok := segmentNumber(name)
		if !ok || num >= len(s.ix.Keyframes) {
			return "", os.ErrNotExist
		}
		n = num
	}
	return s.file(ctx, n)
}

// session finds src's session, making one (reading the file's index) if
// make is set.
func (m *Manager) session(src Source, owner string, make bool) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.cur; s != nil {
		s.mu.Lock()
		stopped := s.stopped
		s.mu.Unlock()
		if stopped {
			m.cur = nil
		}
	}
	if s := m.cur; s != nil {
		if s.src.key() == src.key() && s.owner == owner {
			return s, nil
		}
		if !make {
			return nil, os.ErrNotExist // a playlist from before: reload it
		}
		s.mu.Lock()
		idle := time.Since(s.used) >= m.Idle
		s.mu.Unlock()
		if s.owner != owner && !idle {
			return nil, ErrBusy
		}
		s.stop()
		m.cur = nil
	}
	if !make {
		return nil, os.ErrNotExist
	}
	ix, err := ReadIndex(src.Path)
	if err != nil {
		return nil, err
	}
	s := &session{m: m, src: src, owner: owner, ix: ix, dir: filepath.Join(m.Dir, "now"), used: time.Now()}
	os.RemoveAll(s.dir)
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, err
	}
	m.cur = s
	go s.watch()
	return s, nil
}

// Stop stops whatever's running, for the server shutting down.
func (m *Manager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cur != nil {
		m.cur.stop()
		m.cur = nil
	}
}

// Running says whether a remux is running, for the status.
func (m *Manager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cur != nil
}

// segmentNumber reads "00012.m4s": five digits or more, as %05d writes them.
func segmentNumber(name string) (int, bool) {
	num, ok := strings.CutSuffix(name, ".m4s")
	if !ok || len(num) < 5 {
		return 0, false
	}
	for _, c := range num {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(num)
	return n, err == nil
}

func (s *session) segPath(n int) string {
	if n < 0 {
		return filepath.Join(s.dir, "init.mp4")
	}
	return filepath.Join(s.dir, fmt.Sprintf("%05d.m4s", n))
}

// file waits for segment n (-1 for init.mp4), starting ffmpeg there if
// it isn't on its way. A request that isn't the latest only waits: after a
// seek, the player's request from before mustn't start ffmpeg back there.
func (s *session) file(ctx context.Context, n int) (string, error) {
	path := s.segPath(n)
	deadline := time.Now().Add(s.m.Wait)
	s.mu.Lock()
	s.used = time.Now()
	if n >= 0 {
		s.asked = n
	}
	s.asks++
	me := s.asks
	for {
		if s.failed != nil {
			err := s.failed
			s.mu.Unlock()
			return "", err
		}
		if s.stopped {
			s.mu.Unlock()
			return "", os.ErrNotExist
		}
		r := s.run
		if _, err := os.Stat(path); err == nil {
			// Not one ffmpeg's playlist says is somewhere else.
			if r == nil || n <= r.listed || n < r.from || s.checked(r) {
				s.mu.Unlock()
				return path, nil
			}
			continue
		}
		var coming bool
		switch {
		case r == nil || r.done():
		case n < 0:
			coming = true
		default:
			// ffmpeg hasn't passed it, and will be there soon.
			at := max(r.made, r.from)
			coming = n > r.made && n >= r.from && s.ix.Keyframes[n]-s.ix.Keyframes[at] < 30
		}
		switch {
		case !coming && me == s.asks:
			start := n
			if n < 0 {
				start = s.asked
			}
			if err := s.start(start); err != nil {
				s.mu.Unlock()
				return "", err
			}
		case coming && r.paused:
			r.resume()
		}
		if time.Now().After(deadline) {
			s.mu.Unlock()
			return "", errors.New("ffmpeg is taking too long")
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		s.mu.Lock()
	}
}

// start runs ffmpeg from segment n, stopping the one running. With s.mu
// held.
func (s *session) start(n int) error {
	if s.run != nil {
		s.run.kill()
		s.run = nil
	}
	tmps, _ := filepath.Glob(filepath.Join(s.dir, "*.tmp"))
	for _, t := range tmps {
		os.Remove(t)
	}
	os.Remove(filepath.Join(s.dir, "ffmpeg.m3u8")) // the last run's, read from the start
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error"}
	if n > 0 {
		args = append(args, "-seek_timestamp", "1", "-ss", strconv.FormatFloat(s.ix.seekTo(n), 'f', 3, 64))
	}
	args = append(args, s.m.inputArgs...)
	args = append(args, "-i", s.src.Path, "-map", "0:v:0")
	if s.src.Audio >= 0 {
		args = append(args, "-map", "0:a:"+strconv.Itoa(s.src.Audio))
	}
	args = append(args, "-c", "copy")
	if s.src.Codec == "hevc" {
		args = append(args, "-tag:v", "hvc1")
	}
	segOpts := "movflags=+frag_discont"
	if f := s.m.retime(s.src, s.ix.Ticks); f != "" {
		// setts's TB is the MKV's time base, but ffmpeg 5.1 gives it packets
		// in the MP4's, which the MP4 muxer picks itself (1/16000 for
		// 1/1000): they must be the same, or a frame's 16 times too short.
		args = append(args, "-bsf:v", f)
		segOpts += ":video_track_timescale=" + strconv.FormatInt(s.ix.Ticks, 10)
	}
	args = append(args, "-copyts", "-avoid_negative_ts", "disabled",
		"-f", "hls", "-hls_segment_type", "fmp4", "-hls_time", "0.001", // a segment at every keyframe
		"-hls_list_size", "0", "-hls_playlist_type", "event", "-hls_flags", "temp_file",
		"-start_number", strconv.Itoa(n),
		"-hls_segment_options", segOpts,
		// ffmpeg makes this when it starts and writes it when the first
		// segment's done: watch moves it to init.mp4 then.
		"-hls_fmp4_init_filename", "ffmpeg-init.mp4",
		"-hls_segment_filename", filepath.Join(s.dir, "%05d.m4s"),
		filepath.Join(s.dir, "ffmpeg.m3u8"))
	cmd := exec.Command(s.m.FFmpeg, args...)
	r := &run{cmd: cmd, from: n, made: n - 1, listed: n - 1, exited: make(chan struct{}), stderr: &tail{max: 4 << 10}}
	cmd.Stderr = r.stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	log.Printf("mvd: remuxing %s from segment %d of %d", filepath.Base(s.src.Path), n, len(s.ix.Keyframes))
	// If memory runs out, the kernel should kill this, cheap to start
	// again, before mvd or Transmission.
	os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", cmd.Process.Pid), []byte("1000"), 0)
	go func() {
		err := cmd.Wait()
		r.err = err
		close(r.exited)
		if err == nil || r.killing.Load() {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.run == r {
			log.Printf("mvd: remux of %s: ffmpeg: %v: %s", filepath.Base(s.src.Path), err, r.stderr.text())
			s.failed = fmt.Errorf("ffmpeg couldn't remux this file: %s", r.stderr.last())
		}
	}()
	s.run = r
	return nil
}

// MKV keeps when each frame is shown, not when it's decoded, and with
// B-frames the two differ. ffmpeg works the decode times out from how far
// the stream reorders frames, which it learns by decoding a few at the
// start. Without a decoder for the codec (OpenWRT's ffmpeg has no H.264 or
// HEVC decoder, which are patented) it learns only that there are
// B-frames, not how deep, and with x264's B-pyramid gets them wrong: the
// result won't play. So then the decode times are set from the frame rate:
// frame N is decoded at the first frame's time plus N-4 frames, which is
// never after it's shown for a reorder depth of up to 4, and is the same
// whichever keyframe ffmpeg starts at, for a constant frame rate.
const reorderFrames = 4

// retime is the setts filter that sets src's decode times, "" when ffmpeg
// can time it itself (or it can't be done). ticks is the file's
// timestamps' ticks a second, which the MP4's must be too.
func (m *Manager) retime(src Source, ticks int64) string {
	m.decodersOnce.Do(func() {
		m.decoders = map[string]bool{}
		out, _ := exec.Command(m.FFmpeg, "-hide_banner", "-decoders").Output()
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && strings.HasPrefix(f[0], "V") {
				m.decoders[f[1]] = true // h264, not h264_v4l2m2m
			}
		}
		bsfs, _ := exec.Command(m.FFmpeg, "-hide_banner", "-bsfs").Output()
		m.setts = strings.Contains("\n"+string(bsfs), "\nsetts\n")
	})
	if (src.Codec != "h264" && src.Codec != "hevc") || m.decoders[src.Codec] {
		return ""
	}
	num, den, ok := strings.Cut(src.FPS, "/")
	if !m.setts || !ok || atoi(num) <= 0 || atoi(den) <= 0 || ticks <= 0 || ticks > math.MaxUint32 {
		log.Printf("mvd: remux of %s: this ffmpeg can't decode %s, so it may get B-frames' timing wrong", filepath.Base(src.Path), src.Codec)
		return ""
	}
	// pts=PTS: setts sets both, the display times to the decode times as
	// they came in unless told to keep them.
	return fmt.Sprintf("setts=pts=PTS:dts=STARTPTS+floor((N-%d)*%s/(%s*TB)+0.5)", reorderFrames, den, num)
}

func atoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}

// watch keeps the session in step every so often: counts what ffmpeg has
// made, pauses it when it's far enough ahead, deletes segments well behind
// the player, and stops the session when it's idle.
func (s *session) watch() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	oldest := 0
	for range t.C {
		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			return
		}
		if time.Since(s.used) >= s.m.Idle {
			s.mu.Unlock()
			s.stop()
			s.m.mu.Lock()
			if s.m.cur == s {
				s.m.cur = nil
			}
			s.m.mu.Unlock()
			return
		}
		if r := s.run; r != nil {
			for r.made+1 < len(s.ix.Keyframes) {
				if _, err := os.Stat(s.segPath(r.made + 1)); err != nil {
					break
				}
				r.made++
			}
			if r.made >= r.from && !s.init {
				// A segment's done, so the init ffmpeg wrote before it is too.
				if os.Rename(filepath.Join(s.dir, "ffmpeg-init.mp4"), s.segPath(-1)) == nil {
					s.init = true
				}
			}
			if r.listed < r.made && !s.checked(r) {
				s.mu.Unlock()
				continue
			}
			if !r.done() && r.made >= r.from {
				ahead := s.ix.Keyframes[r.made] - s.ix.Keyframes[s.asked]
				switch {
				case !r.paused && ahead > s.m.Ahead:
					r.pause()
				case r.paused && ahead < s.m.Ahead/2:
					r.resume()
				}
			}
		}
		keep := s.ix.Segment(s.ix.Keyframes[s.asked] - s.ix.Keyframes[0] - s.m.Behind)
		for ; oldest < keep; oldest++ {
			os.Remove(s.segPath(oldest))
		}
		if keep < oldest {
			oldest = keep // a seek back
		}
		s.mu.Unlock()
	}
}

// checked checks ffmpeg's playlist so far, and stops it if it's not ours.
// With s.mu held.
func (s *session) checked(r *run) bool {
	err := s.check(r)
	if err == nil {
		return true
	}
	log.Printf("mvd: remux of %s: %v", filepath.Base(s.src.Path), err)
	s.failed = err
	r.kill()
	s.run = nil
	return false
}

// check reads what ffmpeg has added to its playlist since last time, and
// says whether each segment is the one ours has: segment N must be
// keyframe N, or the player's told one thing and given another. With s.mu
// held.
func (s *session) check(r *run) error {
	f, err := os.Open(filepath.Join(s.dir, "ffmpeg.m3u8"))
	if err != nil {
		return nil // not written yet
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() <= r.read {
		return nil
	}
	b := make([]byte, fi.Size()-r.read)
	if _, err := f.ReadAt(b, r.read); err != nil {
		return nil
	}
	length := -1.0
	for {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return nil // the rest's not written yet
		}
		line := strings.TrimSpace(string(b[:i]))
		b = b[i+1:]
		if d, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			d, _, _ = strings.Cut(d, ",")
			length, err = strconv.ParseFloat(d, 64)
			if err != nil {
				length = -1
			}
			continue
		}
		if length >= 0 && line != "" && !strings.HasPrefix(line, "#") {
			n, ok := segmentNumber(line)
			switch {
			case !ok || n >= len(s.ix.Keyframes):
				return fmt.Errorf("ffmpeg made %s, which isn't in the playlist (%d segments): it didn't cut where the file's index says", line, len(s.ix.Keyframes))
			// The last one's to wherever the file ends, which ffmpeg
			// and the file's header may not quite agree on.
			case n+1 < len(s.ix.Keyframes) && math.Abs(length-s.ix.length(n)) > 0.02:
				return fmt.Errorf("ffmpeg's segment %d is %.3f s, and the playlist's %.3f s: it didn't cut where the file's index says", n, length, s.ix.length(n))
			}
			r.listed = n
			length = -1
		}
		if length < 0 { // not between an #EXTINF and its segment
			r.read = fi.Size() - int64(len(b))
		}
	}
}

// stop kills ffmpeg and removes what it made.
func (s *session) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		s.run.kill()
		s.run = nil
	}
	s.stopped = true
	os.RemoveAll(s.dir)
}

// kill stops ffmpeg and waits for it to go.
func (r *run) kill() {
	if !r.done() {
		r.killing.Store(true)
		r.cmd.Process.Kill() // a stopped process too
		<-r.exited
	}
}

// tail keeps the last max bytes written to it: ffmpeg's last words.
type tail struct {
	b   []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tail) text() string { return string(t.b) }

// last is the last line written.
func (t *tail) last() string {
	b := t.b
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] == '\n' {
			return string(b[i+1:])
		}
	}
	return string(b)
}
