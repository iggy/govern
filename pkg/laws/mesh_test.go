package laws

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iggy/govern/pkg/meshdata"
)

func meshView() *meshdata.Mesh {
	return meshdata.New("home", []meshdata.Member{
		{PeerID: "12D3KooWAAAA", Hostname: "mon1", Roles: []string{"ceph-mon"}, Self: true,
			Facts: meshdata.FactSummary{IPs: []string{"192.168.1.11", "10.0.0.11"}}},
		{PeerID: "12D3KooWBBBB", Hostname: "mon2", Roles: []string{"ceph-mon"},
			Facts: meshdata.FactSummary{IPs: []string{"10.0.0.12"}}},
		{PeerID: "12D3KooWCCCC", Hostname: "osd1", Roles: []string{"ceph-osd"}},
	})
}

// writeLaws writes files (name -> body) into a fresh dir and returns it.
func writeLaws(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const cephLaws = `files:
  templates:
    - name: /etc/ceph/ceph.conf
      text: |
        mon_host = {{ range $i, $m := .mesh.WithRole "ceph-mon" }}{{ if $i }},{{ end }}{{ $m.IPIn "10.0.0.0/24" }}{{ end }}
        {{- if .mesh.Self.HasRole "ceph-mon" }}
        i_am_a_mon = true
        {{- end }}
    - name: /etc/members
      template_path: members.tmpl
`

func TestMeshInTemplates(t *testing.T) {
	dir := writeLaws(t, map[string]string{
		"ceph.yaml":    cephLaws,
		"members.tmpl": `{{ range .mesh.Members }}{{ .Hostname }} {{ join "," .Roles }}{{ "\n" }}{{ end }}`,
	})
	l, err := MergeLaws(dir, Options{Mesh: meshView()})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, ft := range l.Files.Templates {
		got[ft.Name] = ft.Text
	}
	if want := "mon_host = 10.0.0.11,10.0.0.12\ni_am_a_mon = true\n"; got["/etc/ceph/ceph.conf"] != want {
		t.Errorf("ceph.conf:\n%q\nwant\n%q", got["/etc/ceph/ceph.conf"], want)
	}
	if want := "mon1 ceph-mon\nmon2 ceph-mon\nosd1 ceph-osd\n"; got["/etc/members"] != want {
		t.Errorf("template_path:\n%q\nwant\n%q", got["/etc/members"], want)
	}
}

func TestMeshMissing(t *testing.T) {
	// unguarded use without mesh data fails the render, with a useful message
	dir := writeLaws(t, map[string]string{"ceph.yaml": cephLaws, "members.tmpl": ""})
	_, err := MergeLaws(dir, Options{})
	if err == nil || !strings.Contains(err.Error(), "no mesh data") {
		t.Fatalf("want a 'no mesh data' error, got %v", err)
	}

	// so does using it in a template_path file
	dir = writeLaws(t, map[string]string{
		"f.yaml": "files:\n  templates:\n    - name: /x\n      template_path: m.tmpl\n",
		"m.tmpl": "{{ range .mesh.Members }}{{ .Hostname }}{{ end }}",
	})
	if _, err := MergeLaws(dir, Options{}); err == nil || !strings.Contains(err.Error(), "no mesh data") {
		t.Fatalf("template_path: want a 'no mesh data' error, got %v", err)
	}

	// a guarded section is simply skipped
	dir = writeLaws(t, map[string]string{"p.yaml": `packages:
  installed:
{{- if .mesh }}
{{- range .mesh.WithRole "ceph-mon" }}
    - name: mon-{{ .Hostname }}
{{- end }}
{{- end }}
    - name: always
`})
	l, err := MergeLaws(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Packages.Installed) != 1 || l.Packages.Installed[0].Name != "always" {
		t.Errorf("without mesh: %+v", l.Packages.Installed)
	}
	l, err = MergeLaws(dir, Options{Mesh: meshView()})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Packages.Installed) != 3 || l.Packages.Installed[0].Name != "mon-mon1" {
		t.Errorf("with mesh: %+v", l.Packages.Installed)
	}
}
