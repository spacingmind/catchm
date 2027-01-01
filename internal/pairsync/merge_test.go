package pairsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spacingmind/catchm/internal/meeting"
	"github.com/spacingmind/catchm/internal/pairsync/pairtest"
)

func twoComputers(t *testing.T) (a, b *computer) {
	_, url := pairtest.New(t)
	return newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
}

// age makes a meeting's files look last edited some time ago.
func (c *computer) age(id string, d time.Duration) {
	then := time.Now().Add(-d)
	for _, p := range c.glob(id, "*") {
		_ = os.Chtimes(p, then, then)
	}
}

// settled fails unless another sync has nothing left to do.
func settled(t *testing.T, a, b *computer) {
	t.Helper()
	if h, _ := mustPair(t, a, b); len(h.Sent)+len(h.Received) != 0 {
		t.Errorf("not settled: %+v", h)
	}
}

func (c *computer) keptAnalysis(id string) string {
	kept := c.glob(id, "conflict-*.analysis.json")
	if len(kept) != 1 {
		return strings.Join(kept, ",")
	}
	data, _ := os.ReadFile(kept[0])
	return string(data)
}

// Finding flows changes only the analysis, so it merges on its own.
func TestAnalysisMergesOnItsOwn(t *testing.T) {
	a, b := twoComputers(t)
	apart, clash, first := a.meeting("Apart", "x"), a.meeting("Clash", "y"), a.meeting("First", "z")
	a.put(apart, analysisFile, []byte("v1"))
	a.put(clash, analysisFile, []byte("v1"))
	mustPair(t, a, b)

	// A renames; B finds flows. Both changes should survive, on both.
	b.put(apart, analysisFile, []byte("v1 and flows from PC"))
	b.age(apart, time.Hour)
	a.rename(apart, "Renamed on Mac")
	b.put(first, analysisFile, []byte("made on PC"))
	a.rename(first, "Renamed too")
	// Both find flows: one wins, the other is kept.
	a.put(clash, analysisFile, []byte("older flows from Mac"))
	a.age(clash, time.Hour)
	b.put(clash, analysisFile, []byte("newer flows from PC"))

	h, g := mustPair(t, a, b)
	for _, c := range []*computer{a, b} {
		if c.title(apart) != "Renamed on Mac" || string(c.get(apart, analysisFile)) != "v1 and flows from PC" {
			t.Errorf("%s: %q, %q", c.opts.DeviceName, c.title(apart), c.get(apart, analysisFile))
		}
		if c.title(first) != "Renamed too" || string(c.get(first, analysisFile)) != "made on PC" {
			t.Errorf("%s: %q, %q", c.opts.DeviceName, c.title(first), c.get(first, analysisFile))
		}
		if got := string(c.get(clash, analysisFile)); got != "newer flows from PC" {
			t.Errorf("%s: clash %q", c.opts.DeviceName, got)
		}
		if c.glob(apart, "conflict-*") != nil || c.glob(first, "conflict-*") != nil {
			t.Error("separate changes aren't a conflict")
		}
	}
	if got := a.keptAnalysis(clash); got != "older flows from Mac" {
		t.Errorf("kept %q", got)
	}
	if len(h.Conflicted) != 1 || h.Conflicted[0] != clash || len(g.Conflicted) != 0 {
		t.Errorf("conflicts: %v, %v", h.Conflicted, g.Conflicted)
	}
	settled(t, b, a)
}

// Two computers that never synced have the same meeting (a copied
// folder), edited on both: the summary and its analysis stay together.
func TestAnalysisGoesWithTheWinningMeeting(t *testing.T) {
	a, b := twoComputers(t)
	id := a.meeting("Call", "x")
	if err := os.CopyFS(filepath.Join(b.store.Root(), id), os.DirFS(filepath.Join(a.store.Root(), id))); err != nil {
		t.Fatal(err)
	}
	a.rename(id, "Summarized on Mac")
	a.put(id, analysisFile, []byte("from Mac"))
	a.age(id, time.Hour)
	b.rename(id, "Newer on PC")

	mustPair(t, a, b)
	if a.title(id) != "Newer on PC" || a.get(id, analysisFile) != nil || b.get(id, analysisFile) != nil {
		t.Errorf("%q, %q, %q", a.title(id), a.get(id, analysisFile), b.get(id, analysisFile))
	}
	if a.keptAnalysis(id) != "from Mac" || len(a.glob(id, "conflict-*.md")) != 1 {
		t.Error("the losing version wasn't kept whole")
	}
	settled(t, a, b)
}

