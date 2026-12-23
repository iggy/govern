package laws

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestInsertLines(t *testing.T) {
	base := []string{"one", "two", "three"}
	tests := []struct {
		name      string
		text      string
		lineNum   int64
		after     string
		want      []string
		wantDirty bool
		wantErr   bool
	}{
		{name: "line num", text: "X", lineNum: 2, want: []string{"one", "X", "two", "three"}, wantDirty: true},
		{name: "line num at end", text: "X", lineNum: 4, want: []string{"one", "two", "three", "X"}, wantDirty: true},
		{name: "line num already done", text: "two", lineNum: 2, want: base},
		{name: "line num out of range", text: "X", lineNum: 9, wantErr: true},
		{name: "after line", text: "X", lineNum: -1, after: "two", want: []string{"one", "two", "X", "three"}, wantDirty: true},
		{name: "after line already present", text: "three", lineNum: -1, after: "one", want: base},
		{name: "after line missing", text: "X", lineNum: -1, after: "nope", wantErr: true},
		{name: "trailing newline in text", text: "X\n", lineNum: -1, after: "one", want: []string{"one", "X", "two", "three"}, wantDirty: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, dirty, err := insertLines(slices.Clone(base), tt.text, tt.lineNum, tt.after)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if dirty != tt.wantDirty || !slices.Equal(got, tt.want) {
				t.Errorf("got %v (changed=%v), want %v (changed=%v)", got, dirty, tt.want, tt.wantDirty)
			}
		})
	}
}

func TestChangeLines(t *testing.T) {
	lines := []string{`GRUB_CMDLINE_LINUX_DEFAULT="quiet"`, "other"}
	search := `GRUB_CMDLINE_LINUX_DEFAULT="(.*)"`
	replace := `GRUB_CMDLINE_LINUX_DEFAULT="$1 mitigations=off"`

	got, dirty, err := changeLines(lines, search, replace, "mitigations=off")
	if err != nil || !dirty {
		t.Fatalf("first change: changed=%v err=%v", dirty, err)
	}
	if got[0] != `GRUB_CMDLINE_LINUX_DEFAULT="quiet mitigations=off"` {
		t.Errorf("got %q", got[0])
	}

	// the done marker makes the change idempotent
	if _, dirty, _ := changeLines(got, search, replace, "mitigations=off"); dirty {
		t.Error("second run should be a no-op")
	}
	// no matching line: nothing to do
	if _, dirty, _ := changeLines([]string{"a"}, "^zzz$", "b", ""); dirty {
		t.Error("no match should be a no-op")
	}
	if _, _, err := changeLines(lines, "(", "x", ""); err == nil {
		t.Error("invalid regex should be an error")
	}
}

func TestFileTemplateEnsure(t *testing.T) {
	name := filepath.Join(t.TempDir(), "sub", "f.conf")
	f := &FileTemplate{FileCommon: FileCommon{Name: name, MakeDir: true, Mode: 0o640}, Text: "hello\n"}

	r, err := f.Ensure(true)
	if err != nil || !r.Changed {
		t.Fatalf("pretend on missing file: %+v, %v", r, err)
	}
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatal("pretend must not create the file")
	}

	if r, err = f.Ensure(false); err != nil || !r.Changed {
		t.Fatalf("create: %+v, %v", r, err)
	}
	data, _ := os.ReadFile(name)
	fi, _ := os.Stat(name)
	if string(data) != "hello\n" || fi.Mode().Perm() != 0o640 {
		t.Errorf("content %q mode %v", data, fi.Mode().Perm())
	}

	if r, err = f.Ensure(false); err != nil || r.Changed {
		t.Errorf("second apply should be unchanged: %+v, %v", r, err)
	}

	f.Text = "bye\n"
	f.Backup = true
	if r, err = f.Ensure(false); err != nil || !r.Changed {
		t.Fatalf("update: %+v, %v", r, err)
	}
	if bak, _ := os.ReadFile(name + ".bak"); string(bak) != "hello\n" {
		t.Errorf("backup = %q", bak)
	}
}

func TestFileTemplateDefaultModeIsNotZero(t *testing.T) {
	// an unset mode used to create files with permissions 0000
	name := filepath.Join(t.TempDir(), "f")
	if _, err := (&FileTemplate{FileCommon: FileCommon{Name: name}, Text: "x"}).Ensure(false); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(name)
	if fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", fi.Mode().Perm())
	}
}

func TestFileInsertAndChangeEnsure(t *testing.T) {
	name := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(name, []byte("a\nb\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ins := &FileInsert{FileCommon: FileCommon{Name: name}, AfterLine: "a", LineNum: -1, Text: "inserted"}
	if r, err := ins.Ensure(true); err != nil || !r.Changed {
		t.Fatalf("insert pretend: %+v, %v", r, err)
	}
	if r, err := ins.Ensure(false); err != nil || !r.Changed {
		t.Fatalf("insert: %+v, %v", r, err)
	}
	if r, err := ins.Ensure(false); err != nil || r.Changed {
		t.Fatalf("insert again should be unchanged: %+v, %v", r, err)
	}

	chg := &FileChange{FileCommon: FileCommon{Name: name}, Search: "^b$", Replace: "B"}
	if r, err := chg.Ensure(false); err != nil || !r.Changed {
		t.Fatalf("change: %+v, %v", r, err)
	}
	if r, err := chg.Ensure(false); err != nil || r.Changed {
		t.Fatalf("change again should be unchanged: %+v, %v", r, err)
	}

	data, _ := os.ReadFile(name)
	fi, _ := os.Stat(name)
	if string(data) != "a\ninserted\nB\n" {
		t.Errorf("content = %q", data)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode changed to %v", fi.Mode().Perm())
	}
}

func TestFileLinkEnsure(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	l := &FileLink{FileCommon: FileCommon{Name: link}, Target: "/tmp", Symbolic: true}

	if r, err := l.Ensure(false); err != nil || !r.Changed {
		t.Fatalf("create: %+v, %v", r, err)
	}
	if r, err := l.Ensure(false); err != nil || r.Changed {
		t.Fatalf("again: %+v, %v", r, err)
	}
}
