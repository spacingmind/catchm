//go:build e2e

// Package e2e runs the real internal/update and internal/pairsync
// clients against a live catchm-api Worker (wrangler dev, --local
// R2/D1) — the actual cross-repo contract, not an in-process fixture.
// It never runs under a plain `go test ./...` (see the build tag
// above) because it depends on another checkout (catchm-api)
// already running `wrangler dev` locally, and it shells out to that
// checkout's `wrangler` to mutate/restore its local R2 state along the
// way.
//
// Setup (separate terminal):
//
//	cd ../catchm-api && npx wrangler dev --port 8787
//
// local R2 must already have a seeded v9.9.9 release (latest.json +
// installer + matching .sha256) under the RELEASES bucket.
//
// Run:
//
//	go test -tags e2e ./e2e/...
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spacingmind/catchm/internal/meeting"
	"github.com/spacingmind/catchm/internal/pairsync"
	"github.com/spacingmind/catchm/internal/update"
)

func workerHost() string {
	if v := os.Getenv("E2E_WORKER_HOST"); v != "" {
		return v
	}
	return "127.0.0.1:8787"
}

func updateBaseURL() string { return "http://" + workerHost() + "/update" }

// cloudRepoDir locates the catchm-api checkout this test shells
// out to for local R2 mutation (wrangler r2 object get/put/delete
// --local) — a sibling of this repo's own checkout by default.
func cloudRepoDir(t *testing.T) string {
	t.Helper()
	if v := os.Getenv("CATCHM_CLOUD_DIR"); v != "" {
		return v
	}
	dir := filepath.Join("..", "..", "catchm-api")
	if _, err := os.Stat(filepath.Join(dir, "wrangler.toml")); err != nil {
		t.Fatalf("catchm-api checkout not found at %s (set CATCHM_CLOUD_DIR): %v", dir, err)
	}
	return dir
}

func requireWorkerUp(t *testing.T) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", workerHost(), 500*time.Millisecond)
	if err != nil {
		t.Skipf("wrangler dev not reachable on %s (%v) — start it: cd ../catchm-api && npx wrangler dev --port 8787", workerHost(), err)
	}
	conn.Close()
}

// r2Local runs `wrangler r2 object <verb> ...` against the catchm-api
// checkout's LOCAL persisted state (never --remote): this is the same
// on-disk state the running `wrangler dev` reads from, so a put here
// is visible to the next HTTP request with no restart needed.
func r2Local(t *testing.T, args ...string) []byte {
	t.Helper()
	dir := cloudRepoDir(t)
	full := append([]string{"wrangler", "r2", "object"}, args...)
	full = append(full, "--local")
	cmd := exec.Command("npx", full...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("npx %s (in %s): %v\n%s", strings.Join(full, " "), dir, err, out)
	}
	return out
}

// backupAndRestore snapshots key to a temp file via `wrangler r2
// object get --local` and registers a cleanup that puts it straight
// back, byte-for-byte, regardless of what the test does to it.
func backupAndRestore(t *testing.T, key string) {
	t.Helper()
	backup := filepath.Join(t.TempDir(), "backup")
	r2Local(t, "get", key, "--file", backup)
	t.Cleanup(func() {
		r2Local(t, "put", key, "--file", backup)
	})
}

// --- Part A: update endpoints, against the real Worker ---

func TestUpdateCheckForUpdateAvailableAndUpToDate(t *testing.T) {
	requireWorkerUp(t)
	c := update.NewReleaseClient(updateBaseURL())

	info, err := update.CheckForUpdate(context.Background(), c, "1.0.0")
	if err != nil {
		t.Fatalf("CheckForUpdate(1.0.0): %v", err)
	}
	if info == nil || info.Version != "v9.9.9" {
		t.Fatalf("info = %+v, want v9.9.9 available", info)
	}

	info, err = update.CheckForUpdate(context.Background(), c, "9.9.9")
	if err != nil {
		t.Fatalf("CheckForUpdate(9.9.9): %v", err)
	}
	if info != nil {
		t.Fatalf("info = %+v, want up to date (nil)", info)
	}
}

