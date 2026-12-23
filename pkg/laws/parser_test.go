package laws

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseDepRef(t *testing.T) {
	tests := []struct {
		ref     string
		want    string
		wantErr bool
	}{
		{ref: "packages::installed::git", want: "packages::installed::git"},
		{ref: "Packages::Installed::Git", want: "packages::installed::git"},
		{ref: "files::templates::/etc/a::b", want: "files::templates::/etc/a::b"}, // name may contain ::
		{ref: "packages::git", wantErr: true},
		{ref: "git", wantErr: true},
		{ref: "", wantErr: true},
		{ref: "packages::::git", wantErr: true},
		{ref: "packages::installed::", wantErr: true},
	}
	for _, tt := range tests {
		got, err := parseDepRef(tt.ref)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseDepRef(%q) error = %v, wantErr %v", tt.ref, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("parseDepRef(%q) = %q, want %q", tt.ref, got, tt.want)
		}
	}
}

// ids returns the law IDs of a sorted graph, without the root.
func ids(t *testing.T, l *Laws) []string {
	t.Helper()
	sorted, err := buildGraph(l)
	if err != nil {
		t.Fatalf("buildGraph: %v", err)
	}
	var out []string
	for _, v := range sorted {
		if v.Label().Group != "root" {
			out = append(out, v.Label().ID())
		}
	}
	return out
}

func pkgs(p ...*Package) *Laws {
	l := &Laws{}
	l.Packages.Installed = p
	return l
}

func TestBuildGraphKeepsDeclarationOrder(t *testing.T) {
	l := pkgs(&Package{Name: "c"}, &Package{Name: "a"}, &Package{Name: "b"})
	want := []string{"packages::installed::c", "packages::installed::a", "packages::installed::b"}
	// run several times: the order must not depend on map iteration
	for range 20 {
		if got := ids(t, l); !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

func TestBuildGraphAfterAndBefore(t *testing.T) {
	l := pkgs(
		&Package{Name: "app", After: []string{"packages::installed::lib"}},
		&Package{Name: "lib"},
		&Package{Name: "early", Before: []string{"packages::installed::lib"}},
	)
	got := ids(t, l)
	pos := func(name string) int { return slices.Index(got, "packages::installed::"+name) }
	if !(pos("lib") < pos("app")) {
		t.Errorf("after: lib should run before app, got %v", got)
	}
	if !(pos("early") < pos("lib")) {
		t.Errorf("before: early should run before lib, got %v", got)
	}
}

func TestBuildGraphMissingDepIsIgnored(t *testing.T) {
	l := pkgs(&Package{Name: "app", After: []string{"packages::installed::nope"}})
	if got := ids(t, l); !slices.Equal(got, []string{"packages::installed::app"}) {
		t.Errorf("got %v", got)
	}
}

func TestBuildGraphMalformedDepIsError(t *testing.T) {
	// this used to panic with an index out of range
	l := pkgs(&Package{Name: "app", After: []string{"git"}})
	if _, err := buildGraph(l); err == nil || !strings.Contains(err.Error(), "invalid dependency reference") {
		t.Errorf("want invalid dependency reference error, got %v", err)
	}
}

func TestBuildGraphCycleIsError(t *testing.T) {
	l := pkgs(
		&Package{Name: "a", After: []string{"packages::installed::b"}},
		&Package{Name: "b", After: []string{"packages::installed::a"}},
	)
	if _, err := buildGraph(l); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("want cycle error, got %v", err)
	}
}

func TestMergeLawsSingleFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("_variables.yaml", "pkg: from-vars\n")
	one := write("one.yaml", "packages:\n  installed:\n    - name: {{ .vars.pkg }}\n")
	write("two.yaml", "packages:\n  installed:\n    - name: other\n")

	l, err := MergeLaws(one, Options{})
	if err != nil {
		t.Fatalf("MergeLaws(file): %v", err)
	}
	if len(l.Packages.Installed) != 1 || l.Packages.Installed[0].Name != "from-vars" {
		t.Errorf("single file: got %+v, want only from-vars", l.Packages.Installed)
	}

	l, err = MergeLaws(dir, Options{})
	if err != nil {
		t.Fatalf("MergeLaws(dir): %v", err)
	}
	if len(l.Packages.Installed) != 2 {
		t.Errorf("dir: got %d packages, want 2", len(l.Packages.Installed))
	}

	if _, err := MergeLaws(filepath.Join(dir, "missing"), Options{}); err == nil {
		t.Error("missing path: want error")
	}
}
