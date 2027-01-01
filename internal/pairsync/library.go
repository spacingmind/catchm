package pairsync

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/spacingmind/catchm/internal/meeting"
)

// Meeting file names, mirroring internal/meeting's on-disk layout.
const (
	docFile        = "meeting.md"
	transcriptFile = "utterances.jsonl"
	batchFile      = "utterances.v2.jsonl"
	analysisFile   = meeting.AnalysisFile
)

// coreFiles are the files that make up a meeting's content, in the order
// they're written: meeting.md last, because a folder without it isn't a
// meeting yet.
var coreFiles = []string{transcriptFile, batchFile, docFile}

// Ids and file names arrive from another computer and become paths.
var (
	idRE    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	audioRE = regexp.MustCompile(`^audio\.[a-z0-9]{1,8}$`)
)

// entry describes one meeting in a library.
type entry struct {
	ID string `json:"id"`
	// Sum identifies the core files' content; Base is Sum as it was on
	// both computers after their last sync, "" if never.
	Sum  string `json:"sum"`
	Base string `json:"base,omitempty"`
	Mod  int64  `json:"mod"` // last edit, Unix ms
	Size int64  `json:"size"`
	// Busy: being recorded right now, so leave it alone.
	Busy bool `json:"busy,omitempty"`

	Analysis     string `json:"analysis,omitempty"` // checksum; "" if none
	AnalysisMod  int64  `json:"analysis_mod,omitempty"`
	AnalysisSize int64  `json:"analysis_size,omitempty"`

	Audio     string `json:"audio,omitempty"` // file name; "" if none
	AudioSize int64  `json:"audio_size,omitempty"`
}

type library struct {
	store *meeting.Store
	busy  func(id string) bool
}

func (l library) path(id, name string) string { return filepath.Join(l.store.Root(), id, name) }

// core is a meeting's content files (absent or empty ones left out) and
// when they were last edited.
type core struct {
	files map[string][]byte
	mod   int64
}

func (l library) readCore(id string) (core, error) {
	c := core{files: map[string][]byte{}}
	for _, name := range coreFiles {
		data, err := os.ReadFile(l.path(id, name))
		if errors.Is(err, os.ErrNotExist) && name != docFile {
			continue
		}
		if err != nil {
			return core{}, err
		}
		if len(data) == 0 {
			continue
		}
		c.files[name] = data
		if st, err := os.Stat(l.path(id, name)); err == nil {
			c.mod = max(c.mod, st.ModTime().UnixMilli())
		}
	}
	return c, nil
}

func (c core) sum() string {
	h := sha256.New()
	var n [8]byte
	for _, name := range coreFiles {
		data, ok := c.files[name]
		if !ok {
			continue
		}
		_, _ = io.WriteString(h, name+"\x00")
		binary.BigEndian.PutUint64(n[:], uint64(len(data)))
		h.Write(n[:])
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (c core) size() (n int64) {
	for _, data := range c.files {
		n += int64(len(data))
	}
	return n
}

// entries lists every meeting. Unreadable folders are left out, as the
// app itself does.
func (l library) entries(base map[string]string) (map[string]entry, error) {
	meetings, err := l.store.List()
	if err != nil {
		return nil, err
	}
	out := make(map[string]entry, len(meetings))
	for _, m := range meetings {
		if !idRE.MatchString(m.ID) {
			continue
		}
		c, err := l.readCore(m.ID)
		if err != nil {
			continue
		}
		e := entry{ID: m.ID, Sum: c.sum(), Base: base[m.ID], Mod: c.mod, Size: c.size(), Busy: l.busy != nil && l.busy(m.ID)}
		if data, err := os.ReadFile(l.path(m.ID, analysisFile)); err == nil {
			sum := sha256.Sum256(data)
			e.Analysis, e.AnalysisSize = hex.EncodeToString(sum[:]), int64(len(data))
			if st, err := os.Stat(l.path(m.ID, analysisFile)); err == nil {
				e.AnalysisMod = st.ModTime().UnixMilli()
			}
		}
		if p, err := l.store.AudioPath(m.ID); err == nil && audioRE.MatchString(filepath.Base(p)) {
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
				e.Audio, e.AudioSize = filepath.Base(p), st.Size()
			}
		}
		out[m.ID] = e
	}
	return out, nil
}

// applyCore makes a received version the local one. The local version is
// kept as conflict-<time> files when keep says so.
func (l library) applyCore(id string, c core, keep, dropAnalysis bool) error {
	if len(c.files[docFile]) == 0 {
		return errProtocol
	}
	if err := os.MkdirAll(filepath.Join(l.store.Root(), id), 0o700); err != nil {
		return err
	}
	if keep {
		if err := l.keepConflict(id); err != nil {
			return err
		}
	}
	for _, name := range coreFiles {
		data, ok := c.files[name]
		if !ok {
			if err := removeIfExists(l.path(id, name)); err != nil {
				return err
			}
			continue
		}
		if err := l.write(id, name, data, c.mod); err != nil {
			return err
		}
	}
	// analysis.json is derived from the summary in meeting.md, so one
	// the winning version doesn't have is stale.
	if dropAnalysis {
		return removeIfExists(l.path(id, analysisFile))
	}
	return nil
}

func (l library) keepConflict(id string) error {
	ts := time.Now().UnixMilli()
	for name, suffix := range map[string]string{
		docFile: ".md", transcriptFile: ".jsonl", batchFile: ".v2.jsonl", analysisFile: ".analysis.json",
	} {
		data, err := os.ReadFile(l.path(id, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := os.WriteFile(l.path(id, fmt.Sprintf("conflict-%d%s", ts, suffix)), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// write replaces one file in a meeting's folder in a single step and
// keeps the original edit time, which decides later conflicts.
func (l library) write(id, name string, data []byte, mod int64) error {
	tmp := l.path(id, ".incoming-"+name)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return l.commit(tmp, l.path(id, name), mod)
}

func (l library) commit(tmp, dst string, mod int64) error {
	if mod > 0 {
		t := time.UnixMilli(mod)
		_ = os.Chtimes(tmp, t, t)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// peerState is what this computer remembers about one other computer:
// each meeting's checksum when they last agreed. No secrets.
type peerState struct {
	Name     string            `json:"name"`
	LastSync time.Time         `json:"last_sync"`
	Meetings map[string]string `json:"meetings"`
}

func statePath(dir, peerID string) string { return filepath.Join(dir, "pair-"+peerID+".json") }

func loadState(dir, peerID string) peerState {
	var st peerState
	if raw, err := os.ReadFile(statePath(dir, peerID)); err == nil {
		// A damaged file only costs the merge history: differing
		// meetings are then kept as conflicts rather than overwritten.
		_ = json.Unmarshal(raw, &st)
	}
	if st.Meetings == nil {
		st.Meetings = map[string]string{}
	}
	return st
}

func saveState(dir, peerID string, st peerState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := statePath(dir, peerID) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, statePath(dir, peerID))
}
