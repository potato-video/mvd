package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"mvd/deploy"
	"mvd/internal/config"
)

const initUsage = `usage: mvd init [-library DIR] [-tmdb-key KEY]

Sets mvd up to run as you: asks where your videos are and for a TMDB key,
writes ~/.config/mvd/config.toml with them (the rest as 'mvd setup config'
has it), and makes the library folder. It won't replace a config that's
there already.

  -library DIR     the library folder, which holds movies/, tv/ and import/
  -tmdb-key KEY    the TMDB API key; empty to add it later

With both given, nothing is asked.
`

func cmdInit(args []string) int {
	fs := newFlagSet("mvd init")
	library := fs.String("library", "", "the library `folder`")
	key := fs.String("tmdb-key", "", "the TMDB API `key`")
	fs.Usage = func() { fmt.Fprint(os.Stderr, initUsage) }
	pos, code := parseFlags(fs, args)
	if code >= 0 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprint(os.Stderr, initUsage)
		return 2
	}
	a := initAnswers{}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "library":
			a.library, a.libraryGiven = *library, true
		case "tmdb-key":
			a.key, a.keyGiven = *key, true
		}
	})
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "mvd: no home folder to put the config in:", err)
		return 1
	}
	exe, _ := os.Executable()
	if exe != "" {
		if e, err := filepath.EvalSymlinks(exe); err == nil {
			exe = e
		}
	}
	if err := runInit(stdin(), os.Stdout, config.Path(), home, exe, a); err != nil {
		fmt.Fprintln(os.Stderr, "mvd:", err)
		return 1
	}
	return 0
}

// initAnswers are the answers given as flags; the rest are asked.
type initAnswers struct {
	library, key           string
	libraryGiven, keyGiven bool
}

// runInit is mvd init, with where things go given: the config at cfgPath,
// ~ as home, and exe as this mvd, for the closing advice.
func runInit(in *bufio.Reader, out io.Writer, cfgPath, home, exe string, a initAnswers) error {
	if _, err := os.Stat(cfgPath); err == nil {
		return fmt.Errorf("already set up here: %s. Edit that, or move it away to start again", cfgPath)
	}

	library := ""
	if a.libraryGiven {
		var err error
		if library, err = libraryPath(a.library, home); err != nil {
			return fmt.Errorf("-library: %w", err)
		}
	} else {
		fmt.Fprintln(out, "Where is your video library? mvd keeps movies/, tv/ and import/ in it,")
		fmt.Fprintln(out, "and makes the folder if it isn't there.")
		def := filepath.Join(home, "video")
		if runtime.GOOS == "darwin" {
			def = filepath.Join(home, "Movies", "mvd")
		}
		for library == "" {
			answer, err := ask(in, out, "Library folder", def)
			if err != nil {
				return err
			}
			if library, err = libraryPath(answer, home); err != nil {
				fmt.Fprintln(out, err)
			}
		}
	}

	key := a.key
	if !a.keyGiven {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "mvd looks titles up on TMDB for artwork and descriptions. A key is free:")
		fmt.Fprintln(out, "https://www.themoviedb.org/settings/api (leave it empty to add it later).")
		var err error
		if key, err = ask(in, out, "TMDB API key", ""); err != nil {
			return err
		}
	}
	if strings.ContainsAny(key, "\"\n") {
		return errors.New("that TMDB key has a character the config can't hold")
	}

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return err
	}
	// O_EXCL: something may have made one since the check above.
	f, err := os.OpenFile(cfgPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(initConfig(deploy.ConfigExample, library, key)); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(library, "import"), 0o755); err != nil {
		return err
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, "Wrote", cfgPath)
	fmt.Fprintln(out, "  Put videos in", filepath.Join(library, "import"), "and mvd files them into the library.")
	if key == "" {
		fmt.Fprintln(out, "  It can't look anything up until the TMDB key is in the config.")
	}
	if strings.Contains(exe, "/Cellar/") {
		fmt.Fprintln(out, "  Start it now and at every login: brew services start mvd")
	} else {
		fmt.Fprintln(out, "  Start it with: mvd server")
		fmt.Fprintln(out, "  Or as a service, at start-up: the steps are at the top of mvd setup service")
	}
	fmt.Fprintln(out, "  Then open http://localhost:6837/ in a browser.")
	return nil
}

// ask prints the question, with its default in brackets, and reads a line.
func ask(in *bufio.Reader, out io.Writer, question, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(out, "%s [%s]: ", question, def)
	} else {
		fmt.Fprintf(out, "%s: ", question)
	}
	line, err := in.ReadString('\n')
	if err != nil && (err != io.EOF || line == "") {
		fmt.Fprintln(out)
		return "", errors.New("nothing to read an answer from: give -library and -tmdb-key")
	}
	if line = strings.TrimSpace(line); line == "" {
		return def, nil
	}
	return line, nil
}

// libraryPath is the library folder as the config will have it: absolute,
// with ~/ expanded, and without a character the config can't hold.
func libraryPath(p, home string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = filepath.Join(home, p[1:])
	}
	if !filepath.IsAbs(p) {
		return "", errors.New("give the whole path, starting with / or ~/")
	}
	if strings.ContainsAny(p, "\"\n") {
		return "", errors.New("that path has a character the config can't hold")
	}
	return filepath.Clean(p), nil
}

var (
	videoDirLine = regexp.MustCompile(`(?m)^video_dir = .*$`)
	dataDirLine  = regexp.MustCompile(`(?m)^data_dir = .*$`)
	apiKeyLine   = regexp.MustCompile(`(?m)^api_key = "[^"]*"`)
)

// initConfig is the example config with the answers in it. Its data_dir is a
// router's, on the drive: here mvd's files stay in ~/.config/mvd. With no key,
// api_key is commented out, so mvd says there's none rather than trying the
// example's.
func initConfig(example, library, key string) string {
	s := videoDirLine.ReplaceAllLiteralString(example, `video_dir = "`+library+`"`)
	s = dataDirLine.ReplaceAllLiteralString(s, `#data_dir = "~/.config/mvd"`)
	if key == "" {
		return apiKeyLine.ReplaceAllLiteralString(s, `#api_key = "your-key-here"`)
	}
	return apiKeyLine.ReplaceAllLiteralString(s, `api_key = "`+key+`"`)
}
