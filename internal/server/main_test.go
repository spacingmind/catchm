package server

import (
	"os"
	"testing"
)

// TestMain turns TinyASR off, so models downloaded on the machine running
// the tests don't matter.
func TestMain(m *testing.M) {
	tinyasrSupported = func() bool { return false }
	os.Exit(m.Run())
}
