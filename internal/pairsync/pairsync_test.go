package pairsync

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spacingmind/catchm/internal/meeting"
	"github.com/spacingmind/catchm/internal/pairsync/pairtest"
)

// computer is one installation under test.
type computer struct {
	t     *testing.T
	store *meeting.Store
	opts  Options
}

func newComputer(t *testing.T, relay, name string, id byte) *computer {
	dir := t.TempDir()
	store, err := meeting.NewStore(filepath.Join(dir, "meetings"))
	if err != nil {
		t.Fatal(err)
	}
	return &computer{t: t, store: store, opts: Options{
		Store: store, StateDir: dir, RelayURL: relay, DeviceName: name,
		DeviceID: strings.Repeat(string("abcdef"[id]), 32),
	}}
}

func (c *computer) meeting(title string, lines ...string) string {
	c.t.Helper()
	start := time.Now().Add(-time.Hour)
	m, err := c.store.Start(title, start, meeting.StartOptions{})
	if err != nil {
		c.t.Fatal(err)
	}
	for _, l := range lines {
		if _, err := c.store.Append(m.ID, meeting.Utterance{At: start, Text: l}); err != nil {
			c.t.Fatal(err)
		}
	}
	if err := c.store.End(m.ID, start.Add(time.Minute)); err != nil {
		c.t.Fatal(err)
	}
	return m.ID
}

func (c *computer) rename(id, title string) {
	c.t.Helper()
	if err := c.store.UpdateDoc(id, func(m *meeting.Meeting) error { m.Title = title; return nil }); err != nil {
		c.t.Fatal(err)
	}
}

func (c *computer) title(id string) string {
	c.t.Helper()
	m, err := c.store.Get(id)
	if err != nil {
		c.t.Fatal(err)
	}
	return m.Title
}

func (c *computer) put(id, name string, data []byte) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.store.Root(), id, name), data, 0o600); err != nil {
		c.t.Fatal(err)
	}
}

func (c *computer) get(id, name string) []byte {
	data, _ := os.ReadFile(filepath.Join(c.store.Root(), id, name))
	return data
}

func (c *computer) glob(id, pattern string) []string {
	m, _ := filepath.Glob(filepath.Join(c.store.Root(), id, pattern))
	return m
}

type outcome struct {
	res *Result
	err error
}

// pair runs a whole pairing. typed lets a test change the code.
func pair(ctx context.Context, a, b *computer, audio bool, typed func(string) string) (host, guest outcome) {
	code := make(chan string, 1)
	hosted := make(chan outcome, 1)
	go func() {
		res, err := Host(ctx, a.opts, audio, func(c string, _ time.Time) { code <- c })
		hosted <- outcome{res, err}
	}()
	select {
	case c := <-code:
		if typed != nil {
			c = typed(c)
		}
		guest.res, guest.err = Join(ctx, b.opts, c)
		host = <-hosted
	case host = <-hosted:
	}
	return host, guest
}

