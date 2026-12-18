//go:build files

package server

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Folder uploads. A folder (a season and its subtitles, say) is sent as a
// group of uploads sharing a group id: 16 hex digits the client chooses,
// the same every time it sends that folder, so sending it again after an
// interruption finds what's already in. Each file's name is its path in
// the folder, starting with the folder's own name. A finished file is put
// by in .uploads/<group>.d, at its path; when all group_files are in, the
// folder moves into the import folder in one go, so an import never takes
// half a season, or a movie without its subtitles. .uploads/<group>.group
// records the group (how many files, what kind).

type uploadGroup struct {
	Group      string    `json:"group"`
	Kind       string    `json:"kind,omitempty"`
	GroupFiles int       `json:"group_files"`
	Started    time.Time `json:"started"`
}

func (sv *Server) groupDir(g string) string  { return filepath.Join(sv.uploadDir(), g+".d") }
func (sv *Server) groupFile(g string) string { return filepath.Join(sv.uploadDir(), g+".group") }

// cleanFolderPath checks a path in a folder part by part: no climbing out,
// nothing hidden, at least a folder and a file, and the file one that can
// be uploaded.
func cleanFolderPath(p string) (string, error) {
	parts := strings.Split(strings.ReplaceAll(p, "\\", "/"), "/")
	var out []string
	for i, part := range parts {
		part = strings.TrimSpace(strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, part))
		switch {
		case part == "" || part == ".":
			continue
		case part == "..":
			return "", errors.New(p + ": no .. in a path")
		case strings.HasPrefix(part, "."):
			return "", errors.New(p + ": a hidden file or folder")
		case len(part) > maxNameBytes:
			return "", errors.New(part + ": the name is too long")
		}
		if i == len(parts)-1 {
			name, err := cleanUploadName(part)
			if err != nil {
				return "", err
			}
			part = name
		}
		out = append(out, part)
	}
	if len(out) < 2 {
		return "", errors.New(p + ": in a folder upload, a path starts with the folder's name")
	}
	return strings.Join(out, "/"), nil
}

func (sv *Server) readGroup(g string) (uploadGroup, bool) {
	var ug uploadGroup
	b, err := os.ReadFile(sv.groupFile(g))
	return ug, err == nil && json.Unmarshal(b, &ug) == nil
}

// noteGroup records the group a file belongs to, as its upload starts.
// (Called with the start lock held.)
func (sv *Server) noteGroup(m uploadMeta) {
	ug, ok := sv.readGroup(m.Group)
	if !ok {
		ug = uploadGroup{Group: m.Group, Kind: m.Kind, Started: time.Now()}
	}
	ug.GroupFiles = max(ug.GroupFiles, m.GroupFiles)
	b, _ := json.Marshal(ug)
	os.MkdirAll(sv.uploadDir(), 0o777)
	os.WriteFile(sv.groupFile(m.Group), b, 0o666)
}

// putBy finds a file of a folder put by already, at its path and size,
// for when its <id>.done is gone (put by before there were those, or
// forgotten while the rest of the folder took more than uploadMaxAge).
// (Called with the start lock held.)
func (sv *Server) putBy(m uploadMeta) (uploadView, bool) {
	p := filepath.Join(sv.groupDir(m.Group), filepath.FromSlash(m.Name))
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() != m.Size {
		return uploadView{}, false
	}
	return uploadView{uploadMeta: m, Offset: m.Size, Updated: st.ModTime(), Done: true,
		GroupDone: sv.groupCount(m.Group)}, true
}

// groupCount is how many of a group's files are in.
func (sv *Server) groupCount(g string) int {
	n := 0
	filepath.WalkDir(sv.groupDir(g), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			n++
		}
		return nil
	})
	return n
}

// finishInGroup puts a finished file by, at its path in the group's
// folder, with a <id>.done of no path; and once the group is all in, moves
// the folder into the import folder, and gives each of its files' <id>.done
// the folder's path there.
func (sv *Server) finishInGroup(v uploadView) error {
	defer sv.ups.lock("group " + v.Group)()
	part := filepath.Join(sv.uploadDir(), v.ID+".part")
	if _, err := os.Stat(part); err != nil {
		return err // the folder was cancelled while this waited: nothing to put by
	}
	dst := filepath.Join(sv.groupDir(v.Group), filepath.FromSlash(v.Name))
	if err := os.MkdirAll(filepath.Dir(dst), 0o777); err != nil {
		return err
	}
	if err := os.Rename(part, dst); err != nil {
		return err
	}
	v.Done, v.Updated = true, time.Now()
	if err := sv.writeDone(v); err != nil {
		return err
	}
	return sv.fileGroup(v.Group, uploadGroup{Group: v.Group, Kind: v.Kind, GroupFiles: v.GroupFiles})
}

