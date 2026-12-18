//go:build files

package server

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mvd/internal/upload"
)

// flaky drops every third piece on the floor, as a bad Wi-Fi connection
// would: some of it may have arrived, the client hears nothing.
type flaky struct {
	mu sync.Mutex
	n  int
}

func (f *flaky) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "PATCH" {
		f.mu.Lock()
		f.n++
		drop := f.n%3 == 0
		f.mu.Unlock()
		if drop {
			buf := make([]byte, 1000) // part of the piece gets there
			resp, err := http.DefaultTransport.RoundTrip(cutShort(r, buf))
			if err == nil {
				resp.Body.Close()
			}
			return nil, errors.New("connection reset")
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// cutShort sends only the first len(buf) bytes of r's body, as if the
// connection went.
func cutShort(r *http.Request, buf []byte) *http.Request {
	n, _ := r.Body.Read(buf)
	r2 := r.Clone(r.Context())
	r2.Body = &errAfter{data: buf[:n]}
	return r2
}

type errAfter struct{ data []byte }

func (e *errAfter) Read(p []byte) (int, error) {
	if len(e.data) == 0 {
		return 0, errors.New("gone")
	}
	n := copy(p, e.data)
	e.data = e.data[n:]
	return n, nil
}
func (e *errAfter) Close() error { return nil }

// lostDone lets every piece through, but loses the server's answer to the
// one that finishes a file, as a connection dropping just then would.
type lostDone struct{ lost int }

func (l *lostDone) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || r.Method != "PATCH" {
		return resp, err
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(b), `"done":true`) {
		l.lost++
		return nil, errors.New("connection reset")
	}
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return resp, nil
}

// When the answer to a file's last piece is lost, the server has it all and
// has filed it; asking where it got to says so, and the client counts it as
// sent rather than giving up on a file that's there.
func TestUploadClientLostDone(t *testing.T) {
	ts, dir := uploadServer(t)
	src := t.TempDir()
	for p, n := range map[string]int{"Dune (2021).mkv": 20000, "Show S01/Show.S01E01.mkv": 9000, "Show S01/Show.S01E01.en.srt": 200} {
		os.MkdirAll(filepath.Dir(filepath.Join(src, p)), 0o777)
		os.WriteFile(filepath.Join(src, p), bytes.Repeat([]byte("x"), n), 0o644)
	}
	items, err := upload.Plan([]string{filepath.Join(src, "Dune (2021).mkv"), filepath.Join(src, "Show S01")})
	if err != nil || len(items) != 3 {
		t.Fatalf("plan: %+v %v", items, err)
	}
	tr := &lostDone{}
	c := &upload.Client{Base: ts.hs.URL, HTTP: &http.Client{Transport: tr}, Piece: 7000, Wait: time.Millisecond}
	done := 0
	c.Progress = func(p upload.Progress) {
		if p.Done {
			done++
		}
	}
	for _, it := range items {
		if err := c.Send(it, "tv"); err != nil {
			t.Fatalf("send %s: %v", it.Name, err)
		}
	}
	if tr.lost != 3 || done != 3 {
		t.Errorf("%d answers lost, %d files done; want 3 and 3", tr.lost, done)
	}
	for _, p := range []string{"Dune (2021).mkv", "Show S01/Show.S01E01.mkv", "Show S01/Show.S01E01.en.srt"} {
		if _, err := os.Stat(filepath.Join(dir, "tv", p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

// damage flips a byte in every other piece, as a bad router or a cache
// might: the bytes all arrive, but not as sent.
type damage struct{ n, damaged int }

func (d *damage) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "PATCH" {
		if d.n++; d.n%2 == 1 {
			b, _ := io.ReadAll(r.Body)
			b[len(b)/2] ^= 0xff
			r = r.Clone(r.Context())
			r.Body = io.NopCloser(bytes.NewReader(b))
			d.damaged++
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A piece that arrives damaged doesn't match its checksum: the server
// throws it away and the client sends it again, so what's filed is what
// was sent.
func TestUploadClientDamaged(t *testing.T) {
	ts, dir := uploadServer(t)
	data := make([]byte, 20000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	src := filepath.Join(t.TempDir(), "Dune (2021).mkv")
	os.WriteFile(src, data, 0o644)
	items, _ := upload.Plan([]string{src})
	tr := &damage{}
	c := &upload.Client{Base: ts.hs.URL, HTTP: &http.Client{Transport: tr}, Piece: 7000, Wait: time.Millisecond}
	var notes []string
	c.Progress = func(p upload.Progress) {
		if p.Note != "" {
			notes = append(notes, p.Note)
		}
	}
	if err := c.Send(items[0], "movie"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "movies", "Dune (2021).mkv")); !bytes.Equal(got, data) {
		t.Errorf("filed %d bytes, not as sent", len(got))
	}
	if tr.damaged != 3 || len(notes) != 3 || !strings.Contains(notes[0], "damaged") {
		t.Errorf("%d damaged; notes %q", tr.damaged, notes)
	}
}

// lateLast sends the last piece whole but says the connection went, and
// holds the request open, so the server has every byte but hasn't filed
// the file yet when the client asks where it got to. It lets the request
// end when the client next does more than ask.
type lateLast struct {
	dir     string
	release chan struct{}
	held    bool
}

func (l *lateLast) RoundTrip(r *http.Request) (*http.Response, error) {
	if l.held && r.Method != "GET" {
		l.held = false
		close(l.release)
	}
	if r.Method != "PATCH" || l.release != nil {
		return http.DefaultTransport.RoundTrip(r)
	}
	l.release, l.held = make(chan struct{}), true
	data, _ := io.ReadAll(r.Body)
	r2 := r.Clone(r.Context())
	r2.ContentLength = -1 // chunked, so the server waits to hear it's ended
	r2.Body = io.NopCloser(io.MultiReader(bytes.NewReader(data), &waitFor{l.release}))
	go func() {
		if resp, err := http.DefaultTransport.RoundTrip(r2); err == nil {
			resp.Body.Close()
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		parts, _ := filepath.Glob(filepath.Join(l.dir, ".uploads", "*.part"))
		if len(parts) == 1 {
			if st, err := os.Stat(parts[0]); err == nil && st.Size() == int64(len(data)) {
				break
			}
		}
	}
	return nil, errors.New("connection reset")
}

type waitFor struct{ ch chan struct{} }

func (w *waitFor) Read([]byte) (int, error) { <-w.ch; return 0, io.EOF }

// When the server has all of a file but is still filing it as the client
// asks where it got to, the client waits to hear it's done, rather than
// counting it sent while it may not be (the filing could yet fail).
func TestUploadClientLateLast(t *testing.T) {
	ts, dir := uploadServer(t)
	src := filepath.Join(t.TempDir(), "Dune (2021).mkv")
	os.WriteFile(src, bytes.Repeat([]byte("x"), 5000), 0o644)
	items, err := upload.Plan([]string{src})
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	tr := &lateLast{dir: dir}
	defer func() {
		if tr.held {
			close(tr.release)
		}
	}()
	c := &upload.Client{Base: ts.hs.URL, HTTP: &http.Client{Transport: tr}, Wait: time.Millisecond}
	done := false
	c.Progress = func(p upload.Progress) { done = done || p.Done }
	if err := c.Send(items[0], "movie"); err != nil {
		t.Fatal(err)
	}
	if !done {
		t.Error("Send returned without hearing the file was done")
	}
	if _, err := os.Stat(filepath.Join(dir, "movies", "Dune (2021).mkv")); err != nil {
		t.Errorf("not filed when Send returned: %v", err)
	}
}

// The upload client (mvd upload) sends a file and a folder over a
// connection that keeps dropping, and they arrive whole; sent again, it
// all counts as in already.
func TestUploadClient(t *testing.T) {
	ts, dir := uploadServer(t)
	src := t.TempDir()
	mk := func(p string, n int) {
		os.MkdirAll(filepath.Dir(filepath.Join(src, p)), 0o777)
		os.WriteFile(filepath.Join(src, p), []byte(strings.Repeat(string(rune('a'+n%26)), n)), 0o644)
	}
	mk("Dune (2021).mkv", 50000)
	mk("Show S01/Show.S01E01.mkv", 30000)
	mk("Show S01/Subs/Show.S01E01.en.srt", 200)
	mk("Show S01/notes.txt", 10) // left behind
	mk("Show S01/.DS_Store", 10) // left behind
	items, err := upload.Plan([]string{filepath.Join(src, "Dune (2021).mkv"), filepath.Join(src, "Show S01")})
	if err != nil || len(items) != 3 {
		t.Fatalf("plan: %+v %v", items, err)
	}
	c := &upload.Client{Base: ts.hs.URL, HTTP: &http.Client{Transport: &flaky{}}, Piece: 7000, Wait: 10 * time.Millisecond}
	var notes []string
	c.Progress = func(p upload.Progress) {
		if p.Note != "" {
			notes = append(notes, p.Note)
		}
	}
	start := time.Now()
	for _, it := range items {
		if err := c.Send(it, "tv"); err != nil {
			t.Fatalf("send %s: %v", it.Name, err)
		}
	}
	if len(notes) == 0 {
		t.Error("never had to retry: the test isn't testing that")
	}
	if time.Since(start) > 30*time.Second {
		t.Errorf("slow: %s", time.Since(start))
	}
	for _, p := range []string{"Dune (2021).mkv", "Show S01/Show.S01E01.mkv", "Show S01/Subs/Show.S01E01.en.srt"} {
		want, _ := os.ReadFile(filepath.Join(src, p))
		got, err := os.ReadFile(filepath.Join(dir, "tv", p))
		if err != nil || string(got) != string(want) {
			t.Errorf("%s: %v, %d of %d bytes", p, err, len(got), len(want))
		}
	}
	// Sent again, it's all in already: nothing goes twice.
	if upload.GroupID(items[1:]) != items[1].Group {
		t.Errorf("group id not stable")
	}
	already := 0
	c.Progress = func(p upload.Progress) {
		if p.Already {
			already++
		}
	}
	for _, it := range items {
		if err := c.Send(it, "tv"); err != nil {
			t.Fatalf("send again %s: %v", it.Name, err)
		}
	}
	if already != 3 {
		t.Errorf("sent again: %d of 3 in already", already)
	}
	if _, err := os.Stat(filepath.Join(dir, "tv", "Show S01 (2)")); err == nil {
		t.Errorf("the folder went twice")
	}
	// A token-protected server, without the token.
	tok := newTestServer(t, "sekrit")
	defer tok.hs.Close()
	tok.sv.cfg.ImportDir, tok.sv.cfg.Uploads = t.TempDir(), true
	if err := (&upload.Client{Base: tok.hs.URL}).Send(items[0], ""); !errors.Is(err, upload.ErrToken) {
		t.Errorf("no token: %v", err)
	}
	if err := (&upload.Client{Base: tok.hs.URL, Token: "sekrit"}).Send(items[0], ""); err != nil {
		t.Errorf("with the token: %v", err)
	}
}

// A viewer's token can't upload, and mvd upload says why.
func TestUploadClientViewer(t *testing.T) {
	ts := newTokenServer(t)
	defer ts.hs.Close()
	ts.sv.cfg.ImportDir, ts.sv.cfg.Uploads = t.TempDir(), true
	src := filepath.Join(t.TempDir(), "Film (2020).mkv")
	os.WriteFile(src, []byte("video"), 0o644)
	items, err := upload.Plan([]string{src})
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	err = (&upload.Client{Base: ts.hs.URL, Token: denTok}).Send(items[0], "")
	if err == nil || !strings.Contains(err.Error(), "this token can only watch") {
		t.Errorf("viewer: %v", err)
	}
}