func mustPair(t *testing.T, a, b *computer) (host, guest *Result) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	h, g := pair(ctx, a, b, true, nil)
	if h.err != nil || g.err != nil {
		t.Fatalf("host: %v, guest: %v", h.err, g.err)
	}
	return h.res, g.res
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func TestSyncCopiesEverythingBothWays(t *testing.T) {
	relay, url := pairtest.New(t)
	a, b := newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
	recording := randomBytes(window*2 + 12345) // needs acks to get through
	one := a.meeting("Budget review", "a secret plan")
	a.put(one, "audio.wav", recording)
	a.put(one, analysisFile, []byte(`{"topics":[]}`))
	two := b.meeting("Standup", "hello")
	b.put(two, batchFile, []byte("{}\n"))
	b.put(two, "audio.m4a", recording[:window+7])

	h, g := mustPair(t, a, b)
	if h.PeerName != "PC" || g.PeerName != "Mac" {
		t.Errorf("peers %q, %q", h.PeerName, g.PeerName)
	}
	if len(h.Sent) != 1 || len(h.Received) != 1 || len(g.Sent) != 1 || len(g.Received) != 1 {
		t.Errorf("host %+v guest %+v", h, g)
	}
	for _, id := range []string{one, two} {
		for _, name := range []string{docFile, transcriptFile, batchFile, analysisFile, "audio.wav", "audio.m4a"} {
			if !bytes.Equal(a.get(id, name), b.get(id, name)) {
				t.Errorf("%s/%s differs", id, name)
			}
		}
	}
	if !bytes.Equal(b.get(one, "audio.wav"), recording) {
		t.Error("recording is damaged")
	}
	if bytes.Contains(relay.Seen(), []byte("secret plan")) || bytes.Contains(relay.Seen(), []byte(one)) {
		t.Error("the relay saw plain text")
	}

	// Nothing changed: nothing moves.
	h, g = mustPair(t, b, a)
	if len(h.Sent)+len(h.Received)+len(g.Sent)+len(g.Received) != 0 {
		t.Errorf("second run moved something: %+v %+v", h, g)
	}
	if left := append(a.glob("*", ".incoming*"), b.glob("*", ".incoming*")...); left != nil {
		t.Errorf("left behind: %v", left)
	}
}

func TestSyncMergesEdits(t *testing.T) {
	_, url := pairtest.New(t)
	a, b := newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
	oneSide, bothSides := a.meeting("One", "x"), a.meeting("Both", "y")
	a.put(oneSide, analysisFile, []byte("stale"))
	mustPair(t, a, b)

	b.rename(oneSide, "One, renamed on PC")
	if err := os.Remove(filepath.Join(b.store.Root(), oneSide, analysisFile)); err != nil {
		t.Fatal(err)
	}
	a.rename(bothSides, "Older edit on Mac")
	old := time.Now().Add(-10 * time.Minute)
	for _, f := range []string{docFile, transcriptFile} {
		_ = os.Chtimes(filepath.Join(a.store.Root(), bothSides, f), old, old)
	}
	b.rename(bothSides, "Newer edit on PC")

	h, g := mustPair(t, a, b)
	for _, c := range []*computer{a, b} {
		if got := c.title(oneSide); got != "One, renamed on PC" {
			t.Errorf("one side: %q", got)
		}
		if got := c.title(bothSides); got != "Newer edit on PC" {
			t.Errorf("both sides: %q", got)
		}
	}
	if a.get(oneSide, analysisFile) != nil {
		t.Error("stale analysis kept")
	}
	if len(h.Conflicted) != 1 || h.Conflicted[0] != bothSides || len(g.Conflicted) != 0 {
		t.Errorf("conflicts: %v, %v", h.Conflicted, g.Conflicted)
	}
	kept := a.glob(bothSides, "conflict-*.md")
	if len(kept) != 1 {
		t.Fatalf("kept %v", kept)
	}
	if doc, _ := os.ReadFile(kept[0]); !bytes.Contains(doc, []byte("Older edit on Mac")) {
		t.Error("the losing edit wasn't kept")
	}
	if a.glob(oneSide, "conflict-*") != nil {
		t.Error("a one-sided edit isn't a conflict")
	}
	h, g = mustPair(t, a, b)
	if len(h.Sent)+len(h.Received) != 0 {
		t.Errorf("not settled: %+v %+v", h, g)
	}
}

func TestSyncDeletionsAndBusyMeetings(t *testing.T) {
	_, url := pairtest.New(t)
	a, b := newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
	gone, revived, live := a.meeting("Gone", "x"), a.meeting("Revived", "y"), ""
	mustPair(t, a, b)
	for _, id := range []string{gone, revived} {
		if err := b.store.Delete(id); err != nil {
			t.Fatal(err)
		}
	}
	a.rename(revived, "Edited since")
	live = a.meeting("Being recorded", "z")
	a.opts.Busy = func(id string) bool { return id == live }

	mustPair(t, a, b)
	if _, err := b.store.Get(gone); !errors.Is(err, meeting.ErrNotFound) {
		t.Error("a deleted meeting came back")
	}
	if a.title(gone) != "Gone" {
		t.Error("a deletion spread")
	}
	if b.title(revived) != "Edited since" {
		t.Error("an edit made after the deletion was lost")
	}
	if _, err := b.store.Get(live); !errors.Is(err, meeting.ErrNotFound) {
		t.Error("a meeting being recorded was copied")
	}
}

