package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGenAuthWritesIntoTheDirectoryItIsGiven(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/shop\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := run([]string{"gen", "auth", "-dir", dir}, &out, time.Now()); err != nil {
		t.Fatalf("run() = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "internal", "session", "repository.go")); err != nil {
		t.Errorf("gen auth did not write the session store: %v", err)
	}
	if !strings.Contains(out.String(), "wrote      internal/session/repository.go") || !strings.Contains(out.String(), "sqlc.yaml") {
		t.Errorf("gen auth reported:\n%s\nwant the files it wrote and what is left to do", out.String())
	}
}

func TestRunRefusesWhatItDoesNotKnow(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"gen"}, {"gen", "users"}, {"new"}, {"gen", "auth", "extra"}, {"gen", "auth", "-force"}} {
		var out strings.Builder
		err := run(args, &out, time.Now())
		var wrong usageError
		if !errors.As(err, &wrong) {
			t.Errorf("run(%q) = %v, want a usage error", args, err)
		}
		if out.Len() != 0 {
			t.Errorf("run(%q) wrote %q, want the error returned and nothing printed", args, out.String())
		}
	}

	var out strings.Builder
	if err := run(nil, &out, time.Now()); err != nil || !strings.Contains(out.String(), "medusa gen auth") {
		t.Errorf("run() with no command = %v, %q, want the usage", err, out.String())
	}
}

func TestGenAuthPrintsItsFlagsWhenAsked(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var out strings.Builder
	if err := run([]string{"gen", "auth", "-h", "-dir", dir}, &out, time.Now()); err != nil {
		t.Fatalf("run(gen auth -h) = %v, want nil: the help was asked for", err)
	}
	if !strings.Contains(out.String(), "-dir path") {
		t.Errorf("gen auth -h printed %q, want its flags", out.String())
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("gen auth -h wrote %v, %v, want nothing", entries, err)
	}
}
