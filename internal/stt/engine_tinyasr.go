package stt

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/spacingmind/catchm/internal/audio"
	"github.com/spacingmind/catchm/internal/meeting"
	"github.com/spacingmind/catchm/internal/tinyasr"
)

const (
	// tinyasrStep is the least audio worth handing to the recognizer at
	// once (it works in 320 ms chunks); tinyasrMaxStep the most, so a
	// stop is noticed quickly while catching up.
	tinyasrStep    = audio.SampleRate / 5
	tinyasrMaxStep = audio.SampleRate

	// Automatic language detection waits for this much speech...
	tinyasrDetectSpeech = 3 * audio.SampleRate
	// ...but decides on what there is after this much audio.
	tinyasrDetectMax = 60 * audio.SampleRate
	// Silence kept when a longer one is dropped while waiting.
	tinyasrDetectKeep = 5 * audio.SampleRate

	// Unprocessed audio that counts as falling behind, and as caught up.
	tinyasrBehind   = 20 * audio.SampleRate
	tinyasrCaughtUp = 5 * audio.SampleRate
)

// ErrTinyASRTwoWay: a session recognizes exactly one language.
var ErrTinyASRTwoWay = errors.New("TinyASR listens for one language at a time, so it can't do two-way meetings. Turn off two-way, or use another engine.")

// ErrTinyASRNoModel: nothing has been downloaded yet.
var ErrTinyASRNoModel = errors.New("TinyASR needs a language model. Download one in Settings → Transcription.")

var errTinyASRNoSpeech = errors.New("no speech was found in this recording")

// TinyASREngine transcribes on this computer, inside the app: free,
// private, no server. It has no speaker labels and no translation. The
// language is the meeting's, or detected once among the downloaded ones.
type TinyASREngine struct {
	store        *tinyasr.Store
	open         func(modelPath, vadPath string) (tinyasr.Recognizer, error)
	openDetector func(lidPath, vadPath string) (tinyasr.Detector, error)
	failure      atomic.Pointer[string] // nil: no failure
	behind       atomic.Bool
}

// NewTinyASREngine returns an engine using the packs in store.
func NewTinyASREngine(store *tinyasr.Store) *TinyASREngine {
	return &TinyASREngine{store: store, open: tinyasr.Open, openDetector: tinyasr.OpenDetector}
}

func (e *TinyASREngine) SupportsDiarization() bool { return false }
func (e *TinyASREngine) SupportsTranslation() bool { return false }

// EngineStatus implements EngineStatusReporter.
func (e *TinyASREngine) EngineStatus() (EngineState, string) {
	if p := e.failure.Load(); p != nil {
		return EngineError, *p
	}
	if e.behind.Load() {
		return EngineBehind, ""
	}
	return EngineStreaming, ""
}

// TinyASRLang maps a meeting language to the codes packs use: the plain
// lower-case language, "" for automatic.
func TinyASRLang(lang string) string {
	l, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(lang)), "-")
	if l == "auto" {
		return ""
	}
	return l
}

// language settles what to recognize: one language, or (when the meeting
// doesn't say and several are downloaded) the candidates to detect among.
func (e *TinyASREngine) language(opts Options) (lang string, candidates []string, err error) {
	if opts.TwoWay {
		return "", nil, ErrTinyASRTwoWay
	}
	have := e.store.Languages()
	if len(have) == 0 {
		return "", nil, ErrTinyASRNoModel
	}
	lang = TinyASRLang(opts.Lang)
	switch {
	case lang == "" && len(have) == 1:
		return have[0], nil, nil
	case lang == "":
		return "", have, nil
	case !slices.Contains(have, lang):
		return "", nil, fmt.Errorf("TinyASR has no model for this meeting's language (%s) yet. Download it in Settings → Transcription.", lang)
	}
	return lang, nil, nil
}

// Usable says why the engine can't transcribe with opts (two-way, or no
// model for the language), or nil when it can.
func (e *TinyASREngine) Usable(opts Options) error {
	_, _, err := e.language(opts)
	return err
}

func (e *TinyASREngine) openFor(lang string) (tinyasr.Recognizer, error) {
	p, ok := e.store.PackFor(lang)
	if !ok {
		return nil, ErrTinyASRNoModel
	}
	return e.open(e.store.Path(p), e.store.VADPath())
}