// retryGroup moves folder g into the import folder if it's all in: for
// when that failed as its last file was put by.
func (sv *Server) retryGroup(g string) error {
	defer sv.ups.lock("group " + g)()
	if _, err := os.Stat(sv.groupDir(g)); err != nil {
		return nil // moved already, or cancelled
	}
	ug, ok := sv.readGroup(g)
	if !ok {
		return nil
	}
	return sv.fileGroup(g, ug)
}

// fileGroup moves folder g into the import folder if all its files are
// in, and gives each of their <id>.done the folder's path there. ug is
// the group, if its .group is gone. (Called with the group's lock held.)
func (sv *Server) fileGroup(g string, ug uploadGroup) error {
	if rec, ok := sv.readGroup(g); ok {
		ug = rec
	}
	if sv.groupCount(g) < ug.GroupFiles {
		return nil
	}
	dir := sv.targetDir(ug.Kind)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	ents, err := os.ReadDir(sv.groupDir(g))
	if err != nil {
		return err
	}
	var last string
	// So two finishing can't both find a name free:
	defer sv.ups.lock("finish")()
	for _, e := range ents { // the folder (one, unless the client sent several)
		to := freeName(dir, e.Name(), e.IsDir())
		if err := os.Rename(filepath.Join(sv.groupDir(g), e.Name()), to); err != nil {
			return err
		}
		sv.uploaded(to)
		last = to
	}
	os.Remove(sv.groupDir(g))
	os.Remove(sv.groupFile(g))
	sv.eachDone(func(d uploadView) {
		if d.Group == g && d.Path == "" {
			d.Path, d.GroupDone = last, 0
			sv.writeDone(d)
		}
	})
	return nil
}

// forgetPutBy forgets the files of folder g that were put by, now it's
// gone: they weren't filed after all.
func (sv *Server) forgetPutBy(g string) {
	sv.eachDone(func(d uploadView) {
		if d.Group == g && d.Path == "" {
			os.Remove(sv.doneFile(d.ID))
		}
	})
}

// addGroups adds to a list of unfinished uploads how far each folder has
// got, and lists folders with nothing going right now, leaving out those
// untouched for uploadMaxAge.
func (sv *Server) addGroups(out []uploadView) []uploadView {
	ents, _ := os.ReadDir(sv.uploadDir())
	for _, e := range ents {
		g, ok := strings.CutSuffix(e.Name(), ".group")
		if !ok || !validUploadID(g) {
			continue
		}
		ug, ok := sv.readGroup(g)
		if !ok {
			continue
		}
		done, newest := 0, ug.Started
		filepath.WalkDir(sv.groupDir(g), func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				done++
				if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
					newest = info.ModTime()
				}
			}
			return nil
		})
		going := false
		for i := range out {
			if out[i].Group == g {
				out[i].GroupDone, going = done, true
				if out[i].Updated.After(newest) {
					newest = out[i].Updated
				}
			}
		}
		if !going && time.Since(newest) > uploadMaxAge {
			continue // sweepGroups removes it
		}
		if !going {
			name := g
			if fs, _ := os.ReadDir(sv.groupDir(g)); len(fs) > 0 {
				name = fs[0].Name()
			}
			out = append(out, uploadView{uploadMeta: uploadMeta{Name: name, Kind: ug.Kind, Started: ug.Started,
				Group: g, GroupFiles: ug.GroupFiles}, Updated: newest, GroupDone: done})
		}
	}
	return out
}

// sweepGroups removes the folders listUploads leaves out: untouched for
// uploadMaxAge, or a group's folder with no record and nothing of it
// still going. (Called by sweepUploads, with the start lock held.)
func (sv *Server) sweepGroups() {
	live := map[string]bool{}
	for _, v := range sv.listUploads() {
		live[v.Group] = true
	}
	ents, _ := os.ReadDir(sv.uploadDir())
	for _, e := range ents {
		if g, ok := strings.CutSuffix(e.Name(), ".group"); ok && validUploadID(g) && !live[g] {
			sv.cancelGroup(g)
			continue
		}
		if g, ok := strings.CutSuffix(e.Name(), ".d"); ok && validUploadID(g) && !live[g] {
			unlock := sv.ups.lock("group " + g) // not while a file of it is put by
			if _, ok := sv.readGroup(g); !ok {
				os.RemoveAll(sv.groupDir(g))
				sv.forgetPutBy(g)
			}
			unlock()
		}
	}
}

// cancelGroup gives up on a folder: what's in, and what's still going. It
// waits for a file of it that's being put by.
func (sv *Server) cancelGroup(g string) bool {
	if !validUploadID(g) {
		return false
	}
	defer sv.ups.lock("group " + g)()
	if _, ok := sv.readGroup(g); !ok {
		return false
	}
	ents, _ := os.ReadDir(sv.uploadDir())
	for _, e := range ents {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok {
			if v, err := sv.readUpload(id); err == nil && v.Group == g {
				sv.removeUpload(id)
			}
		}
	}
	os.RemoveAll(sv.groupDir(g))
	os.Remove(sv.groupFile(g))
	sv.forgetPutBy(g)
	return true
}
