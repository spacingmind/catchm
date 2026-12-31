package stt

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spacingmind/catchm/internal/audio"
	"github.com/spacingmind/catchm/internal/tinyasr"
)

// fakeTinyASR stands in for the native library: one word per second of
// audio, named after the language, "speech" being any non-zero sample.
type fakeTinyASR struct {
	mu       sync.Mutex
	langs    []string // sessions and files opened
	open     int      // objects not closed yet
	pushErr  error
	pushGate chan struct{} // when set, each Push waits for it
	detected string
}

func (f *fakeTinyASR) track(n int) {
	f.mu.Lock()
	f.open += n
	f.mu.Unlock()
}

type fakeRec struct {
	f    *fakeTinyASR
	lang string
	n    int
	said int
	done bool
}

func (r *fakeRec) words(all bool) []tinyasr.Word {
	var ws []tinyasr.Word
	for (r.said+1)*audio.SampleRate <= r.n || (all && r.said*audio.SampleRate < r.n) {
		at := float64(r.said)
		ws = append(ws, tinyasr.Word{Text: r.lang, Start: at, End: min(at+0.9, float64(r.n)/audio.SampleRate)})
		r.said++
	}
	return ws
}

func (r *fakeRec) Session(lang string) (tinyasr.Session, error) {
	r.f.track(1)
	r.f.langs = append(r.f.langs, lang)
	return fakeSession{&fakeRec{f: r.f, lang: lang}}, nil
}

func (r *fakeRec) File(lang string) (tinyasr.File, error) {
	r.f.track(1)
	r.f.langs = append(r.f.langs, lang)
	return fakeFile{&fakeRec{f: r.f, lang: lang}}, nil
}
func (r *fakeRec) Close() { r.f.track(-1) }

type fakeSession struct{ *fakeRec }

func (s fakeSession) Push(p []float32) ([]tinyasr.Word, error) {
	if s.f.pushGate != nil {
		<-s.f.pushGate
	}
	s.n += len(p)
	return s.words(false), s.f.pushErr
}
func (s fakeSession) Finish() ([]tinyasr.Word, error) { return s.words(true), nil }

type fakeFile struct{ *fakeRec }

func (s fakeFile) Push(p []float32) { s.n += len(p) }
func (s fakeFile) Finish()          { s.done = true }
func (s fakeFile) Next() ([]tinyasr.Word, error) {
	return s.words(s.done), nil
}

type fakeDetector struct{ f *fakeTinyASR }

func (d fakeDetector) Speech(p []float32) int {
	n := 0
	for _, v := range p {
		if v != 0 {
			n++
		}
	}
	return n
}
func (d fakeDetector) Detect(p []float32, c []string) (string, bool) {
	return d.f.detected, d.Speech(p) > 0 && slices.Contains(c, d.f.detected)
}
func (d fakeDetector) Close() { d.f.track(-1) }

// tinyasrTest returns an engine with packs "installed" and the fake.
func tinyasrTest(t *testing.T, packs ...string) (*TinyASREngine, *fakeTinyASR) {
	t.Helper()
	store := tinyasr.NewStore(t.TempDir())
	if err := os.MkdirAll(store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	put := func(p string) {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range tinyasr.Packs() {
		if slices.Contains(packs, p.ID) {
			put(store.VADPath())
			put(store.LIDPath())
			put(store.Path(p))
		}
	}
	f := &fakeTinyASR{}
	e := NewTinyASREngine(store)
	e.open = func(string, string) (tinyasr.Recognizer, error) { f.track(1); return &fakeRec{f: f}, nil }
	e.openDetector = func(string, string) (tinyasr.Detector, error) { f.track(1); return fakeDetector{f}, nil }
	return e, f
}

func tone(seconds float64, v int16) PCM {
	b := make(PCM, int(seconds*audio.SampleRate)*2)
	for i := 0; i < len(b); i += 2 {
		binary.LittleEndian.PutUint16(b[i:], uint16(v))
	}
	return b
}

// streamAll sends chunks in 20 ms ticks, ends the audio and collects.
func streamAll(t *testing.T, e *TinyASREngine, opts Options, chunks ...PCM) []Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	in, out, err := e.Stream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(in)
		for _, c := range chunks {
			for len(c) > 0 {
				n := min(640, len(c))
				in <- c[:n]
				c = c[n:]
			}
		}
	}()
	var rs []Result
	for r := range out {
		rs = append(rs, r)
	}
	if ctx.Err() != nil {
		t.Fatal("stream didn't end")
	}
	return rs
}