// A copied or restored CatchM folder shares its id and history with the
// original, so the history alone doesn't say who changed what.
func TestCopiedInstallLosesNothing(t *testing.T) {
	_, url := pairtest.New(t)
	a, b := newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
	edited, deleted := a.meeting("Start", "x"), a.meeting("Kept on PC", "y")
	mustPair(t, a, b)
	twin := newComputer(t, url, "Mac copy", 0) // same device id as a
	if err := os.CopyFS(twin.opts.StateDir, os.DirFS(a.opts.StateDir)); err != nil {
		t.Fatal(err)
	}

	// The PC gets an edit from the copy and then meets the original,
	// which was edited too.
	twin.rename(edited, "Edited on the copy")
	twin.rename(deleted, "Edited on the copy, too")
	mustPair(t, twin, b)
	if b.title(edited) != "Edited on the copy" {
		t.Fatal(b.title(edited))
	}
	a.rename(edited, "Edited on the original")
	if err := a.store.Delete(deleted); err != nil {
		t.Fatal(err)
	}
	_, g := mustPair(t, a, b)
	if b.title(edited) != "Edited on the original" || len(g.Conflicted) != 1 || len(b.glob(edited, "conflict-*.md")) != 1 {
		t.Errorf("the copy's edit is lost: %q, %+v", b.title(edited), g)
	}
	// What the original deleted isn't what the PC has now.
	if a.title(deleted) != "Edited on the copy, too" {
		t.Error("newer version not copied")
	}
}

// during runs fn on the first progress a computer makes in copying.
func (c *computer) during(fn func()) {
	var once sync.Once
	c.opts.OnProgress = func(p Progress) {
		if p.DoneBytes > 0 {
			once.Do(fn)
		}
	}
}

func TestDeletingDuringSync(t *testing.T) {
	a, b := twoComputers(t)
	fresh := a.meeting("New with a recording", "x")
	a.put(fresh, "audio.wav", randomBytes(window*2))
	a.put(fresh, analysisFile, []byte("{}"))
	known := b.meeting("Both have it", "y")
	mustPair(t, b, a)
	_ = os.Remove(filepath.Join(b.store.Root(), fresh, "audio.wav"))
	a.rename(known, "Edited")

	b.during(func() {
		for _, id := range []string{fresh, known} {
			if err := b.store.Delete(id); err != nil {
				t.Error(err)
			}
		}
	})
	// Progress runs before the item is put in place, so the delete lands
	// between the lists and the copy.
	mustPair(t, a, b)
	b.opts.OnProgress = nil
	for _, id := range []string{fresh, known} {
		if left := b.glob(id, "*"); left != nil {
			t.Errorf("came back: %v", left)
		}
		if _, err := a.store.Get(id); err != nil {
			t.Errorf("the deletion spread: %v", err)
		}
	}
	if left := b.glob("", ".incoming*"); left != nil {
		t.Errorf("left behind: %v", left)
	}
	settled(t, a, b)
	if _, err := b.store.Get(known); !errors.Is(err, meeting.ErrNotFound) {
		t.Error("the next sync brought it back")
	}
}

// A transcription that starts on either side after the lists were made
// keeps its meeting out of this sync.
func TestMeetingBecomesBusyDuringSync(t *testing.T) {
	for _, side := range []string{"sender", "receiver"} {
		t.Run(side, func(t *testing.T) {
			a, b := twoComputers(t)
			first, second := a.meeting("1", "x"), a.meeting("2", "y")
			mustPair(t, a, b)
			a.rename(first, "1 edited")
			a.rename(second, "2 edited")
			a.put(second, analysisFile, []byte("{}"))
			var mu sync.Mutex
			listed := map[string]int{}
			busy := func(id string) bool {
				mu.Lock()
				defer mu.Unlock()
				listed[id]++
				return id == second && listed[id] > 1 // free when listed
			}
			if side == "sender" {
				a.opts.Busy = busy
			} else {
				b.opts.Busy = busy
			}
			mustPair(t, a, b)
			if b.title(first) != "1 edited" || b.title(second) != "2" || b.get(second, analysisFile) != nil {
				t.Errorf("%q, %q", b.title(first), b.title(second))
			}
			a.opts.Busy, b.opts.Busy = nil, nil
			h, _ := mustPair(t, a, b)
			if b.title(second) != "2 edited" || b.get(second, analysisFile) == nil || len(h.Conflicted) != 0 {
				t.Errorf("not caught up: %q", b.title(second))
			}
		})
	}
}

