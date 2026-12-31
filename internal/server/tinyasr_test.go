package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/spacingmind/catchm/internal/meeting"
	"github.com/spacingmind/catchm/internal/tinyasr"
)

// withTinyASR gives the test its own data folder and pretends the native
// library is there, with these models downloaded.
func withTinyASR(t *testing.T, packs ...string) {
	t.Helper()
	t.Setenv("CATCHM_HOME", t.TempDir())
	oldSupported, oldDownload := tinyasrSupported, tinyasrDownload
	t.Cleanup(func() { tinyasrSupported, tinyasrDownload = oldSupported, oldDownload })
	tinyasrSupported = func() bool { return true }
	for _, id := range packs {
		installTinyASR(t, id)
	}
}

func installTinyASR(t *testing.T, id string) {
	t.Helper()
	store, err := tinyasrStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range tinyasr.Packs() {
		if p.ID != id {
			continue
		}
		for _, f := range []string{store.VADPath(), store.LIDPath(), store.Path(p)} {
			if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func getTinyASRStatus(t *testing.T, s *Server) (st tinyasrStatus) {
	t.Helper()
	var body struct {
		TinyASR *tinyasrStatus `json:"tinyasr"`
	}
	body.TinyASR = &st
	decode(t, do(t, s, "GET", "/api/stt/status", ""), &body)
	return st
}

func TestTinyASRStatus(t *testing.T) {
	withTinyASR(t)
	s, _ := newTestServer(t)
	unreachableWhisper(s)
	if w := do(t, s, "PUT", "/api/config", `{"engine":"tinyasr"}`); w.Code != http.StatusOK {
		t.Fatalf("put engine: %d %s", w.Code, w.Body.String())
	}
	if st := getTinyASRStatus(t, s); st.Ready || !st.Supported || !strings.Contains(st.Reason, "Download one") {
		t.Fatalf("without models = %+v", st)
	}
	installTinyASR(t, "vi")
	if st := getTinyASRStatus(t, s); !st.Ready || !slices.Equal(st.Languages, []string{"vi"}) {
		t.Fatalf("with vi = %+v", st)
	}
	tinyasrSupported = func() bool { return false }
	if st := getTinyASRStatus(t, s); st.Ready || st.Supported || st.Languages == nil {
		t.Fatalf("unsupported = %+v", st)
	}
	if _, err := newEngine("tinyasr", s.cfg); !errors.Is(err, errTinyASRUnsupported) {
		t.Fatalf("engine on an unsupported build: %v", err)
	}
}

func TestTinyASRModelsAPI(t *testing.T) {
	withTinyASR(t)
	s, _ := newTestServer(t)
	model := func(id string) (m tinyasrModel) {
		var body struct {
			Supported bool           `json:"supported"`
			Models    []tinyasrModel `json:"models"`
		}
		decode(t, do(t, s, "GET", "/api/tinyasr/models", ""), &body)
		for _, x := range body.Models {
			if x.ID == id {
				m = x
			}
		}
		if !body.Supported || m.ID == "" {
			t.Fatalf("models = %+v", body)
		}
		return m
	}
	if m := model("vi"); m.Installed || m.Size < 40_000_000 {
		t.Fatalf("vi = %+v", m)
	}

	tinyasrDownload = func(_ *tinyasr.Store, _ context.Context, id string, progress func(done, total int64)) error {
		progress(5, 10)
		// A second request for the same model meanwhile.
		if w := do(t, s, "POST", "/api/tinyasr/models/vi/download", ""); w.Code != http.StatusConflict {
			t.Errorf("concurrent download: %d", w.Code)
		}
		installTinyASR(t, id)
		progress(10, 10)
		return nil
	}
	w := do(t, s, "POST", "/api/tinyasr/models/vi/download", "")
	if got, want := w.Body.String(), "{\"done\":5,\"total\":10}\n{\"done\":10,\"total\":10}\n{\"installed\":true}\n"; got != want {
		t.Fatalf("progress = %q", got)
	}
	if m := model("vi"); !m.Installed || m.Size > 40_000_000 {
		t.Fatalf("vi after download = %+v", m)
	}

	tinyasrDownload = func(*tinyasr.Store, context.Context, string, func(int64, int64)) error {
		return errors.New("no network")
	}
	if w := do(t, s, "POST", "/api/tinyasr/models/ja/download", ""); !strings.Contains(w.Body.String(), `{"error":"no network"}`) {
		t.Fatalf("failed download = %s", w.Body.String())
	}
	if w := do(t, s, "POST", "/api/tinyasr/models/xx/download", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown model: %d", w.Code)
	}
	if w := do(t, s, "DELETE", "/api/tinyasr/models/vi", ""); w.Code != http.StatusNoContent {
		t.Fatalf("remove: %d", w.Code)
	}
	if m := model("vi"); m.Installed {
		t.Fatal("still installed")
	}
	if w := do(t, s, "DELETE", "/api/tinyasr/models/xx", ""); w.Code != http.StatusNotFound {
		t.Fatalf("remove unknown: %d", w.Code)
	}
}

// Which engine "auto" picks once TinyASR has a Vietnamese model.
func TestTinyASRSelectRefineEngine(t *testing.T) {
	withTinyASR(t, "vi")
	s, _ := newTestServer(t)
	unreachableWhisper(s)
	s.cfg.Deepgram.APIKey = "dg"
	cases := []struct {
		name        string
		m           meeting.Meeting
		ext, engine string
		want        string // "" for not usable
	}{
		{"its own meeting", meeting.Meeting{Engine: "tinyasr", Lang: "vi"}, "wav", "auto", "tinyasr"},
		{"before other cloud keys", meeting.Meeting{Lang: "vi"}, "wav", "", "tinyasr"},
		{"the meeting's cloud engine first", meeting.Meeting{Engine: "deepgram", Lang: "vi"}, "wav", "auto", "deepgram"},
		{"no model for the language", meeting.Meeting{Engine: "tinyasr", Lang: "ja"}, "wav", "auto", "deepgram"},
		{"two-way", meeting.Meeting{Lang: "vi", TwoWay: true}, "wav", "auto", "deepgram"},
		{"not a WAV", meeting.Meeting{Lang: "vi"}, "mp3", "auto", "deepgram"},
		{"explicit", meeting.Meeting{Lang: "vi"}, "wav", "tinyasr", "tinyasr"},
		{"explicit, other language", meeting.Meeting{Lang: "ja"}, "wav", "tinyasr", ""},
		{"explicit, not a WAV", meeting.Meeting{Lang: "vi"}, "mp3", "tinyasr", ""},
	}
	for _, c := range cases {
		got, err := selectRefineEngine(context.Background(), s.cfg, &c.m, c.ext, c.engine)
		var unusable errEngineNotUsable
		if got != c.want || (c.want == "") != errors.As(err, &unusable) {
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}

func TestTinyASRImportIsWAVOnly(t *testing.T) {
	withTinyASR(t, "vi")
	s, _ := newTestServer(t)
	body, ct := importRequest(t, "call.mp3", map[string]string{"engine": "tinyasr"})
	w := doImport(t, s, body, ct)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "whisper_wav_only") || !strings.Contains(w.Body.String(), "TinyASR") {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
}
