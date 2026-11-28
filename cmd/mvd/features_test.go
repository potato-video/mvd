package main

import (
	"go/build/constraint"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Words in build constraints that are about the platform or toolchain, not
// one of mvd's features.
var platformTags = strings.Fields(`
	aix android darwin dragonfly freebsd hurd illumos ios js linux nacl
	netbsd openbsd plan9 solaris wasip1 windows zos unix
	386 amd64 amd64p32 arm arm64 arm64be armbe loong64 mips mipsle mips64
	mips64le mips64p32 mips64p32le ppc ppc64 ppc64le riscv riscv64 s390
	s390x sparc sparc64 wasm
	cgo gc gccgo race msan asan ignore`)

// Every feature tag the code uses is in the Makefile's ALL, and nothing in
// ALL is unused, so make test and make sizes build every combination.
func TestMakefileHasEveryFeature(t *testing.T) {
	mk, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^ALL\s*:=(.*)$`).FindSubmatch(mk)
	if m == nil {
		t.Fatal("no ALL := line in the Makefile")
	}
	all := strings.Fields(string(m[1]))

	used := map[string]string{}
	err = filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == "../.." {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || name == "testdata" || name == "vendor" {
				return filepath.SkipDir
			}
			// Another module (the tools under scripts/) isn't mvd.
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(src), "\n") {
			if strings.HasPrefix(line, "package ") {
				break
			}
			if !constraint.IsGoBuild(line) {
				continue
			}
			expr, err := constraint.Parse(line)
			if err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			for _, tag := range buildTags(expr) {
				if !slices.Contains(platformTags, tag) &&
					!strings.HasPrefix(tag, "go1.") &&
					!strings.HasPrefix(tag, "goexperiment.") {
					used[tag] = path
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(used) == 0 {
		t.Fatal("found no feature tags: is the walk looking in the right place?")
	}
	for tag, path := range used {
		if !slices.Contains(all, tag) {
			t.Errorf("%s uses the build tag %q, which isn't in the Makefile's ALL", path, tag)
		}
	}
	for _, tag := range all {
		if _, ok := used[tag]; !ok {
			t.Errorf("the Makefile's ALL has %q, which no file uses", tag)
		}
	}
}

// buildTags lists every tag in a constraint (Eval would skip some, since
// && and || short-circuit).
func buildTags(x constraint.Expr) []string {
	switch x := x.(type) {
	case *constraint.TagExpr:
		return []string{x.Tag}
	case *constraint.NotExpr:
		return buildTags(x.X)
	case *constraint.AndExpr:
		return append(buildTags(x.X), buildTags(x.Y)...)
	case *constraint.OrExpr:
		return append(buildTags(x.X), buildTags(x.Y)...)
	}
	return nil
}