// An edit in the app that's halfway when the new version arrives: neither
// overwrites the other.
func TestEditDuringSyncSurvives(t *testing.T) {
	a, b := twoComputers(t)
	id := a.meeting("Call", "x")
	mustPair(t, a, b)
	a.rename(id, "Renamed on Mac")
	editing, edited := make(chan struct{}), make(chan error, 1)
	b.during(func() {
		go func() {
			edited <- b.store.UpdateDoc(id, func(m *meeting.Meeting) error {
				close(editing)
				time.Sleep(200 * time.Millisecond) // the new version is here by now
				m.Notes = append(m.Notes, "note from PC")
				return nil
			})
		}()
		<-editing
	})
	mustPair(t, a, b)
	if err := <-edited; err != nil {
		t.Fatal(err)
	}
	kept := b.glob(id, "conflict-*.md")
	if b.title(id) != "Renamed on Mac" || len(kept) != 1 {
		t.Fatalf("%q, kept %v", b.title(id), kept)
	}
	if doc, _ := os.ReadFile(kept[0]); !bytes.Contains(doc, []byte("note from PC")) {
		t.Error("the edit is lost")
	}
}

func TestSweepsWhatAKilledSyncLeft(t *testing.T) {
	a, b := twoComputers(t)
	left := b.opts.Store.Root() + "/" + tmpPrefix + "abc-recording"
	if err := os.WriteFile(left, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if h, g := pair(context.Background(), a, b, true, nil); h.err != nil || g.err != nil {
		t.Fatal(h.err, g.err)
	}
	if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
		t.Error("still there")
	}
}

// Three computers, edited and synced in random order: after every sync
// the two have the same meetings, a second one has nothing to do, and no
// note or flow anyone wrote is gone everywhere (unless its meeting was
// deleted).
func TestRandomEditsConverge(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rnd := mathrand.New(mathrand.NewPCG(seed, 1))
			_, url := pairtest.New(t)
			cs := []*computer{newComputer(t, url, "A", 0), newComputer(t, url, "B", 1), newComputer(t, url, "C", 2)}
			written := map[string]string{} // note or flow to its meeting
			deleted := map[string]bool{}
			for n := range 120 {
				c := cs[rnd.IntN(3)]
				ms, err := c.store.List()
				if err != nil {
					t.Fatal(err)
				}
				token := fmt.Sprintf("<%d>", n)
				switch op := rnd.IntN(10); {
				case op < 2 || len(ms) == 0:
					id := c.meeting("Meeting "+token, "x")
					written[token] = id
				case op < 5:
					id := ms[rnd.IntN(len(ms))].ID
					if err := c.store.UpdateDoc(id, func(m *meeting.Meeting) error { m.Notes = append(m.Notes, token); return nil }); err != nil {
						t.Fatal(err)
					}
					written[token] = id
				case op < 7:
					id := ms[rnd.IntN(len(ms))].ID
					c.put(id, analysisFile, append(c.get(id, analysisFile), token...))
					written[token] = id
				case op < 8 && seed%2 == 0:
					id := ms[rnd.IntN(len(ms))].ID
					if err := c.store.Delete(id); err != nil {
						t.Fatal(err)
					}
					deleted[id] = true
				default:
					o := cs[(slices.Index(cs, c)+1+rnd.IntN(2))%3]
					mustPair(t, c, o)
					sameMeetings(t, c, o)
					settled(t, o, c)
				}
			}
			var all strings.Builder
			for _, c := range cs {
				for _, p := range append(c.glob("*", "*.md"), c.glob("*", "*analysis.json")...) {
					data, _ := os.ReadFile(p)
					all.Write(data)
				}
			}
			for token, id := range written {
				if !deleted[id] && !strings.Contains(all.String(), token) {
					t.Errorf("%s of %s is gone", token, id)
				}
			}
		})
	}
}

func sameMeetings(t *testing.T, a, b *computer) {
	t.Helper()
	for _, p := range a.glob("*", docFile) {
		id := filepath.Base(filepath.Dir(p))
		if b.get(id, docFile) == nil {
			continue // deleted there
		}
		for _, name := range []string{docFile, transcriptFile, analysisFile} {
			if !bytes.Equal(a.get(id, name), b.get(id, name)) {
				t.Errorf("%s/%s differs", id, name)
			}
		}
	}
}
