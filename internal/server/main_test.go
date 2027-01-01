package server

import (
	"os"
	"testing"
)

// TestMain keeps the machine running the tests out of them: TinyASR is
// off, so downloaded models don't matter, and CatchM's home is a
// temporary folder, so nothing is read from or written to the real one.
func TestMain(m *testing.M) {
	tinyasrSupported = func() bool { return false }
	home, err := os.MkdirTemp("", "catchm-test-home-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("CATCHM_HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
