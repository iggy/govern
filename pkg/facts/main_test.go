package facts

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/rs/zerolog"
)

func TestMain(m *testing.M) {
	zerolog.SetGlobalLevel(zerolog.Disabled)
	os.Exit(m.Run())
}

func TestEnvironIsNeverSerialized(t *testing.T) {
	t.Setenv("GOVERN_TEST_SECRET", "hunter2")
	Refresh()

	if len(Facts.Environ) == 0 {
		t.Fatal("Environ should still be gathered for local templates")
	}
	j, err := json.Marshal(Facts)
	if err != nil {
		t.Fatal(err)
	}
	y, err := yaml.Marshal(Facts)
	if err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"json": string(j), "yaml": string(y)} {
		if strings.Contains(out, "hunter2") || strings.Contains(out, "Environ") {
			t.Errorf("%s output leaks the environment", name)
		}
	}
}

func TestRefreshResetsSliceFacts(t *testing.T) {
	Refresh()
	n := len(Facts.Storage.LocalDisks)
	Refresh()
	if got := len(Facts.Storage.LocalDisks); got != n {
		t.Errorf("LocalDisks grew from %d to %d across refreshes", n, got)
	}
	if Facts.Hostname == "" {
		t.Error("Hostname not gathered")
	}
}
