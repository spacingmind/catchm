package tinyasr

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

func gz(s string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

func fakeAsset(name, body string) (asset, []byte) {
	b := gz(body)
	sum := sha256.Sum256(b)
	return asset{name: name, size: int64(len(b)), sha256: hex.EncodeToString(sum[:])}, b
}

// testStore swaps the catalog for two small packs served by files, which
// the caller may change.
func testStore(t *testing.T) (*Store, map[string][]byte) {
	t.Helper()
	oldVAD, oldLID, oldCatalog := vadAsset, lidAsset, catalog
	t.Cleanup(func() { vadAsset, lidAsset, catalog = oldVAD, oldLID, oldCatalog })
	files := map[string][]byte{}
	add := func(name, body string) asset {
		a, b := fakeAsset(name, body)
		files["/"+name+".gz"] = b
		return a
	}
	vadAsset, lidAsset = add("vad", "voice"), add("lid", "language")
	catalog = []Pack{
		{ID: "en-es", Languages: []string{"en", "es"}, asset: add("en-es.tzf", "english")},
		{ID: "en-ru", Languages: []string{"en", "ru"}, asset: add("en-ru.tzf", "russian")},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	s := NewStore(t.TempDir())
	s.BaseURL = srv.URL
	return s, files
}

func names(t *testing.T, s *Store) []string {
	t.Helper()
	es, err := os.ReadDir(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestStoreDownloadAndRemove(t *testing.T) {
	s, _ := testStore(t)
	if len(s.Languages()) != 0 {
		t.Fatal("languages before any download")
	}
	want := vadAsset.size + lidAsset.size + catalog[1].size
	var done, total int64
	if err := s.Download(context.Background(), "en-ru", func(d, n int64) { done, total = d, n }); err != nil {
		t.Fatal(err)
	}
	if done != want || total != want {
		t.Fatalf("progress = %d of %d, want %d", done, total, want)
	}
	if b, _ := os.ReadFile(s.Path(catalog[1])); string(b) != "russian" {
		t.Fatalf("pack = %q", b)
	}
	if p, ok := s.PackFor("en"); !ok || p.ID != "en-ru" {
		t.Fatalf("english = %v %v", p.ID, ok)
	}
	// The shared files aren't fetched again, and a language known twice is
	// listed once.
	if n := s.DownloadSize(catalog[0]); n != catalog[0].size {
		t.Fatalf("second download = %d bytes", n)
	}
	if err := s.Download(context.Background(), "en-es", func(int64, int64) {}); err != nil {
		t.Fatal(err)
	}
	if l := s.Languages(); !slices.Equal(l, []string{"en", "es", "ru"}) {
		t.Fatalf("languages = %v", l)
	}
	if err := s.Remove("en-ru"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("en-ru"); err != nil {
		t.Fatalf("removing twice: %v", err)
	}
	if l := s.Languages(); !slices.Equal(l, []string{"en", "es"}) {
		t.Fatalf("languages after remove = %v", l)
	}
}

// Whatever goes wrong, a pack is either complete or not there.
func TestStoreBadDownloads(t *testing.T) {
	cases := []struct {
		name, want string
		body       []byte
	}{
		{"tampered", "checksum", gz("evil")},
		{"cut short", "download en-es.tzf", gz("english")[:12]},
		{"not a model", "download en-es.tzf", []byte("<html>sign in</html>")},
		{"extra bytes", "download en-es.tzf", append(gz("english"), "tail"...)},
		{"missing", "404", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, files := testStore(t)
			files["/en-es.tzf.gz"] = c.body
			if c.body == nil {
				delete(files, "/en-es.tzf.gz")
			}
			err := s.Download(context.Background(), "en-es", func(int64, int64) {})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if n := names(t, s); !slices.Equal(n, []string{"lid", "vad"}) {
				t.Fatalf("left behind: %v", n)
			}
		})
	}
	s, _ := testStore(t)
	if err := s.Download(context.Background(), "../x", nil); !errors.Is(err, ErrUnknownPack) {
		t.Fatalf("unknown pack: %v", err)
	}
	if err := s.Remove("../x"); !errors.Is(err, ErrUnknownPack) {
		t.Fatalf("unknown pack: %v", err)
	}
}

func TestStoreCancel(t *testing.T) {
	s, _ := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := s.Download(ctx, "en-es", func(int64, int64) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if n := names(t, s); len(n) != 0 {
		t.Fatalf("left behind: %v", n)
	}
}

func TestCatalog(t *testing.T) {
	ids := map[string]bool{}
	for _, p := range catalog {
		if ids[p.ID] || len(p.Languages) == 0 || p.size == 0 || len(p.sha256) != 64 {
			t.Errorf("pack %+v", p)
		}
		ids[p.ID] = true
	}
}