func TestSyncWithoutRecordings(t *testing.T) {
	_, url := pairtest.New(t)
	a, b := newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
	id := a.meeting("Call", "x")
	a.put(id, "audio.wav", []byte("riff"))
	h, g := pair(context.Background(), a, b, false, nil)
	if h.err != nil || g.err != nil {
		t.Fatal(h.err, g.err)
	}
	if b.title(id) != "Call" || b.get(id, "audio.wav") != nil {
		t.Error("want the meeting without its recording")
	}
}

func TestWrongCode(t *testing.T) {
	_, url := pairtest.New(t)
	a, b := newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
	id := a.meeting("Private", "x")
	var code string
	h, g := pair(context.Background(), a, b, true, func(c string) string {
		code = c
		last := "A"
		if strings.HasSuffix(c, "A") {
			last = "B"
		}
		return c[:len(c)-1] + last
	})
	if !errors.Is(h.err, ErrWrongCode) || !errors.Is(g.err, ErrWrongCode) {
		t.Fatalf("host: %v, guest: %v", h.err, g.err)
	}
	if _, err := b.store.Get(id); err == nil {
		t.Error("a wrong code got a meeting")
	}
	// The code is spent, even for someone who has it right.
	if _, err := Join(context.Background(), b.opts, code); !errors.Is(err, ErrNoHost) {
		t.Errorf("reused code: %v", err)
	}
	if _, err := Join(context.Background(), b.opts, "ABC-10"); !errors.Is(err, ErrBadCode) {
		t.Errorf("malformed code: %v", err)
	}
}

func TestLostConnectionLeavesNothingHalfDone(t *testing.T) {
	relay, url := pairtest.New(t)
	a, b := newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
	id := a.meeting("Long call", "x")
	recording := randomBytes(3 << 20)
	a.put(id, "audio.wav", recording)
	relay.CutAfter(1 << 20)

	h, g := pair(context.Background(), a, b, true, nil)
	if h.err == nil || g.err == nil {
		t.Fatalf("want errors, got %v, %v", h.err, g.err)
	}
	if b.title(id) != "Long call" {
		t.Error("the text that did arrive should stay")
	}
	if left := b.glob(id, "*audio*"); left != nil || b.glob(id, ".incoming*") != nil {
		t.Errorf("half a recording: %v", left)
	}

	relay.CutAfter(0)
	mustPair(t, a, b)
	if !bytes.Equal(b.get(id, "audio.wav"), recording) {
		t.Error("the next run didn't finish the recording")
	}
	if b.glob(id, "conflict-*") != nil {
		t.Error("an interrupted run caused a conflict")
	}
}

func TestCancel(t *testing.T) {
	_, url := pairtest.New(t)
	a, b := newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
	a.put(a.meeting("Call", "x"), "audio.wav", randomBytes(window*3))

	// While waiting.
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := Host(ctx, a.opts, true, func(string, time.Time) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled wait: %v", err)
	}

	// While copying: the other side is told.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	a.opts.OnProgress = func(p Progress) {
		if p.DoneBytes > 0 {
			cancel()
		}
	}
	code := make(chan string, 1)
	hosted := make(chan error, 1)
	go func() {
		_, err := Host(ctx, a.opts, true, func(c string, _ time.Time) { code <- c })
		hosted <- err
	}()
	_, err := Join(context.Background(), b.opts, <-code)
	if !errors.Is(err, ErrPeerCanceled) {
		t.Errorf("guest: %v", err)
	}
	if err := <-hosted; !errors.Is(err, context.Canceled) {
		t.Errorf("host: %v", err)
	}
}