// Stream recognizes on its own goroutine: audio is queued as it arrives,
// so a slow moment never holds up the recording.
func (e *TinyASREngine) Stream(ctx context.Context, opts Options) (chan<- PCM, <-chan Result, error) {
	lang, candidates, err := e.language(opts)
	if err != nil {
		return nil, nil, err
	}
	// Load now, so a damaged model fails the start instead of the meeting.
	live := &tinyasrLive{engine: e, candidates: candidates, nextCheck: tinyasrDetectSpeech}
	if lang != "" {
		err = live.start(lang)
	} else {
		live.detector, err = e.openDetector(e.store.LIDPath(), e.store.VADPath())
	}
	if err != nil {
		live.close()
		return nil, nil, err
	}
	e.failure.Store(nil)
	e.behind.Store(false)

	pcmCh := make(chan PCM)
	resultCh := make(chan Result)
	q := &pcmQueue{wake: make(chan struct{}, 1)}
	go func() {
		defer q.close()
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-pcmCh:
				if !ok {
					return
				}
				q.put(chunk)
			}
		}
	}()
	go func() {
		defer close(resultCh)
		defer live.close()
		if err := live.run(ctx, q, resultCh); err != nil {
			msg := err.Error()
			e.failure.Store(&msg)
			// Keep taking audio, so the recording goes on.
			for !q.drop() {
				select {
				case <-q.wake:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return pcmCh, resultCh, nil
}

// pcmQueue is the audio waiting for the recognizer.
type pcmQueue struct {
	mu     sync.Mutex
	buf    []float32
	closed bool
	wake   chan struct{}
}

func (q *pcmQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *pcmQueue) put(chunk PCM) {
	q.mu.Lock()
	for i := 0; i+1 < len(chunk); i += 2 {
		q.buf = append(q.buf, float32(int16(binary.LittleEndian.Uint16(chunk[i:])))/(1<<15))
	}
	ready := len(q.buf) >= tinyasrStep
	q.mu.Unlock()
	if ready {
		q.signal()
	}
}

func (q *pcmQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

// take returns the next piece to recognize (nil: not enough yet), how
// much is left after it, and whether the audio has ended.
func (q *pcmQueue) take() (pcm []float32, left int, ended bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.buf) == 0 || (len(q.buf) < tinyasrStep && !q.closed) {
		return nil, len(q.buf), q.closed
	}
	n := min(len(q.buf), tinyasrMaxStep)
	pcm = slices.Clone(q.buf[:n])
	q.buf = q.buf[:copy(q.buf, q.buf[n:])]
	return pcm, len(q.buf), false
}

// drop empties the queue; true once the audio has ended.
func (q *pcmQueue) drop() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.buf = nil
	return q.closed
}

// tinyasrLive is one live meeting: first (when the language isn't known)
// holding audio until it can be detected, then recognizing.
type tinyasrLive struct {
	engine     *TinyASREngine
	recognizer tinyasr.Recognizer
	session    tinyasr.Session

	detector   tinyasr.Detector
	candidates []string
	held       []float32
	nextCheck  int // len(held) to look for speech at
	skipped    int // samples of silence dropped before held
}

func (l *tinyasrLive) start(lang string) (err error) {
	if l.recognizer, err = l.engine.openFor(lang); err != nil {
		return err
	}
	l.session, err = l.recognizer.Session(lang)
	return err
}

func (l *tinyasrLive) close() {
	if l.session != nil {
		l.session.Close()
	}
	if l.recognizer != nil {
		l.recognizer.Close()
	}
	if l.detector != nil {
		l.detector.Close()
	}
}

func (l *tinyasrLive) run(ctx context.Context, q *pcmQueue, out chan<- Result) error {
	emit := func(words []tinyasr.Word) {
		offset := time.Duration(l.skipped) * time.Second / audio.SampleRate
		for _, s := range tinyasrSentences(words) {
			select {
			case out <- Result{Text: s.text, Final: true, Start: offset + s.start, End: offset + s.end}:
			case <-ctx.Done():
			}
		}
	}
	for {
		pcm, left, ended := q.take()
		if pcm == nil && !ended {
			select {
			case <-q.wake:
				continue
			case <-ctx.Done():
				return nil
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if pcm == nil {
			break
		}
		if left > tinyasrBehind {
			l.engine.behind.Store(true)
		} else if left < tinyasrCaughtUp {
			l.engine.behind.Store(false)
		}
		words, err := l.push(pcm)
		if err != nil {
			return err
		}
		emit(words)
	}
	words, err := l.finish()
	if err != nil {
		return err
	}
	emit(words)
	return nil
}

func (l *tinyasrLive) push(pcm []float32) ([]tinyasr.Word, error) {
	if l.session != nil {
		return l.session.Push(pcm)
	}
	l.held = append(l.held, pcm...)
	if len(l.held) < l.nextCheck {
		return nil, nil
	}
	speech := l.detector.Speech(l.held)
	if speech >= tinyasrDetectSpeech || (speech > 0 && len(l.held) >= tinyasrDetectMax) {
		return l.detected()
	}
	if speech == 0 && len(l.held) >= tinyasrDetectMax {
		// A long wait for people to join: don't hold all of it.
		drop := len(l.held) - tinyasrDetectKeep
		l.skipped += drop
		l.held = l.held[:copy(l.held, l.held[drop:])]
	}
	l.nextCheck = len(l.held) + audio.SampleRate
	return nil, nil
}

// detected picks the language of the held audio and recognizes it.
func (l *tinyasrLive) detected() ([]tinyasr.Word, error) {
	lang, ok := l.detector.Detect(l.held, l.candidates)
	if !ok {
		l.nextCheck = len(l.held) + audio.SampleRate
		return nil, nil
	}
	if err := l.start(lang); err != nil {
		return nil, err
	}
	held := l.held
	l.held = nil
	return l.session.Push(held)
}

func (l *tinyasrLive) finish() ([]tinyasr.Word, error) {
	var words []tinyasr.Word
	if l.session == nil {
		var err error
		if words, err = l.detected(); err != nil || l.session == nil {
			return nil, err // a meeting without speech
		}
	}
	last, err := l.session.Finish()
	return append(words, last...), err
}

// TranscribeFile implements BatchEngine with the recognizer's
// full-context pass. It reads WAV files of any rate.
func (e *TinyASREngine) TranscribeFile(ctx context.Context, audioPath string, opts Options) ([]meeting.Utterance, error) {
	lang, candidates, err := e.language(opts)
	if err != nil {
		return nil, err
	}
	if lang == "" {
		if lang, err = e.detectFile(ctx, audioPath, candidates); err != nil {
			return nil, err
		}
	}
	rec, err := e.openFor(lang)
	if err != nil {
		return nil, err
	}
	defer rec.Close()
	f, err := rec.File(lang)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var words []tinyasr.Word
	drain := func() error {
		for ctx.Err() == nil {
			ws, err := f.Next()
			if err != nil || ws == nil {
				return err
			}
			words = append(words, ws...)
		}
		return ctx.Err()
	}
	if err := readWAV(ctx, audioPath, 10*audio.SampleRate, func(pcm []float32) (bool, error) {
		f.Push(pcm)
		return true, drain()
	}); err != nil {
		return nil, err
	}
	f.Finish()
	if err := drain(); err != nil {
		return nil, err
	}
	if len(words) == 0 {
		return nil, errTinyASRNoSpeech
	}

	sentences := tinyasrSentences(words)
	us := make([]meeting.Utterance, len(sentences))
	for i, s := range sentences {
		end := time.Time{}.Add(s.end)
		us[i] = meeting.Utterance{Seq: int64(i + 1), At: time.Time{}.Add(s.start), End: &end, Text: s.text}
	}
	return us, nil
}

// detectFile finds the language of the first minute with speech.
func (e *TinyASREngine) detectFile(ctx context.Context, path string, candidates []string) (string, error) {
	d, err := e.openDetector(e.store.LIDPath(), e.store.VADPath())
	if err != nil {
		return "", err
	}
	defer d.Close()
	var lang string
	err = readWAV(ctx, path, tinyasrDetectMax, func(pcm []float32) (bool, error) {
		l, ok := d.Detect(pcm, candidates)
		lang = l
		return !ok, nil
	})
	if err == nil && lang == "" {
		err = errTinyASRNoSpeech
	}
	return lang, err
}

// readWAV feeds a file to fn in pieces of size samples until fn returns
// false or an error, or the file ends.
func readWAV(ctx context.Context, path string, size int, fn func([]float32) (more bool, err error)) error {
	r, err := audio.OpenWAV(path)
	if err != nil {
		return err
	}
	defer r.Close()
	buf := make([]float32, size)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := r.Read(buf)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if more, err := fn(buf[:n]); err != nil || !more {
			return err
		}
	}
}

type tinyasrSentence struct {
	text       string
	start, end time.Duration
}

// tinyasrSentences groups words into transcript lines: a line ends at a
// long pause, at the end of a sentence once it's long enough to stand on
// its own, and anywhere sensible when it runs on.
func tinyasrSentences(words []tinyasr.Word) []tinyasrSentence {
	const (
		longPause   = 1.0 // seconds
		shortPause  = 0.3
		enough      = 60 // characters
		tooLong     = 300
		sentenceEnd = ".?!…。？！"
		clauseEnd   = ",;:，、；："
	)
	var out []tinyasrSentence
	var b strings.Builder
	first := 0
	flush := func(last int) {
		if text := strings.TrimSpace(b.String()); text != "" {
			out = append(out, tinyasrSentence{text, secondsDuration(words[first].Start), secondsDuration(words[last].End)})
		}
		b.Reset()
		first = last + 1
	}
	for i, w := range words {
		if b.Len() > 0 && !w.Join {
			b.WriteByte(' ')
		}
		b.WriteString(w.Text)
		if i == len(words)-1 {
			flush(i)
			break
		}
		gap := words[i+1].Start - w.End
		n := utf8.RuneCountInString(b.String())
		tail, _ := utf8.DecodeLastRuneInString(w.Text)
		switch {
		case gap >= longPause,
			n >= enough && strings.ContainsRune(sentenceEnd, tail),
			n >= tooLong && (gap >= shortPause || strings.ContainsRune(clauseEnd, tail)):
			flush(i)
		}
	}
	return out
}
