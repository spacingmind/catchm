package server

import (
	"context"
	"os"
	"testing"
)

// TestMain keeps the package's tests offline: the Have I Been Pwned
// lookup answers "not breached" unless a test swaps it. TinyASR is off,
// so models downloaded on the machine running them don't matter.
func TestMain(m *testing.M) {
	passwordBreachCount = func(context.Context, string) (int, error) { return 0, nil }
	tinyasrSupported = func() bool { return false }
	os.Exit(m.Run())
}
