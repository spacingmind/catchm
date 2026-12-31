//go:build tinyasr && cgo

package stt

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spacingmind/catchm/internal/audio"
	"github.com/spacingmind/catchm/internal/tinyasr"
)

// TestTinyASRReal runs the real library and models on recordings. It
// needs CATCHM_TINYASR_TEST: a folder with vi.wav and en.wav (speech in
// that language; vi.txt and en.txt hold a phrase that must be heard).
// Models are downloaded there (75 MB) the first time.
func TestTinyASRReal(t *testing.T) {
	dir := os.Getenv("CATCHM_TINYASR_TEST")
	if dir == "" {
		t.Skip("CATCHM_TINYASR_TEST not set")
	}
	store := tinyasr.NewStore(dir)
	for _, id := range []string{"en-es-it-pt", "vi"} {
		if err := store.Download(context.Background(), id, func(int64, int64) {}); err != nil {
			t.Fatal(err)
		}
	}
	e := NewTinyASREngine(store)
	for _, lang := range []string{"vi", "en"} {
		wav := filepath.Join(dir, lang+".wav")
		phrase, err := os.ReadFile(filepath.Join(dir, lang+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		check := func(how string, texts []string) {
			got := strings.Join(texts, " | ")
			t.Logf("%s %s: %s", lang, how, got)
			if !strings.Contains(strings.ToLower(got), strings.ToLower(strings.TrimSpace(string(phrase)))) {
				t.Errorf("%s %s: %q not heard", lang, how, phrase)
			}
		}
		// The language is given for one and detected for the other.
		us, err := e.TranscribeFile(context.Background(), wav, Options{Lang: lang})
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, u := range us {
			texts = append(texts, u.Text)
		}
		check("file", texts)

		texts = nil
		for _, r := range streamAll(t, e, Options{}, readPCM(t, wav)) {
			texts = append(texts, r.Text)
		}
		check("live", texts)
		if st, msg := e.EngineStatus(); st != EngineStreaming {
			t.Errorf("status = %s %s", st, msg)
		}
	}
}

func readPCM(t *testing.T, wav string) PCM {
	t.Helper()
	r, err := audio.OpenWAV(wav)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out PCM
	buf := make([]float32, 16000)
	for {
		n, err := r.Read(buf)
		for _, v := range buf[:n] {
			s := int16(max(-1, min(1, v)) * 32767)
			out = append(out, byte(s), byte(s>>8))
		}
		if err != nil {
			return out
		}
	}
}
