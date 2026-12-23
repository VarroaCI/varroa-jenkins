package main

import (
	"bytes"
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/shim"
)

func TestRunArguments(t *testing.T) {
	none := func(string) string { return "" }
	for name, tc := range map[string]struct {
		args []string
		code int
		out  string
		err  string
	}{
		"version":      {[]string{"-version"}, 0, "dev\n", ""},
		"unknown flag": {[]string{"-x"}, shim.ExitNotStarted, "", "usage: varroa-task-shim"},
		"no variables": {[]string{"--", "true"}, shim.ExitNotStarted, "", "VARROA_RUN_ID is not set"},
	} {
		var out, stderr bytes.Buffer
		if code := run(tc.args, none, &out, &stderr); code != tc.code || out.String() != tc.out || !strings.Contains(stderr.String(), tc.err) {
			t.Errorf("%s = %d, %q, %q", name, code, out.String(), stderr.String())
		}
	}
}

// TestBinaryIsStatic proves that the binary needs no loader and no C library, so
// it starts in an image with another C library and no shell.
func TestBinaryIsStatic(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the binary ships for linux only")
	}
	path := filepath.Join(t.TempDir(), "shim")
	// Without the VCS stamp, the build also works in a checkout of another user.
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", path, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	f, err := elf.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP || p.Type == elf.PT_DYNAMIC {
			t.Errorf("the binary has a %s segment", p.Type)
		}
	}
}
