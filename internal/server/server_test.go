package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spacingmind/catchm/internal/audio"
	"github.com/spacingmind/catchm/internal/capture"
	"github.com/spacingmind/catchm/internal/config"
	"github.com/spacingmind/catchm/internal/meeting"
	"github.com/spacingmind/catchm/internal/stt"
	"github.com/spacingmind/catchm/internal/summarize"
	"github.com/spacingmind/catchm/internal/tools"
	"github.com/spacingmind/catchm/internal/translate"
)

func newTestServer(t *testing.T) (*Server, *meeting.Store) {
	t.Helper()
	store, err := meeting.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(tools.New(store), &config.Config{})
	// Never open real audio devices in tests: CI runners have no sound
	// card, so a real malgo device fails there while passing on a dev
	// box. Tests that need specific source behavior override this.
	s.newSource = func(string) (capture.Source, error) {
		return &countingSource{ch: make(chan stt.PCM, 8)}, nil
	}
	return s, store
}

// fakeEngine stands in for a real STT engine in HTTP-layer tests: no
// network, no audio hardware, one final result per pcm chunk received.
type fakeEngine struct{}

func (fakeEngine) SupportsDiarization() bool { return false }
func (fakeEngine) SupportsTranslation() bool { return false }

func (fakeEngine) Stream(_ context.Context, _ stt.Options) (chan<- stt.PCM, <-chan stt.Result, error) {
	pcmCh := make(chan stt.PCM)
	resultCh := make(chan stt.Result, 1)
	go func() {
		defer close(resultCh)
		for range pcmCh {
			select {
			case resultCh <- stt.Result{Text: "hi from fake engine", Final: true}:
			default:
			}
		}
	}()
	return pcmCh, resultCh, nil
}

func fixtureWAV(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.wav")
	w, err := audio.NewWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, 3200)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// withFakePipeline rigs s to build a fakeEngine and a file-backed capture
// source instead of touching real audio hardware or a real STT service.
func withFakePipeline(t *testing.T, s *Server) {
	t.Helper()
	fixture := fixtureWAV(t)
	s.newEngine = func(string, *config.Config) (stt.StreamEngine, error) { return fakeEngine{}, nil }
	s.newSource = func(string) (capture.Source, error) { return capture.NewFileSource(fixture, 800) }
}

// noopTranslator stands in for a real translate.Translator in HTTP-layer
// tests: no Ollama, no network.
type noopTranslator struct{}

func (noopTranslator) Translate(_ context.Context, text, _ string) (string, error) { return text, nil }

// countingNewTranslator rigs s.newTranslator to build a noopTranslator
// while recording the model it was asked for, so tests can assert whether
// a translator was constructed at all.
func countingNewTranslator(s *Server) *[]string {
	var models []string
	s.newTranslator = func(_ *config.Config, model string) (translate.Translator, error) {
		models = append(models, model)
		return noopTranslator{}, nil
	}
	return &models
}

func do(t *testing.T, s *Server, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.NewDecoder(w.Body).Decode(v); err != nil {
		t.Fatalf("decode response %q: %v", w.Body.String(), err)
	}
}

func TestHealth(t *testing.T) {
	s, _ := newTestServer(t)
	w := do(t, s, "GET", "/healthz", "")
	var v map[string]any
	decode(t, w, &v)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if v["status"] != "ok" {
		t.Fatalf("status field = %v", v["status"])
	}
}

func TestMeetingLifecycleOverHTTP(t *testing.T) {
	s, store := newTestServer(t)

	w := do(t, s, "POST", "/api/meetings", `{"title":"Q3 Roadmap Sync"}`)
	var v map[string]any
	decode(t, w, &v)
	if w.Code != http.StatusOK {
		t.Fatalf("start: status = %d, body = %v", w.Code, v)
	}
	id, _ := v["id"].(string)
	if id == "" {
		t.Fatalf("start: no id in %v", v)
	}

	w = do(t, s, "GET", "/api/meetings", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list: status = %d", w.Code)
	}
	var ms []*meeting.Meeting
	if err := json.Unmarshal(w.Body.Bytes(), &ms); err != nil {
		t.Fatalf("list: decode: %v", err)
	}
	if len(ms) != 1 || ms[0].ID != id {
		t.Fatalf("list = %+v", ms)
	}

	w = do(t, s, "GET", "/api/meetings/"+id, "")
	v = map[string]any{}
	decode(t, w, &v)
	if w.Code != http.StatusOK {
		t.Fatalf("get: status = %d", w.Code)
	}
	if v["title"] != "Q3 Roadmap Sync" {
		t.Fatalf("get: title = %v", v["title"])
	}

	w = do(t, s, "POST", "/api/meetings/"+id+"/end", "")
	if w.Code != http.StatusOK {
		t.Fatalf("end: status = %d", w.Code)
	}
	got, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.EndedAt == nil {
		t.Fatal("end: meeting not ended on disk")
	}
}

