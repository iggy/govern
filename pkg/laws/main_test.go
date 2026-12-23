package laws

import (
	"os"
	"testing"

	"github.com/rs/zerolog"
)

func TestMain(m *testing.M) {
	// law code logs heavily at trace/debug; keep test output readable
	zerolog.SetGlobalLevel(zerolog.Disabled)
	os.Exit(m.Run())
}
