package laws

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScriptInlineBody(t *testing.T) {
	// inline bodies used to be passed to the shell as a filename and fail
	out := filepath.Join(t.TempDir(), "out")
	s := &Script{Name: "t", Shell: "/bin/sh", Script: "echo \"$0 $1\" > " + out + "\n", Args: []string{"arg1"}}

	if r, err := s.Ensure(true); err != nil || !r.Changed {
		t.Fatalf("pretend: %+v, %v", r, err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("pretend must not run the script")
	}

	if r, err := s.Ensure(false); err != nil || !r.Changed {
		t.Fatalf("run: %+v, %v", r, err)
	}
	if data, _ := os.ReadFile(out); string(data) != "t arg1\n" {
		t.Errorf("script output = %q", data)
	}
}

func TestScriptCreatesSkips(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Script{Name: "t", Shell: "/bin/sh", Script: "exit 1", Creates: []string{marker}}
	if r, err := s.Ensure(false); err != nil || r.Changed {
		t.Errorf("creates exists: want unchanged, got %+v, %v", r, err)
	}
}

func TestScriptFailureIsError(t *testing.T) {
	s := &Script{Name: "t", Shell: "/bin/sh", Script: "echo oops >&2; exit 3"}
	_, err := s.Ensure(false)
	if err == nil {
		t.Fatal("want error from failing script")
	}
}

func TestScriptRunAsValidation(t *testing.T) {
	// a run_as without a gid used to panic with an index out of range
	s := &Script{Name: "t", Shell: "/bin/sh", Script: "true", RunAs: "1000"}
	if _, err := s.Ensure(false); err == nil {
		t.Error("want error for run_as without gid")
	}
}