func TestTranscriptWithCursor(t *testing.T) {
	s, store := newTestServer(t)
	m, err := store.Start("Standup", time.Now().UTC(), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"first", "second"} {
		if _, err := store.Append(m.ID, meeting.Utterance{Text: text}); err != nil {
			t.Fatal(err)
		}
	}

	w := do(t, s, "GET", "/api/meetings/"+m.ID+"/transcript", "")
	if w.Code != http.StatusOK {
		t.Fatalf("transcript: status = %d", w.Code)
	}
	var tr0 struct {
		Utterances []meeting.Utterance `json:"utterances"`
		Cursor     int64               `json:"cursor"`
	}
	decode(t, w, &tr0)
	if len(tr0.Utterances) != 2 {
		t.Fatalf("transcript: len = %d", len(tr0.Utterances))
	}
	if tr0.Cursor != 2 {
		t.Fatalf("transcript: cursor = %d", tr0.Cursor)
	}

	if _, err := store.Append(m.ID, meeting.Utterance{Text: "third"}); err != nil {
		t.Fatal(err)
	}
	w = do(t, s, "GET", "/api/meetings/"+m.ID+"/transcript?cursor=2", "")
	if w.Code != http.StatusOK {
		t.Fatalf("delta: status = %d", w.Code)
	}
	var tr struct {
		Utterances []meeting.Utterance `json:"utterances"`
		Cursor     int64               `json:"cursor"`
	}
	decode(t, w, &tr)
	if len(tr.Utterances) != 1 || tr.Utterances[0].Text != "third" {
		t.Fatalf("delta = %+v", tr.Utterances)
	}
	if tr.Cursor != 3 {
		t.Fatalf("delta: cursor = %d", tr.Cursor)
	}
}

func TestAddNote(t *testing.T) {
	s, store := newTestServer(t)
	m, err := store.Start("Planning", time.Now().UTC(), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}

	w := do(t, s, "POST", "/api/meetings/"+m.ID+"/notes", `{"note":"check the beta timeline"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("add note: status = %d", w.Code)
	}
	got, err := store.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Notes) != 1 || got.Notes[0] != "check the beta timeline" {
		t.Fatalf("notes = %+v", got.Notes)
	}
}

func TestStartMeetingWithEngineWiresPipeline(t *testing.T) {
	s, store := newTestServer(t)
	withFakePipeline(t, s)

	w := do(t, s, "POST", "/api/meetings", `{"title":"Live Standup","engine":"whisper","lang":"en","translate_to":"vi"}`)
	var v map[string]any
	decode(t, w, &v)
	if w.Code != http.StatusOK {
		t.Fatalf("start: status = %d, body = %v", w.Code, v)
	}
	id, _ := v["id"].(string)
	if id == "" {
		t.Fatalf("start: no id in %v", v)
	}
	if v["engine"] != "whisper" || v["lang"] != "en" || v["translate_to"] != "vi" {
		t.Fatalf("engine/lang/translate_to not recorded: %v", v)
	}

	deadline := time.Now().Add(2 * time.Second)
	var us []meeting.Utterance
	for time.Now().Before(deadline) {
		var err error
		us, _, err = store.ReadSince(id, -1)
		if err != nil {
			t.Fatal(err)
		}
		if len(us) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(us) == 0 {
		t.Fatal("pipeline never appended an utterance")
	}
	if us[0].Text != "hi from fake engine" {
		t.Fatalf("utterance = %+v", us[0])
	}

	// FileSource now paces chunks to real time (see its doc comment), so
	// ending the meeting must wait for the full fixture to actually have
	// been streamed — fakeEngine's buffered, drop-on-full result channel
	// means waiting on utterance count isn't reliable here, but the
	// audio.wav byte count is: it grows exactly once per chunk sent
	// regardless of whether fakeEngine kept up.
	audioPath := filepath.Join(store.Root(), id, "audio.wav")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pcm, err := audio.ReadFile(audioPath); err == nil && len(pcm) >= 3200 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !s.isHeld(id) {
		t.Error("a sync could copy the recording while it's being made")
	}
	w = do(t, s, "POST", "/api/meetings/"+id+"/end", "")
	if w.Code != http.StatusOK {
		t.Fatalf("end: status = %d", w.Code)
	}
	if s.isHeld(id) {
		t.Error("still kept from syncing after the end")
	}
	s.mu.Lock()
	_, stillTracked := s.pipelines[id]
	s.mu.Unlock()
	if stillTracked {
		t.Fatal("pipeline still tracked after end")
	}

	pcm, err := audio.ReadFile(audioPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(pcm) != 3200 {
		t.Fatalf("audio.wav has %d bytes, want 3200", len(pcm))
	}
}

// TestStartMeetingTwoWayRequiresBothLanguages proves POST /api/meetings
// rejects two_way:true unless both lang and translate_to are present —
// the API must not silently accept an incomplete two-way request just
// because the web UI happens to validate this client-side.
func TestStartMeetingTwoWayRequiresBothLanguages(t *testing.T) {
	s, _ := newTestServer(t)

	for _, body := range []string{
		`{"title":"Missing both","two_way":true}`,
		`{"title":"Missing B","two_way":true,"lang":"en"}`,
		`{"title":"Missing A","two_way":true,"translate_to":"vi"}`,
	} {
		w := do(t, s, "POST", "/api/meetings", body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, w.Code)
		}
	}

	w := do(t, s, "POST", "/api/meetings", `{"title":"Complete","two_way":true,"lang":"en","translate_to":"vi"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("complete two_way request: status = %d, body = %s", w.Code, w.Body.String())
	}
}

func TestStartMeetingWithoutEngineHasNoPipeline(t *testing.T) {
	s, _ := newTestServer(t)
	w := do(t, s, "POST", "/api/meetings", `{"title":"Plain"}`)
	var v map[string]any
	decode(t, w, &v)
	if w.Code != http.StatusOK {
		t.Fatalf("start: status = %d, body = %v", w.Code, v)
	}
	if v["engine"] != nil && v["engine"] != "" {
		t.Fatalf("engine should be unset: %v", v["engine"])
	}
	s.mu.Lock()
	n := len(s.pipelines)
	s.mu.Unlock()
	if n != 0 {
		t.Fatalf("expected no pipelines, got %d", n)
	}
}

// TestStartPipelineOnlyConstructsTranslatorWhenRequested proves the live
// translator seam is only invoked when a meeting actually asks for
// translation, so meetings that don't never introduce an Ollama dependency.
func TestStartPipelineOnlyConstructsTranslatorWhenRequested(t *testing.T) {
	s, _ := newTestServer(t)
	withFakePipeline(t, s)
	s.cfg.Translate.LiveModel = "translategemma:4b"
	models := countingNewTranslator(s)

	w := do(t, s, "POST", "/api/meetings", `{"title":"No Translate","engine":"whisper"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("start: status = %d", w.Code)
	}
	if len(*models) != 0 {
		t.Fatalf("translator constructed without translate_to: %v", *models)
	}

	w = do(t, s, "POST", "/api/meetings", `{"title":"With Translate","engine":"whisper","translate_to":"vi"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("start: status = %d", w.Code)
	}
	if len(*models) != 1 || (*models)[0] != "translategemma:4b" {
		t.Fatalf("translator not constructed with translate_to: %v", *models)
	}
}

func TestDevicesEndpoint(t *testing.T) {
	s, _ := newTestServer(t)
	w := do(t, s, "GET", "/api/devices", "")
	if w.Code != http.StatusOK {
		t.Fatalf("devices: status = %d", w.Code)
	}
	// Devices may be nil/empty in a headless test environment; the
	// endpoint must still respond with valid JSON.
	var devices []capture.Device
	decode(t, w, &devices)
}

func fakeWhisperBatchServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"segments": []map[string]any{
				{"start": 0.0, "end": 1.0, "text": "final hello"},
			},
		})
	}))
}