func TestUpdateDownloadAndVerifySuccess(t *testing.T) {
	requireWorkerUp(t)
	c := update.NewReleaseClient(updateBaseURL())

	rel, err := c.Latest(context.Background())
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	verified, err := update.DownloadAndVerify(context.Background(), c, rel)
	if err != nil {
		t.Fatalf("DownloadAndVerify: %v", err)
	}
	defer os.Remove(verified.Path)

	data, err := os.ReadFile(verified.Path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != verified.SHA256 {
		t.Fatalf("SHA256 = %s, recomputed = %x", verified.SHA256, sum)
	}
}

func TestUpdateChecksumMismatchRejectedNoTempFileLeftBehind(t *testing.T) {
	requireWorkerUp(t)
	const key = "catchm-releases/v9.9.9/catchm-desktop-amd64-installer.exe.sha256"
	backupAndRestore(t, key)

	wrongFile := filepath.Join(t.TempDir(), "wrong.sha256")
	wrongLine := strings.Repeat("0", 64) + "  catchm-desktop-amd64-installer.exe\n"
	if err := os.WriteFile(wrongFile, []byte(wrongLine), 0o644); err != nil {
		t.Fatal(err)
	}
	r2Local(t, "put", key, "--file", wrongFile)

	before, err := filepath.Glob(filepath.Join(os.TempDir(), "catchm-update-*"))
	if err != nil {
		t.Fatal(err)
	}

	c := update.NewReleaseClient(updateBaseURL())
	rel, err := c.Latest(context.Background())
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	verified, err := update.DownloadAndVerify(context.Background(), c, rel)
	var mism *update.ChecksumMismatchError
	if !errors.As(err, &mism) {
		t.Fatalf("error = %v, want *ChecksumMismatchError", err)
	}
	if verified.Path != "" {
		t.Fatal("verified installer returned despite mismatch")
	}

	after, err := filepath.Glob(filepath.Join(os.TempDir(), "catchm-update-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(after) > len(before) {
		t.Fatalf("leftover catchm-update-* temp file(s): before=%v after=%v", before, after)
	}
}

func TestUpdateNoReleaseYetIsErrNoRelease(t *testing.T) {
	requireWorkerUp(t)
	const key = "catchm-releases/latest.json"
	backupAndRestore(t, key)

	r2Local(t, "delete", key)

	c := update.NewReleaseClient(updateBaseURL())
	if _, err := c.Latest(context.Background()); !errors.Is(err, update.ErrNoRelease) {
		t.Fatalf("Latest error = %v, want ErrNoRelease", err)
	}
	if _, err := update.CheckForUpdate(context.Background(), c, "1.0.0"); !errors.Is(err, update.ErrNoRelease) {
		t.Fatalf("CheckForUpdate error = %v, want ErrNoRelease", err)
	}
}

// --- Part B: pair sync, through the real relay ---

func newPairOptions(t *testing.T, name, id string) pairsync.Options {
	t.Helper()
	dir := t.TempDir()
	store, err := meeting.NewStore(filepath.Join(dir, "meetings"))
	if err != nil {
		t.Fatal(err)
	}
	return pairsync.Options{Store: store, StateDir: dir, RelayURL: "http://" + workerHost(), DeviceName: name, DeviceID: strings.Repeat(id, 32)}
}

func TestPairSyncThroughRealRelay(t *testing.T) {
	requireWorkerUp(t)
	a, b := newPairOptions(t, "Mac", "a"), newPairOptions(t, "PC", "b")
	recording := make([]byte, 30<<20)
	_, _ = rand.Read(recording)
	var ids []string
	for _, side := range []pairsync.Options{a, b} {
		m, err := side.Store.Start("Meeting on "+side.DeviceName, time.Now(), meeting.StartOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(side.Store.Root(), m.ID, "audio.wav"), recording, 0o600); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	code, hosted := make(chan string, 1), make(chan error, 1)
	go func() {
		_, err := pairsync.Host(ctx, a, true, func(c string, _ time.Time) { code <- c })
		hosted <- err
	}()
	var typed string
	select {
	case typed = <-code:
	case err := <-hosted:
		t.Fatalf("host: %v", err)
	}
	start := time.Now()
	res, err := pairsync.Join(ctx, b, typed)
	if err != nil {
		t.Fatalf("guest: %v", err)
	}
	if err := <-hosted; err != nil {
		t.Fatalf("host: %v", err)
	}
	t.Logf("60 MB both ways in %v, %+v", time.Since(start), res)
	for _, side := range []pairsync.Options{a, b} {
		for _, id := range ids {
			got, _ := os.ReadFile(filepath.Join(side.Store.Root(), id, "audio.wav"))
			if !bytes.Equal(got, recording) {
				t.Errorf("%s: recording of %s is missing or damaged", side.DeviceName, id)
			}
		}
	}
	if _, err := pairsync.Join(ctx, b, typed); !errors.Is(err, pairsync.ErrNoHost) {
		t.Errorf("used code: %v", err)
	}
}