func TestTinyASRStream(t *testing.T) {
	e, f := tinyasrTest(t, "vi", "en-es-it-pt")
	rs := streamAll(t, e, Options{Lang: "vi-VN"}, tone(2.5, 1000))
	if len(rs) != 3 || rs[0].Text != "vi" || !rs[0].Final || rs[2].Start != 2*time.Second || !rs[2].Timed() {
		t.Fatalf("results = %+v", rs)
	}
	if f.open != 0 {
		t.Fatalf("%d native objects left open", f.open)
	}
	if st, _ := e.EngineStatus(); st != EngineStreaming {
		t.Fatalf("status = %s", st)
	}
}

// Without a language, silence is waited out (and dropped), then the
// detected language is used, with times still from the meeting's start.
func TestTinyASRDetectsLanguage(t *testing.T) {
	e, f := tinyasrTest(t, "vi", "en-es-it-pt")
	f.detected = "es"
	rs := streamAll(t, e, Options{}, tone(70, 0), tone(5, 1000))
	if !slices.Equal(f.langs, []string{"es"}) {
		t.Fatalf("languages = %v", f.langs)
	}
	if last := rs[len(rs)-1]; last.Text != "es" || last.End < 74*time.Second || last.End > 75*time.Second {
		t.Fatalf("last = %+v", last)
	}
	if f.open != 0 {
		t.Fatalf("%d native objects left open", f.open)
	}

	// Too short to be sure: still decided at the end.
	f.langs = nil
	if rs := streamAll(t, e, Options{}, tone(1, 1000)); len(rs) != 1 || rs[0].Text != "es" {
		t.Fatalf("short = %+v", rs)
	}
	// Nobody spoke.
	if rs := streamAll(t, e, Options{}, tone(4, 0)); len(rs) != 0 {
		t.Fatalf("silence = %+v", rs)
	}
}

// One downloaded language is no question at all.
func TestTinyASROnlyLanguage(t *testing.T) {
	e, f := tinyasrTest(t, "vi")
	e.openDetector = nil
	streamAll(t, e, Options{}, tone(1, 1000))
	if !slices.Equal(f.langs, []string{"vi"}) {
		t.Fatalf("languages = %v", f.langs)
	}
}

func TestTinyASRRefuses(t *testing.T) {
	none, _ := tinyasrTest(t)
	vi, _ := tinyasrTest(t, "vi")
	cases := []struct {
		name string
		e    *TinyASREngine
		opts Options
		want string
	}{
		{"no model", none, Options{}, ErrTinyASRNoModel.Error()},
		{"other language", vi, Options{Lang: "ja"}, "no model for this meeting's language (ja)"},
		{"two-way", vi, Options{Lang: "vi", LanguageB: "en", TwoWay: true}, ErrTinyASRTwoWay.Error()},
	}
	for _, c := range cases {
		if _, _, err := c.e.Stream(context.Background(), c.opts); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: stream err = %v", c.name, err)
		}
		if _, err := c.e.TranscribeFile(context.Background(), "x.wav", c.opts); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: file err = %v", c.name, err)
		}
	}
}