func TestRefineEndpoint(t *testing.T) {
	s, store := newTestServer(t)

	w := do(t, s, "POST", "/api/meetings/nope/refine", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown id: status = %d", w.Code)
	}

	m, err := store.Start("Standup", time.Now().UTC(), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w = do(t, s, "POST", "/api/meetings/"+m.ID+"/refine", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("active meeting: status = %d", w.Code)
	}

	if err := store.End(m.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	// Re-transcribing needs the recording; summarizing alone doesn't
	// (see TestRefineWithoutAudioSummarizesTranscript).
	w = do(t, s, "POST", "/api/meetings/"+m.ID+"/refine", `{"engine":"soniox"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("no audio.wav: status = %d", w.Code)
	}

	audioPath := filepath.Join(store.Root(), m.ID, "audio.wav")
	aw, err := audio.NewWriter(audioPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aw.Write(make([]byte, 1600)); err != nil {
		t.Fatal(err)
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}

	whisper := fakeWhisperBatchServer(t)
	defer whisper.Close()
	s.cfg.WhisperURL = whisper.URL
	stubSummarizer(t, s, &fakeSummarizer{ex: summarize.Analysis{Summary: "fake enrichment"}})

	w = do(t, s, "POST", "/api/meetings/"+m.ID+"/refine", "")
	if w.Code != http.StatusOK {
		t.Fatalf("refine: status = %d, body = %s", w.Code, w.Body.String())
	}
	var v map[string]any
	decode(t, w, &v)
	if v["refined"] != true {
		t.Fatalf("refined not set in response: %v", v)
	}
	if v["summary"] != "fake enrichment" {
		t.Fatalf("summary not set in response: %v", v)
	}

	got, err := store.ReadBatchTranscript(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Text != "final hello" {
		t.Fatalf("batch transcript = %+v", got)
	}
}

// TestHandleRefineOnlyConstructsTranslatorWhenRequested proves the batch
// translator seam is only invoked for meetings that asked for translation.
func TestHandleRefineOnlyConstructsTranslatorWhenRequested(t *testing.T) {
	s, store := newTestServer(t)
	s.cfg.Translate.BatchModel = "translategemma:12b"
	models := countingNewTranslator(s)

	whisper := fakeWhisperBatchServer(t)
	defer whisper.Close()
	s.cfg.WhisperURL = whisper.URL
	stubSummarizer(t, s, &fakeSummarizer{ex: summarize.Analysis{Summary: "ok"}})

	refine := func(translateTo string) {
		m, err := store.Start("Standup", time.Now().UTC(), meeting.StartOptions{TranslateTo: translateTo})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.End(m.ID, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		aw, err := audio.NewWriter(filepath.Join(store.Root(), m.ID, "audio.wav"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := aw.Write(make([]byte, 1600)); err != nil {
			t.Fatal(err)
		}
		if err := aw.Close(); err != nil {
			t.Fatal(err)
		}
		w := do(t, s, "POST", "/api/meetings/"+m.ID+"/refine", "")
		if w.Code != http.StatusOK {
			t.Fatalf("refine: status = %d, body = %s", w.Code, w.Body.String())
		}
	}

	refine("")
	if len(*models) != 0 {
		t.Fatalf("translator constructed without translate_to: %v", *models)
	}

	refine("vi")
	if len(*models) != 1 || (*models)[0] != "translategemma:12b" {
		t.Fatalf("translator not constructed with translate_to: %v", *models)
	}
}

func fakeOllamaTagsServer(t *testing.T, installed ...string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		models := make([]map[string]any, len(installed))
		for i, name := range installed {
			models[i] = map[string]any{"name": name}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"models": models})
	}))
}

func TestTranslateStatusEndpoint(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Translate.LiveModel = "translategemma:4b"
	s.cfg.Translate.BatchModel = "translategemma:12b"

	ollama := fakeOllamaTagsServer(t, "translategemma:4b")
	defer ollama.Close()
	s.cfg.Translate.Host = ollama.URL

	w := do(t, s, "GET", "/api/translate/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var v struct {
		OllamaReachable bool `json:"ollama_reachable"`
		LiveModel       struct {
			Name      string `json:"name"`
			Installed bool   `json:"installed"`
		} `json:"live_model"`
		BatchModel struct {
			Name      string `json:"name"`
			Installed bool   `json:"installed"`
		} `json:"batch_model"`
	}
	decode(t, w, &v)
	if !v.OllamaReachable {
		t.Fatal("ollama_reachable = false, want true")
	}
	if !v.LiveModel.Installed {
		t.Fatal("live_model.installed = false, want true")
	}
	if v.BatchModel.Installed {
		t.Fatal("batch_model.installed = true, want false")
	}

	unreachable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	s.cfg.Translate.Host = unreachable.URL
	unreachable.Close()

	w = do(t, s, "GET", "/api/translate/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("unreachable: status = %d, want 200", w.Code)
	}
	decode(t, w, &v)
	if v.OllamaReachable {
		t.Fatal("ollama_reachable = true, want false")
	}
	if v.LiveModel.Installed || v.BatchModel.Installed {
		t.Fatalf("expected both installed = false when unreachable, got live=%v batch=%v", v.LiveModel.Installed, v.BatchModel.Installed)
	}
}

func TestSttStatusEndpoint(t *testing.T) {
	s, _ := newTestServer(t)
	whisper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound) // any response means reachable
	}))
	s.cfg.Engine = "soniox"
	s.cfg.WhisperURL = whisper.URL
	s.cfg.Soniox.APIKey = "sk-test"

	type engineStatus struct {
		Ready  bool    `json:"ready"`
		Reason *string `json:"reason"`
	}
	var v struct {
		DefaultEngine string       `json:"default_engine"`
		Whisper       engineStatus `json:"whisper"`
		Soniox        engineStatus `json:"soniox"`
	}

	w := do(t, s, "GET", "/api/stt/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	decode(t, w, &v)
	if v.DefaultEngine != "soniox" {
		t.Fatalf("default_engine = %q, want soniox", v.DefaultEngine)
	}
	if !v.Whisper.Ready || v.Whisper.Reason != nil {
		t.Fatalf("whisper = %+v, want ready with no reason", v.Whisper)
	}
	if !v.Soniox.Ready || v.Soniox.Reason != nil {
		t.Fatalf("soniox = %+v, want ready with no reason", v.Soniox)
	}

	whisper.Close()
	s.cfg.Engine = "whisper"
	s.cfg.Soniox.APIKey = ""
	v.Whisper, v.Soniox = engineStatus{}, engineStatus{}

	w = do(t, s, "GET", "/api/stt/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("down: status = %d, want 200", w.Code)
	}
	decode(t, w, &v)
	if v.DefaultEngine != "whisper" {
		t.Fatalf("default_engine = %q, want whisper", v.DefaultEngine)
	}
	if v.Whisper.Ready || v.Whisper.Reason == nil || !strings.Contains(*v.Whisper.Reason, whisper.URL) {
		t.Fatalf("whisper = %+v, want not ready with a reason naming %s", v.Whisper, whisper.URL)
	}
	if v.Soniox.Ready || v.Soniox.Reason == nil || *v.Soniox.Reason == "" {
		t.Fatalf("soniox = %+v, want not ready with a reason", v.Soniox)
	}
}

func TestTranslatePullEndpoint(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Translate.LiveModel = "translategemma:4b"

	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pull" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if req["model"] != "translategemma:4b" {
			t.Fatalf("model = %v", req["model"])
		}
		fmt.Fprintln(w, `{"status":"downloading 50%"}`)
		fmt.Fprintln(w, `{"status":"success"}`)
	}))
	defer ollama.Close()
	s.cfg.Translate.Host = ollama.URL

	w := do(t, s, "POST", "/api/translate/pull", `{"target":"live"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/x-ndjson" {
		t.Fatalf("content-type = %q", ct)
	}
	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("body lines = %v", lines)
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("decode line: %v", err)
	}
	if first["status"] != "downloading 50%" {
		t.Fatalf("first line = %v", first)
	}

	w = do(t, s, "POST", "/api/translate/pull", `{"target":"nonsense"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid target: status = %d, want 400", w.Code)
	}
}

func TestTranslateTestEndpoint(t *testing.T) {
	s, _ := newTestServer(t)
	countingNewTranslator(s)

	w := do(t, s, "POST", "/api/translate/test", `{"text":"hello","target_lang":"vi"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var v map[string]any
	decode(t, w, &v)
	if v["translated"] != "hello" {
		t.Fatalf("translated = %v", v["translated"])
	}

	w = do(t, s, "POST", "/api/translate/test", `{"target_lang":"vi"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing text: status = %d, want 400", w.Code)
	}
	w = do(t, s, "POST", "/api/translate/test", `{"text":"hello"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing target_lang: status = %d, want 400", w.Code)
	}

	s.newTranslator = func(_ *config.Config, _ string) (translate.Translator, error) {
		return failingTranslator{}, nil
	}
	w = do(t, s, "POST", "/api/translate/test", `{"text":"hello","target_lang":"vi"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("translator error: status = %d, want 502", w.Code)
	}
}

type failingTranslator struct{}

func (failingTranslator) Translate(context.Context, string, string) (string, error) {
	return "", errors.New("boom")
}

func TestUnknownMeetingIs404(t *testing.T) {
	s, _ := newTestServer(t)
	for _, tc := range []struct {
		method, target string
	}{
		{"GET", "/api/meetings/nope"},
		{"GET", "/api/meetings/nope/transcript"},
		{"POST", "/api/meetings/nope/notes"},
		{"POST", "/api/meetings/nope/end"},
		{"DELETE", "/api/meetings/nope"},
	} {
		w := do(t, s, tc.method, tc.target, `{"note":"x"}`)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s %s: status = %d, want 404", tc.method, tc.target, w.Code)
		}
		var v struct {
			Code string `json:"code"`
		}
		decode(t, w, &v)
		if v.Code != "meeting_not_found" {
			t.Fatalf("%s %s: code = %q, want meeting_not_found", tc.method, tc.target, v.Code)
		}
	}

	// Plain httpError responses carry no code key.
	w := do(t, s, "POST", "/api/meetings/nope/notes", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty note: status = %d, want 400", w.Code)
	}
	var v map[string]any
	decode(t, w, &v)
	if _, has := v["code"]; has {
		t.Fatalf("plain httpError response has a code key: %v", v)
	}
}

// TestConfigEndpointGetSanitizesKey proves GET /api/config never leaks
// the raw Soniox API key: with a key configured, the response contains
// no trace of it and reports soniox_api_key_set: true instead.
func TestConfigEndpointGetSanitizesKey(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Soniox.APIKey = "sk-top-secret"

	w := do(t, s, "GET", "/api/config", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "sk-top-secret") {
		t.Fatalf("response leaks the api key: %s", w.Body.String())
	}
	var v struct {
		Engine          string `json:"engine"`
		WhisperURL      string `json:"whisper_url"`
		SonioxAPIKeySet bool   `json:"soniox_api_key_set"`
		Soniox          struct {
			URL string `json:"url"`
		} `json:"soniox"`
		Translate struct {
			Host       string `json:"host"`
			LiveModel  string `json:"live_model"`
			BatchModel string `json:"batch_model"`
		} `json:"translate"`
	}
	decode(t, w, &v)
	if !v.SonioxAPIKeySet {
		t.Fatal("soniox_api_key_set = false, want true")
	}
	if v.WhisperURL != s.cfg.WhisperURL || v.Soniox.URL != s.cfg.Soniox.URL {
		t.Fatalf("sanitized fields not mirrored: %+v", v)
	}
}

// TestConfigEndpointPutPreservesKeyWhenOmitted is the milestone's main
// correctness trap: a PUT without soniox_api_key (or with it explicitly
// empty) must not wipe a previously stored key — neither in the live
// config nor in the file the next GET would reload from.
func TestConfigEndpointPutPreservesKeyWhenOmitted(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	s, _ := newTestServer(t)

	w := do(t, s, "PUT", "/api/config", `{"engine":"soniox","soniox_api_key":"sk-keep-me","soniox":{"url":"wss://api.soniox.com/transcribe-websocket"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("first put: status = %d, body = %s", w.Code, w.Body.String())
	}

	for _, body := range []string{
		`{"engine":"whisper","whisper_url":"http://127.0.0.1:8080"}`,
		`{"engine":"whisper","whisper_url":"http://127.0.0.1:8080","soniox_api_key":""}`,
	} {
		w = do(t, s, "PUT", "/api/config", body)
		if w.Code != http.StatusOK {
			t.Fatalf("second put %s: status = %d, body = %s", body, w.Code, w.Body.String())
		}
		w = do(t, s, "GET", "/api/config", "")
		var v struct {
			SonioxAPIKeySet bool `json:"soniox_api_key_set"`
		}
		decode(t, w, &v)
		if !v.SonioxAPIKeySet {
			t.Fatalf("put %s wiped the stored key", body)
		}
	}

	s.mu.Lock()
	key := s.cfg.Soniox.APIKey
	s.mu.Unlock()
	if key != "sk-keep-me" {
		t.Fatalf("stored key = %q, want %q", key, "sk-keep-me")
	}
	onDisk, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.Soniox.APIKey != "sk-keep-me" {
		t.Fatalf("key on disk = %q, want %q", onDisk.Soniox.APIKey, "sk-keep-me")
	}
}

// TestConfigEndpointPutPartialUpdateKeepsOtherFields proves the same
// omit-means-keep rule already covered for soniox_api_key also applies
// to every other field: a PUT carrying only {"engine":"soniox"} must
// not blank out whisper_url/soniox.url/translate.* that were already
// configured.
func TestConfigEndpointPutPartialUpdateKeepsOtherFields(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	s, _ := newTestServer(t)

	w := do(t, s, "PUT", "/api/config", `{
		"engine": "whisper",
		"whisper_url": "http://127.0.0.1:9000",
		"soniox": {"url": "wss://api.soniox.com/transcribe-websocket"},
		"translate": {"host": "http://127.0.0.1:11434", "live_model": "translategemma:4b", "batch_model": "translategemma:12b"}
	}`)
	if w.Code != http.StatusOK {
		t.Fatalf("seed put: status = %d, body = %s", w.Code, w.Body.String())
	}

	w = do(t, s, "PUT", "/api/config", `{"engine":"soniox"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("partial put: status = %d, body = %s", w.Code, w.Body.String())
	}

	var got struct {
		Engine     string `json:"engine"`
		WhisperURL string `json:"whisper_url"`
		Soniox     struct {
			URL string `json:"url"`
		} `json:"soniox"`
		Translate struct {
			Host       string `json:"host"`
			LiveModel  string `json:"live_model"`
			BatchModel string `json:"batch_model"`
		} `json:"translate"`
	}
	w = do(t, s, "GET", "/api/config", "")
	decode(t, w, &got)

	if got.Engine != "soniox" {
		t.Errorf("engine = %q, want soniox (the field the partial put actually changed)", got.Engine)
	}
	if got.WhisperURL != "http://127.0.0.1:9000" {
		t.Errorf("whisper_url = %q, want it preserved from the seed put", got.WhisperURL)
	}
	if got.Soniox.URL != "wss://api.soniox.com/transcribe-websocket" {
		t.Errorf("soniox.url = %q, want it preserved", got.Soniox.URL)
	}
	if got.Translate.Host != "http://127.0.0.1:11434" || got.Translate.LiveModel != "translategemma:4b" || got.Translate.BatchModel != "translategemma:12b" {
		t.Errorf("translate = %+v, want the seeded values preserved", got.Translate)
	}
}

// TestConfigEndpointPutUpdatesFields proves a PUT's non-secret fields
// round-trip through the store into a subsequent GET (and that the saved
// file, not just the in-memory copy, carries them).
func TestConfigEndpointPutUpdatesFields(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	s, _ := newTestServer(t)

	w := do(t, s, "PUT", "/api/config", `{
		"engine": "soniox",
		"whisper_url": "http://localhost:9000",
		"soniox": {"url": "wss://stt.example.com/ws"},
		"translate": {"host": "http://localhost:11434", "live_model": "m-live", "batch_model": "m-batch"}
	}`)
	if w.Code != http.StatusOK {
		t.Fatalf("put: status = %d, body = %s", w.Code, w.Body.String())
	}

	w = do(t, s, "GET", "/api/config", "")
	var v struct {
		Engine     string `json:"engine"`
		WhisperURL string `json:"whisper_url"`
		Soniox     struct {
			URL string `json:"url"`
		} `json:"soniox"`
		Translate struct {
			Host       string `json:"host"`
			LiveModel  string `json:"live_model"`
			BatchModel string `json:"batch_model"`
		} `json:"translate"`
	}
	decode(t, w, &v)
	if v.Engine != "soniox" || v.WhisperURL != "http://localhost:9000" || v.Soniox.URL != "wss://stt.example.com/ws" {
		t.Fatalf("updated fields not reflected: %+v", v)
	}
	if v.Translate.Host != "http://localhost:11434" || v.Translate.LiveModel != "m-live" || v.Translate.BatchModel != "m-batch" {
		t.Fatalf("translate fields not reflected: %+v", v.Translate)
	}
}

// TestConfigEndpointPutRejectsUnknownEngine keeps the cheap validation
// at the boundary: engine must be a known name when non-empty.
func TestConfigEndpointPutRejectsUnknownEngine(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	s, _ := newTestServer(t)
	w := do(t, s, "PUT", "/api/config", `{"engine":"nonsense"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// TestConfigEndpointUILanguage covers ui_language end to end: the
// default ("system"), a valid change, rejection of unknown values, and
// that unrelated PUTs leave it alone.
func TestConfigEndpointUILanguage(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	s, _ := newTestServer(t)
	s.cfg.UILanguage = "system" // test servers start from an empty Config, not defaults

	put := func(body string) *httptest.ResponseRecorder {
		return do(t, s, "PUT", "/api/config", body)
	}
	get := func() string {
		var v struct {
			UILanguage string `json:"ui_language"`
		}
		decode(t, do(t, s, "GET", "/api/config", ""), &v)
		return v.UILanguage
	}

	if w := put(`{"engine":"whisper"}`); w.Code != http.StatusOK {
		t.Fatalf("seed put: status = %d, body = %s", w.Code, w.Body.String())
	}
	if got := get(); got != "system" {
		t.Fatalf("ui_language = %q, want system", got)
	}
	if w := put(`{"ui_language":"vi"}`); w.Code != http.StatusOK {
		t.Fatalf("vi put: status = %d, body = %s", w.Code, w.Body.String())
	}
	if got := get(); got != "vi" {
		t.Fatalf("ui_language = %q, want vi", got)
	}
	onDisk, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.UILanguage != "vi" {
		t.Fatalf("ui_language on disk = %q, want vi", onDisk.UILanguage)
	}
	if w := put(`{"ui_language":"fr"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("fr put: status = %d, want 400", w.Code)
	}
	if got := get(); got != "vi" {
		t.Fatalf("ui_language = %q after rejected put, want vi", got)
	}
	if w := put(`{"engine":"soniox"}`); w.Code != http.StatusOK {
		t.Fatalf("engine put: status = %d, body = %s", w.Code, w.Body.String())
	}
	if got := get(); got != "vi" {
		t.Fatalf("ui_language = %q after engine put, want vi", got)
	}
	if w := put(`{"ui_language":"system"}`); w.Code != http.StatusOK {
		t.Fatalf("system put: status = %d, body = %s", w.Code, w.Body.String())
	}
	if got := get(); got != "system" {
		t.Fatalf("ui_language = %q, want system", got)
	}
}

func TestDeleteEndpoint(t *testing.T) {
	s, store := newTestServer(t)

	w := do(t, s, "DELETE", "/api/meetings/nope", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown id: status = %d, want 404", w.Code)
	}

	m, err := store.Start("Planning", time.Now().UTC(), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w = do(t, s, "DELETE", "/api/meetings/"+m.ID, "")
	if w.Code != http.StatusConflict {
		t.Fatalf("active meeting: status = %d, want 409", w.Code)
	}
	if _, err := store.Get(m.ID); err != nil {
		t.Fatalf("active meeting was deleted: %v", err)
	}

	if err := store.End(m.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	w = do(t, s, "DELETE", "/api/meetings/"+m.ID, "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: status = %d, want 204", w.Code)
	}
	if _, err := store.Get(m.ID); err != meeting.ErrNotFound {
		t.Fatalf("meeting still on disk after delete: %v", err)
	}

	w = do(t, s, "DELETE", "/api/meetings/"+m.ID, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("second delete: status = %d, want 404", w.Code)
	}
}

func TestRenameEndpoint(t *testing.T) {
	s, store := newTestServer(t)
	m, err := store.Start("Planning", time.Now().UTC(), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}

	w := do(t, s, "PATCH", "/api/meetings/"+m.ID, `{"title":"Q3 Roadmap Sync"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("rename: status = %d, body = %s", w.Code, w.Body.String())
	}
	var v map[string]any
	decode(t, w, &v)
	if v["title"] != "Q3 Roadmap Sync" {
		t.Fatalf("title in response = %v", v["title"])
	}
	got, err := store.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Q3 Roadmap Sync" {
		t.Fatalf("rename not persisted: %q", got.Title)
	}

	w = do(t, s, "PATCH", "/api/meetings/"+m.ID, `{"title":""}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty title: status = %d, want 400", w.Code)
	}
	w = do(t, s, "PATCH", "/api/meetings/"+m.ID, `not json`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad json: status = %d, want 400", w.Code)
	}
	w = do(t, s, "PATCH", "/api/meetings/nope", `{"title":"X"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown id: status = %d, want 404", w.Code)
	}
}

// TestTagsRecordedAndReturned proves tags given at start land in the
// frontmatter on disk and round-trip through the POST and GET responses,
// and that PATCH can replace them afterwards.
func TestTagsRecordedAndReturned(t *testing.T) {
	s, store := newTestServer(t)

	w := do(t, s, "POST", "/api/meetings", `{"title":"Design Crit","tags":["acme","q3"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("start: status = %d, body = %s", w.Code, w.Body.String())
	}
	var v struct {
		ID   string   `json:"id"`
		Tags []string `json:"tags"`
	}
	decode(t, w, &v)
	if len(v.Tags) != 2 || v.Tags[0] != "acme" || v.Tags[1] != "q3" {
		t.Fatalf("tags in POST response = %v", v.Tags)
	}

	w = do(t, s, "GET", "/api/meetings/"+v.ID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("get: status = %d", w.Code)
	}
	v = struct {
		ID   string   `json:"id"`
		Tags []string `json:"tags"`
	}{}
	decode(t, w, &v)
	if len(v.Tags) != 2 || v.Tags[0] != "acme" || v.Tags[1] != "q3" {
		t.Fatalf("tags in GET response = %v", v.Tags)
	}

	raw, err := os.ReadFile(filepath.Join(store.Root(), v.ID, "meeting.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "tags:\n    - acme\n    - q3") {
		t.Fatalf("tags missing from frontmatter:\n%s", raw)
	}

	w = do(t, s, "PATCH", "/api/meetings/"+v.ID, `{"tags":["post-mortem"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("patch tags: status = %d, body = %s", w.Code, w.Body.String())
	}
	decode(t, w, &v)
	if len(v.Tags) != 1 || v.Tags[0] != "post-mortem" {
		t.Fatalf("tags after patch = %v", v.Tags)
	}
	got, err := store.Get(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Tags) != 1 || got.Tags[0] != "post-mortem" {
		t.Fatalf("patched tags not persisted: %v", got.Tags)
	}

	w = do(t, s, "PATCH", "/api/meetings/"+v.ID, `{}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty patch: status = %d, want 400", w.Code)
	}
}

func TestActionItemsEndpoint(t *testing.T) {
	s, store := newTestServer(t)
	base := time.Date(2026, 9, 17, 9, 0, 0, 0, time.UTC)

	m1, err := store.Start("Q3 Roadmap Sync", base, meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateDoc(m1.ID, func(m *meeting.Meeting) error {
		m.ActionItems = append(m.ActionItems,
			meeting.ActionItem{Text: "Freeze scope", Owner: "alex"},
			meeting.ActionItem{Text: "Send recap", Status: "done"},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	m2, err := store.Start("Weekly Design Crit", base.Add(time.Hour), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateDoc(m2.ID, func(m *meeting.Meeting) error {
		m.ActionItems = append(m.ActionItems, meeting.ActionItem{Text: "Redraw dashboard"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	w := do(t, s, "GET", "/api/action-items", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var items []tools.ActionItemRef
	decode(t, w, &items)
	if len(items) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(items), items)
	}
	want := []struct {
		meetingID    string
		meetingTitle string
		index        int
		text         string
		status       string
	}{
		{m2.ID, "Weekly Design Crit", 0, "Redraw dashboard", ""},
		{m1.ID, "Q3 Roadmap Sync", 0, "Freeze scope", ""},
		{m1.ID, "Q3 Roadmap Sync", 1, "Send recap", "done"},
	}
	for i, w := range want {
		got := items[i]
		if got.MeetingID != w.meetingID || got.MeetingTitle != w.meetingTitle ||
			got.Index != w.index || got.Text != w.text || got.Status != w.status {
			t.Fatalf("items[%d] = %+v, want %+v", i, got, w)
		}
	}
}

func TestActionItemStatusEndpoint(t *testing.T) {
	s, store := newTestServer(t)
	m, err := store.Start("Planning", time.Now().UTC(), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateDoc(m.ID, func(mm *meeting.Meeting) error {
		mm.ActionItems = append(mm.ActionItems, meeting.ActionItem{Text: "Prepare demo", Owner: "alex"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Successful PATCH is reflected in a subsequent GET.
	w := do(t, s, "PATCH", "/api/meetings/"+m.ID+"/action-items/0", `{"status":"done"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("patch: status = %d, body = %s", w.Code, w.Body.String())
	}
	w = do(t, s, "GET", "/api/action-items", "")
	if w.Code != http.StatusOK {
		t.Fatalf("get: status = %d", w.Code)
	}
	var items []tools.ActionItemRef
	decode(t, w, &items)
	if len(items) != 1 || items[0].Status != "done" || items[0].Index != 0 || items[0].MeetingID != m.ID {
		t.Fatalf("items = %+v", items)
	}

	// Non-numeric index is 400.
	w = do(t, s, "PATCH", "/api/meetings/"+m.ID+"/action-items/zero", `{"status":"done"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad index: status = %d, want 400", w.Code)
	}

	// Out-of-range index is 404, not 500, and says which of the two
	// 404 causes it is.
	w = do(t, s, "PATCH", "/api/meetings/"+m.ID+"/action-items/5", `{"status":"done"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("out-of-range index: status = %d, want 404", w.Code)
	}
	var v map[string]any
	decode(t, w, &v)
	msg, _ := v["error"].(string)
	if !strings.Contains(msg, "out of range") {
		t.Fatalf("out-of-range error message = %q", msg)
	}

	// Unknown meeting is 404 with a distinct message.
	w = do(t, s, "PATCH", "/api/meetings/nope/action-items/0", `{"status":"done"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown meeting: status = %d, want 404", w.Code)
	}
	v = map[string]any{}
	decode(t, w, &v)
	msg, _ = v["error"].(string)
	if !strings.Contains(msg, "meeting not found") {
		t.Fatalf("unknown-meeting error message = %q", msg)
	}

	// Bad body / missing status are 400s.
	w = do(t, s, "PATCH", "/api/meetings/"+m.ID+"/action-items/0", `not json`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad json: status = %d, want 400", w.Code)
	}
	w = do(t, s, "PATCH", "/api/meetings/"+m.ID+"/action-items/0", `{"status":""}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing status: status = %d, want 400", w.Code)
	}
}

// Cloud-mode setup (docs/plans/completed/cloud-mode.md): setup and
// translate.provider round-trip, bad values are rejected, and "none"
// means no text translator is built.
func TestConfigEndpointSetupAndTranslateProvider(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	s, _ := newTestServer(t)

	var got struct {
		Setup     string `json:"setup"`
		Translate struct {
			Provider string `json:"provider"`
		} `json:"translate"`
	}
	decode(t, do(t, s, "GET", "/api/config", ""), &got)
	if got.Setup != "" {
		t.Fatalf("fresh setup = %q, want empty (chooser pending)", got.Setup)
	}

	w := do(t, s, "PUT", "/api/config", `{"setup":"cloud","engine":"soniox","translate":{"provider":"none"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body.String())
	}
	decode(t, do(t, s, "GET", "/api/config", ""), &got)
	if got.Setup != "cloud" || got.Translate.Provider != "none" {
		t.Fatalf("after put: setup=%q provider=%q", got.Setup, got.Translate.Provider)
	}
	if tr, err := s.newTranslator(s.cfg, "x"); err == nil || tr != nil {
		t.Fatalf("provider none built a translator (%v, %v)", tr, err)
	}

	for _, body := range []string{`{"setup":"hosted"}`, `{"translate":{"provider":"bing"}}`} {
		if w := do(t, s, "PUT", "/api/config", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, w.Code)
		}
	}
}

// The user's name (the microphone's speaker) is set, trimmed, kept by
// other updates, and can be cleared.
func TestConfigProfileName(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	s, _ := newTestServer(t)
	var got struct {
		Profile struct {
			Name string `json:"name"`
		} `json:"profile"`
	}
	if w := do(t, s, "PUT", "/api/config", `{"profile":{"name":"  An   Nguyen "}}`); w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body.String())
	}
	do(t, s, "PUT", "/api/config", `{"engine":"soniox"}`)
	decode(t, do(t, s, "GET", "/api/config", ""), &got)
	if got.Profile.Name != "An Nguyen" {
		t.Errorf("name = %q", got.Profile.Name)
	}
	if w := do(t, s, "PUT", "/api/config", `{"profile":{"name":"`+strings.Repeat("a", 81)+`"}}`); w.Code != http.StatusBadRequest {
		t.Errorf("long name: %d", w.Code)
	}
	do(t, s, "PUT", "/api/config", `{"profile":{"name":""}}`)
	decode(t, do(t, s, "GET", "/api/config", ""), &got)
	if got.Profile.Name != "" {
		t.Errorf("cleared name = %q", got.Profile.Name)
	}
}

// TestMeetingHasAudio verifies that single-meeting responses compute
// has_audio from the store (true when audio.* exists, false when absent),
// preserve it across PATCH updates, omit it from the list endpoint, and
// never persist it to meeting.md.
func TestMeetingHasAudio(t *testing.T) {
	s, store := newTestServer(t)
	m, err := store.Start("Synced meeting", time.Now().UTC(), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}

	assertHasAudio := func(method, path, body string, want bool) {
		t.Helper()
		w := do(t, s, method, path, body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: status = %d body = %s", method, path, w.Code, w.Body.String())
		}
		var v map[string]any
		decode(t, w, &v)
		got, ok := v["has_audio"].(bool)
		if !ok || got != want {
			t.Fatalf("%s %s: has_audio = %#v (present=%v), want %v", method, path, v["has_audio"], ok, want)
		}
	}

	// Without any audio file on disk.
	assertHasAudio("GET", "/api/meetings/"+m.ID, "", false)
	assertHasAudio("PATCH", "/api/meetings/"+m.ID, `{"title":"Renamed"}`, false)

	// List endpoint stays cheap and does not attach has_audio.
	lw := do(t, s, "GET", "/api/meetings", "")
	if lw.Code != http.StatusOK {
		t.Fatalf("list: status = %d", lw.Code)
	}
	var list []map[string]any
	decode(t, lw, &list)
	if len(list) != 1 {
		t.Fatalf("list len = %d, want 1", len(list))
	}
	if _, exists := list[0]["has_audio"]; exists {
		t.Fatalf("list unexpectedly included has_audio: %v", list[0]["has_audio"])
	}

	// Once an audio file is present, has_audio becomes true.
	audioFile := filepath.Join(store.Root(), m.ID, "audio.wav")
	if err := os.WriteFile(audioFile, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertHasAudio("GET", "/api/meetings/"+m.ID, "", true)
	assertHasAudio("PATCH", "/api/meetings/"+m.ID, `{"title":"Renamed again"}`, true)

	// Never written to meeting.md frontmatter.
	doc, err := os.ReadFile(filepath.Join(store.Root(), m.ID, "meeting.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(doc), "has_audio") {
		t.Fatalf("meeting.md must not persist has_audio:\n%s", doc)
	}
}