func TestNoSpace(t *testing.T) {
	_, url := pairtest.New(t)
	a, b := newComputer(t, url, "Mac", 0), newComputer(t, url, "PC", 1)
	id := a.meeting("Call", "x")
	b.opts.FreeBytes = func() int64 { return keepFree }
	h, g := pair(context.Background(), a, b, true, nil)
	if !errors.Is(h.err, ErrPeerNoSpace) || !errors.Is(g.err, ErrNoSpace) {
		t.Errorf("host: %v, guest: %v", h.err, g.err)
	}
	if _, err := b.store.Get(id); err == nil {
		t.Error("copied anyway")
	}

	// A full computer that only sends is fine.
	b.opts.FreeBytes = nil
	a.opts.FreeBytes = func() int64 { return 0 }
	mustPair(t, a, b)
	if b.title(id) != "Call" {
		t.Error("not copied")
	}
}

func TestOffline(t *testing.T) {
	a := newComputer(t, "http://127.0.0.1:1", "Mac", 0)
	if _, err := Join(context.Background(), a.opts, "ABCD-EFGH"); !errors.Is(err, ErrOffline) {
		t.Error(err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	a.opts.RelayURL = srv.URL
	if _, err := Host(context.Background(), a.opts, true, func(string, time.Time) {}); !errors.Is(err, ErrUnavailable) {
		t.Error(err)
	}
}

// A connection that drops before the relay answers is tried again.
func TestRetriesADroppedConnection(t *testing.T) {
	_, relay := pairtest.New(t)
	target, err := url.Parse(relay)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var drops atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("role") == "guest" && drops.Add(1) <= 2 {
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()
	a, b := newComputer(t, relay, "Mac", 0), newComputer(t, srv.URL, "PC", 1)
	id := a.meeting("Call", "x")
	mustPair(t, a, b)
	if b.title(id) != "Call" || drops.Load() != 3 {
		t.Errorf("%d tries", drops.Load())
	}
}

func TestReceiverRejectsUnsafeNames(t *testing.T) {
	s := &session{expect: map[string]step{}, out: newOutbox()}
	for _, m := range []message{
		{ID: "abc", Kind: kindMeeting, Files: []fileInfo{{"../../evil", 1}}},
		{ID: "abc", Kind: kindAudio, Files: []fileInfo{{"audio.wav/../../x", 1}}},
		{ID: "abc", Kind: kindAnalysis, Files: []fileInfo{{docFile, 1}}},
		{ID: "abc", Kind: kindMeeting, Files: []fileInfo{{docFile, -1}}},
		{ID: "abc", Kind: kindMeeting, Files: []fileInfo{{docFile, maxCoreSize + 1}}},
		{ID: "abc", Kind: kindMeeting, Files: []fileInfo{{docFile, 1}, {transcriptFile, math.MaxInt64}, {batchFile, math.MaxInt64}}},
		{ID: "abc", Kind: kindAudio, Files: []fileInfo{{"audio.wav", math.MaxInt64}}},
		{ID: "abc", Kind: kindAudio},
		{ID: "abc", Kind: kindAudio, Files: []fileInfo{{"audio.wav", 0}, {"audio.mp3", 0}}},
		{ID: "abc", Kind: kindAnalysis},
	} {
		s.expect[stepKey(m.ID, m.Kind)] = step{id: m.ID, kind: m.Kind}
		if err := s.receiveItem(m); !errors.Is(err, errProtocol) {
			t.Errorf("%+v: %v", m, err)
		}
	}
	if err := s.receiveItem(message{ID: "never-planned", Kind: kindMeeting}); !errors.Is(err, errProtocol) {
		t.Errorf("unplanned item: %v", err)
	}
	for _, id := range []string{"..", "a/b", `a\b`, ".x", ""} {
		if idRE.MatchString(id) {
			t.Errorf("id %q accepted", id)
		}
	}
}
