package laws

import (
	"errors"
	"testing"

	"github.com/hmdsefi/gograph"
)

// fakeLaw is a Law with a scripted outcome that records whether it ran.
type fakeLaw struct {
	result Result
	err    error
	panics bool
	ran    bool
}

func (f *fakeLaw) Ensure(bool) (Result, error) {
	f.ran = true
	if f.panics {
		panic("boom")
	}
	return f.result, f.err
}

// graphOf builds a sorted graph of fake laws. deps maps a law name to the
// names it must run after.
func graphOf(t *testing.T, laws map[string]*fakeLaw, order []string, deps map[string][]string) []*gograph.Vertex[*LawNode] {
	t.Helper()
	g := gograph.New[*LawNode](gograph.Acyclic())
	root := gograph.NewVertex(&LawNode{&Root{Name: "root"}, "root", "root", "root"})
	g.AddVertex(root)
	pos := map[*LawNode]int{root.Label(): 0}
	vs := map[string]*gograph.Vertex[*LawNode]{}
	for i, name := range order {
		v := gograph.NewVertex(&LawNode{Law: laws[name], Group: "fake", Type: "t", Name: name})
		vs[name] = v
		pos[v.Label()] = i + 1
		if len(deps[name]) == 0 {
			if _, err := g.AddEdge(root, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, after := range deps {
		for _, d := range after {
			if _, err := g.AddEdge(vs[d], vs[name]); err != nil {
				t.Fatal(err)
			}
		}
	}
	sorted, err := stableTopoSort(g.GetAllVertices(), pos)
	if err != nil {
		t.Fatal(err)
	}
	return sorted
}

func TestApplySkipsDependentsOfFailures(t *testing.T) {
	laws := map[string]*fakeLaw{
		"base":     {err: errors.New("nope")},
		"child":    {result: Result{Changed: true}},
		"grandkid": {},
		"other":    {result: Result{Changed: true}},
		"fine":     {},
	}
	sorted := graphOf(t, laws,
		[]string{"base", "child", "grandkid", "other", "fine"},
		map[string][]string{"child": {"base"}, "grandkid": {"child"}},
	)

	report := Apply(sorted, false)

	want := map[string]Status{
		"fake::t::base":     StatusFailed,
		"fake::t::child":    StatusSkipped,
		"fake::t::grandkid": StatusSkipped,
		"fake::t::other":    StatusChanged,
		"fake::t::fine":     StatusOK,
	}
	if len(report.Results) != len(want) {
		t.Fatalf("got %d results, want %d: %+v", len(report.Results), len(want), report.Results)
	}
	for _, r := range report.Results {
		if r.Status != want[r.ID] {
			t.Errorf("%s: status %s, want %s", r.ID, r.Status, want[r.ID])
		}
	}
	if laws["child"].ran || laws["grandkid"].ran {
		t.Error("dependents of a failed law must not run")
	}
	if !laws["other"].ran || !laws["fine"].ran {
		t.Error("independent laws must still run")
	}
	if !report.Failed() {
		t.Error("report.Failed() = false, want true")
	}
	if got, want := report.Summary(), "1 changed, 1 ok, 1 failed, 2 skipped"; got != want {
		t.Errorf("Summary() = %q, want %q", got, want)
	}
}

func TestApplyRecoversPanics(t *testing.T) {
	laws := map[string]*fakeLaw{"bad": {panics: true}, "good": {}}
	sorted := graphOf(t, laws, []string{"bad", "good"}, nil)

	report := Apply(sorted, true)

	if report.Results[0].Status != StatusFailed || report.Results[0].Error != "panic: boom" {
		t.Errorf("panicking law: got %+v", report.Results[0])
	}
	if report.Results[1].Status != StatusOK {
		t.Errorf("law after a panic should still run, got %+v", report.Results[1])
	}
	if got, want := report.Summary(), "0 would change, 1 ok, 1 failed, 0 skipped"; got != want {
		t.Errorf("Summary() = %q, want %q", got, want)
	}
}
