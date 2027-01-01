package tinyasr

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// ErrUnknownPack: no pack in the catalog has that id.
var ErrUnknownPack = errors.New("unknown speech model")

// Store is the folder of downloaded packs. The zero BaseURL downloads
// from the pinned model repository.
type Store struct {
	Dir     string
	BaseURL string
}

// NewStore keeps packs in <home>/models/tinyasr.
func NewStore(home string) *Store {
	return &Store{Dir: filepath.Join(home, "models", "tinyasr")}
}

// Packs lists everything that can be downloaded.
func Packs() []Pack { return catalog }

// Known reports whether a pack has that id.
func Known(id string) bool {
	_, ok := findPack(id)
	return ok
}

func findPack(id string) (Pack, bool) {
	for _, p := range catalog {
		if p.ID == id {
			return p, true
		}
	}
	return Pack{}, false
}

// Path is where an installed pack lives; VADPath and LIDPath the files
// all packs share.
func (s *Store) Path(p Pack) string { return s.path(p.asset) }
func (s *Store) VADPath() string    { return s.path(vadAsset) }
func (s *Store) LIDPath() string    { return s.path(lidAsset) }

func (s *Store) path(a asset) string { return filepath.Join(s.Dir, a.name) }

func (s *Store) has(a asset) bool {
	st, err := os.Stat(s.path(a))
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

// Installed reports whether the pack is ready to use. A file only gets
// its final name after its checksum matched, so existing is enough.
func (s *Store) Installed(p Pack) bool {
	return s.has(p.asset) && s.has(vadAsset) && s.has(lidAsset)
}

// PackFor finds an installed pack that knows lang.
func (s *Store) PackFor(lang string) (Pack, bool) {
	for _, p := range catalog {
		if slices.Contains(p.Languages, lang) && s.Installed(p) {
			return p, true
		}
	}
	return Pack{}, false
}

// Languages are the languages the installed packs know, each once.
func (s *Store) Languages() []string {
	langs := []string{}
	for _, p := range catalog {
		if !s.Installed(p) {
			continue
		}
		for _, l := range p.Languages {
			if !slices.Contains(langs, l) {
				langs = append(langs, l)
			}
		}
	}
	return langs
}

// DownloadSize is what Download would fetch now: the pack plus the
// shared files when they're missing.
func (s *Store) DownloadSize(p Pack) int64 {
	var n int64
	for _, a := range s.missing(p) {
		n += a.size
	}
	return n
}

func (s *Store) missing(p Pack) []asset {
	var out []asset
	for _, a := range []asset{vadAsset, lidAsset, p.asset} {
		if !s.has(a) {
			out = append(out, a)
		}
	}
	return out
}

// Download fetches the pack and the shared files it needs, reporting the
// bytes received. Stopping it (ctx) or a failure leaves nothing behind
// but the files that were already complete.
func (s *Store) Download(ctx context.Context, id string, progress func(done, total int64)) error {
	p, ok := findPack(id)
	if !ok {
		return ErrUnknownPack
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	total := s.DownloadSize(p)
	var done int64
	for _, a := range s.missing(p) {
		if err := s.fetch(ctx, a, func(n int64) {
			done += n
			progress(done, total)
		}); err != nil {
			return err
		}
	}
	return nil
}

// Remove deletes the pack; the shared files (6 MB) stay for the next.
func (s *Store) Remove(id string) error {
	p, ok := findPack(id)
	if !ok {
		return ErrUnknownPack
	}
	if err := os.Remove(s.Path(p)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

var downloadClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	ResponseHeaderTimeout: 30 * time.Second,
	TLSHandshakeTimeout:   15 * time.Second,
}}

// counter hashes and counts what passes through it.
type counter struct {
	r      io.Reader
	report func(int64)
}

func (c counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	if n > 0 {
		c.report(int64(n))
	}
	return n, err
}

// fetch downloads "<name>.gz", unpacking it as it comes, and gives the
// file its name only once the download's checksum is the pinned one.
func (s *Store) fetch(ctx context.Context, a asset, received func(int64)) error {
	base := s.BaseURL
	if base == "" {
		base = defaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+a.name+".gz", nil)
	if err != nil {
		return err
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", a.name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: the server answered %s", a.name, resp.Status)
	}

	tmp, err := os.CreateTemp(s.Dir, a.name+".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	defer tmp.Close()

	sum := sha256.New()
	body := io.TeeReader(counter{io.LimitReader(resp.Body, a.size+1), received}, sum)
	unpack := func() error {
		zr, err := gzip.NewReader(body)
		if err != nil {
			return err
		}
		// Model weights barely compress: anything far past the download's
		// size isn't one of these files.
		if n, err := io.Copy(tmp, io.LimitReader(zr, 4*a.size+1)); err != nil {
			return err
		} else if n > 4*a.size {
			return errors.New("unexpected size")
		}
		_, err = io.Copy(io.Discard, body) // the checksum covers every byte
		return err
	}
	unpackErr := unpack()
	if err := ctx.Err(); err != nil {
		return err
	}
	if unpackErr != nil {
		return fmt.Errorf("download %s: %w", a.name, unpackErr)
	}
	if hex.EncodeToString(sum.Sum(nil)) != a.sha256 {
		return fmt.Errorf("download %s: the file doesn't match its checksum", a.name)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path(a))
}
