//go:build tinyasr && cgo

package tinyasr

import (
	"os"
	"path/filepath"
	"testing"
)

// A damaged model must be an error, not a crash of the whole app.
func TestNativeRejectsDamagedModel(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad")
	if err := os.WriteFile(bad, []byte("not a model"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := Open(bad, bad); err == nil {
		r.Close()
		t.Error("recognizer opened")
	}
	if d, err := OpenDetector(bad, bad); err == nil {
		d.Close()
		t.Error("detector opened")
	}
}
