package main

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mvd/internal/config"
)

// initTest runs mvd init with input as what's typed, and returns what it
// said and the config it wrote, as mvd reads it.
func initTest(t *testing.T, input, exe string, a initAnswers) (string, config.Config, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("TMDB_API_KEY", "")
	var out strings.Builder
	err := runInit(bufio.NewReader(strings.NewReader(input)), &out, config.Path(), home, exe, a)
	return out.String(), config.Load(), err
}

func TestInitAsks(t *testing.T) {
	// A relative path is asked again; ~/ is the home folder.
	out, c, err := initTest(t, "videos\n~/lib\nabc123\n", "/usr/local/bin/mvd", initAnswers{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "give the whole path") {
		t.Errorf("a relative path wasn't refused:\n%s", out)
	}
	home := filepath.Dir(filepath.Dir(filepath.Dir(config.Path())))
	if want := filepath.Join(home, "lib"); c.VideoDir != want {
		t.Errorf("video_dir = %q, want %q", c.VideoDir, want)
	}
	if c.APIKey != "abc123" {
		t.Errorf("api_key = %q", c.APIKey)
	}
	// mvd's own files stay beside the config, not on the example's drive.
	if c.DataDir != filepath.Dir(config.Path()) {
		t.Errorf("data_dir = %q", c.DataDir)
	}
	if _, err := os.Stat(filepath.Join(home, "lib", "import")); err != nil {
		t.Error("no import folder:", err)
	}
	if st, err := os.Stat(config.Path()); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the config isn't private: %v %v", st.Mode(), err)
	}
	if !strings.Contains(out, "mvd setup service") {
		t.Errorf("no advice on starting it:\n%s", out)
	}
}

// With both flags nothing is read, an empty key leaves api_key unset, and
// Homebrew's mvd is pointed at brew services.
func TestInitFlags(t *testing.T) {
	library := filepath.Join(t.TempDir(), "video")
	out, c, err := initTest(t, "", "/opt/homebrew/Cellar/mvd/1.1.0/bin/mvd",
		initAnswers{library: library, libraryGiven: true, keyGiven: true})
	if err != nil {
		t.Fatal(err)
	}
	if c.VideoDir != library || c.APIKey != "" {
		t.Errorf("video_dir %q, api_key %q", c.VideoDir, c.APIKey)
	}
	if !strings.Contains(out, "brew services start mvd") {
		t.Errorf("no brew services:\n%s", out)
	}
}

func TestInitRefuses(t *testing.T) {
	// Nothing to answer from.
	if _, _, err := initTest(t, "", "", initAnswers{}); err == nil || !strings.Contains(err.Error(), "-library") {
		t.Errorf("with no answers: %v", err)
	}
	// A path the config can't hold.
	if _, _, err := initTest(t, "", "", initAnswers{library: `/a"b`, libraryGiven: true, keyGiven: true}); err == nil {
		t.Error("a quote in the path was let through")
	}
	// A config that's there already is left alone.
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	os.MkdirAll(filepath.Dir(config.Path()), 0o700)
	os.WriteFile(config.Path(), []byte("# mine\n"), 0o600)
	err := runInit(bufio.NewReader(strings.NewReader("")), new(strings.Builder), config.Path(), home, "",
		initAnswers{library: "/srv/video", libraryGiven: true, keyGiven: true})
	if b, _ := os.ReadFile(config.Path()); err == nil || string(b) != "# mine\n" {
		t.Errorf("an existing config: %v, now %q", err, b)
	}
}