// A recognizer that fails mid-meeting is reported, and never blocks the
// audio (the recording comes from the same feeder).
func TestTinyASRFailureKeepsRecording(t *testing.T) {
	e, f := tinyasrTest(t, "vi")
	f.pushErr = errors.New("boom")
	streamAll(t, e, Options{Lang: "vi"}, tone(3, 1000))
	if st, msg := e.EngineStatus(); st != EngineError || !strings.Contains(msg, "boom") {
		t.Fatalf("status = %s %q", st, msg)
	}
	if f.open != 0 {
		t.Fatalf("%d native objects left open", f.open)
	}
}

// A computer too slow for live transcription says so until it caught up,
// and takes the audio all the while.
func TestTinyASRFallsBehind(t *testing.T) {
	e, f := tinyasrTest(t, "vi")
	f.pushGate = make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	in, out, err := e.Stream(ctx, Options{Lang: "vi"})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan int)
	go func() {
		n := 0
		for range out {
			n++
		}
		results <- n
	}()
	for range 30 {
		select {
		case in <- tone(1, 1000):
		case <-ctx.Done():
			t.Fatal("the audio was held up")
		}
	}
	state := func() EngineState { st, _ := e.EngineStatus(); return st }
	f.pushGate <- struct{}{}
	f.pushGate <- struct{}{}
	if st := state(); st != EngineBehind {
		t.Fatalf("status = %s, want behind", st)
	}
	close(f.pushGate)
	close(in)
	if n := <-results; n != 30 || state() != EngineStreaming {
		t.Fatalf("%d results, status = %s", n, state())
	}
}

func TestTinyASRTranscribeFile(t *testing.T) {
	e, f := tinyasrTest(t, "vi", "en-es-it-pt")
	f.detected = "pt"
	p := filepath.Join(t.TempDir(), "a.wav")
	w, err := audio.NewWriter(p)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(tone(61, 0))
	w.Write(tone(2, 1000))
	w.Close()
	us, err := e.TranscribeFile(context.Background(), p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	last := us[len(us)-1]
	if last.Text != "pt" && !strings.HasSuffix(last.Text, " pt") {
		t.Fatalf("text = %q", last.Text)
	}
	if end := last.End.Sub(time.Time{}); end < 62*time.Second || end > 63*time.Second {
		t.Fatalf("end = %v", end)
	}
	if last.Seq != int64(len(us)) || f.open != 0 {
		t.Fatalf("seq = %d of %d, open = %d", last.Seq, len(us), f.open)
	}
}

func TestTinyASRSentences(t *testing.T) {
	line := func(text string, from, step float64) (ws []tinyasr.Word) {
		for i, w := range strings.Fields(text) {
			at := from + float64(i)*step
			ws = append(ws, tinyasr.Word{Text: w, Start: at, End: at + 0.1})
		}
		return ws
	}
	texts := func(ws []tinyasr.Word) (out []string) {
		for _, s := range tinyasrSentences(ws) {
			out = append(out, s.text)
		}
		return out
	}
	// Short sentences stay together until the line is long enough; a long
	// pause always ends it.
	long := "Today we will review the release plan for the new version."
	got := texts(append(line("Hi. "+long+" Next one.", 0, 0.2), line("After a pause.", 10, 0.2)...))
	if !slices.Equal(got, []string{"Hi. " + long, "Next one.", "After a pause."}) {
		t.Fatalf("lines = %q", got)
	}
	// No spaces where the language has none.
	zh := []tinyasr.Word{{Text: "你"}, {Text: "好", Join: true}, {Text: "。", Join: true}}
	if got := texts(zh); !slices.Equal(got, []string{"你好。"}) {
		t.Fatalf("chinese = %q", got)
	}
	// A sentence that never ends is cut at a comma.
	run := strings.Repeat("word word word word, ", 30)
	for _, s := range texts(line(run, 0, 0.2)) {
		if n := len(s); n > 330 {
			t.Fatalf("line of %d characters", n)
		}
	}
}
