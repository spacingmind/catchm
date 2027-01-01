package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spacingmind/catchm/internal/audio"
	"github.com/spacingmind/catchm/internal/config"
	"github.com/spacingmind/catchm/internal/meeting"
	"github.com/spacingmind/catchm/internal/stt"
	"github.com/spacingmind/catchm/internal/summarize"
)

// fakeSummarizer stands in for a real provider in HTTP-layer tests.
type fakeSummarizer struct {
	ex  summarize.Analysis
	err error
}

func (f *fakeSummarizer) Summarize(context.Context, summarize.Input) (summarize.Analysis, error) {
	return f.ex, f.err
}

// stubSummarizer rigs s.newSummarizer to always hand back sum, and
// points the (default Ollama) provider at a fake Ollama that has the
// model, so refine's readiness check passes.
func stubSummarizer(t *testing.T, s *Server, sum summarize.Summarizer) {
	t.Helper()
	s.newSummarizer = func(*config.Config) (summarize.Summarizer, error) { return sum, nil }
	ollama := fakeOllamaTagsServer(t, "stub-model")
	t.Cleanup(ollama.Close)
	s.cfg.Translate.Host = ollama.URL
	s.cfg.Summary.OllamaModel = "stub-model"
}

// countBatchEngine wraps s.newBatchEngine to count how often refine
// builds a batch engine, i.e. reaches the batch pass.
func countBatchEngine(s *Server) *atomic.Int32 {
	var n atomic.Int32
	next := s.newBatchEngine
	s.newBatchEngine = func(cfg *config.Config, engine string) (stt.BatchEngine, error) {
		n.Add(1)
		return next(cfg, engine)
	}
	return &n
}

// refinableMeeting creates an ended meeting with an audio.wav and a live
// transcript line, and points s at a fake Whisper batch server.
func refinableMeeting(t *testing.T, s *Server, store *meeting.Store) *meeting.Meeting {
	t.Helper()
	m, err := store.Start("Standup", time.Now().UTC(), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(m.ID, meeting.Utterance{Text: "live hello"}); err != nil {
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
	whisper := fakeWhisperBatchServer(t)
	t.Cleanup(whisper.Close)
	s.cfg.WhisperURL = whisper.URL
	return m
}

type refineErrBody struct {
	Error string `json:"error"`
	Kind  string `json:"kind"`
}

func TestRefineSummaryErrorKinds(t *testing.T) {
	for _, tc := range []struct {
		err    *summarize.Error
		status int
	}{
		{&summarize.Error{Kind: summarize.KindNotReady, Message: "Ollama isn't running."}, http.StatusServiceUnavailable},
		{&summarize.Error{Kind: summarize.KindFailed, Message: "bad JSON", Err: fmt.Errorf("internal detail")}, http.StatusBadGateway},
	} {
		t.Run(string(tc.err.Kind), func(t *testing.T) {
			s, store := newTestServer(t)
			m := refinableMeeting(t, s, store)
			stubSummarizer(t, s, &fakeSummarizer{err: tc.err})

			w := do(t, s, "POST", "/api/meetings/"+m.ID+"/refine", "")
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d; body = %s", w.Code, tc.status, w.Body.String())
			}
			var v refineErrBody
			decode(t, w, &v)
			if v.Kind != string(tc.err.Kind) || v.Error != tc.err.Message {
				t.Fatalf("body = %+v", v)
			}
			if got, _ := store.Get(m.ID); got.Refined {
				t.Fatal("refined set despite a failed summary")
			}
		})
	}
}

func TestRefineConstructionErrorSkipsBatchPass(t *testing.T) {
	s, store := newTestServer(t)
	m := refinableMeeting(t, s, store)
	var batchHits atomic.Int32
	whisper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { batchHits.Add(1) }))
	defer whisper.Close()
	s.cfg.WhisperURL = whisper.URL
	s.cfg.Summary.Provider = summarize.ProviderOpenAI // no base URL: not ready

	w := do(t, s, "POST", "/api/meetings/"+m.ID+"/refine", "")
	var v refineErrBody
	decode(t, w, &v)
	if w.Code != http.StatusServiceUnavailable || v.Kind != "summary_not_ready" {
		t.Fatalf("status = %d, body = %+v", w.Code, v)
	}
	if batchHits.Load() != 0 {
		t.Fatal("batch transcription ran although the summary could never succeed")
	}
}

func TestRefineWithOllamaProvider(t *testing.T) {
	s, store := newTestServer(t)
	m := refinableMeeting(t, s, store)
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			fmt.Fprint(w, `{"models":[{"name":"qwen3.5:9b"}]}`)
			return
		}
		if r.URL.Path != "/api/chat" {
			t.Errorf("path = %s", r.URL.Path)
		}
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if req["model"] != "qwen3.5:9b" || req["format"] == nil {
			t.Errorf("request = %v", req)
		}
		json.NewEncoder(w).Encode(map[string]any{"message": map[string]string{
			"content": `{"summary":"local summary","participants":["alex"],"decisions":[{"text":"go","scope":""}],"action_items":[]}`,
		}})
	}))
	defer ollama.Close()
	s.cfg.Translate.Host = ollama.URL
	s.cfg.Summary.OllamaModel = "qwen3.5:9b"

	w := do(t, s, "POST", "/api/meetings/"+m.ID+"/refine", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var got meeting.Meeting
	decode(t, w, &got)
	if !got.Refined || got.Summary != "local summary" || len(got.Decisions) != 1 {
		t.Fatalf("meeting = %+v", got)
	}
}

// TestRefineReadinessSkipsBatchPass: a summary that can't run (Ollama
// down or missing the model) answers at once, without building a batch engine or calling the summarizer.
func TestRefineReadinessSkipsBatchPass(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*testing.T, *Server)
		status int
		kind   string
		reason string
	}{
		{"ollama down", func(t *testing.T, s *Server) {
			down := httptest.NewServer(http.NotFoundHandler())
			down.Close()
			s.cfg.Translate.Host = down.URL
			s.cfg.Summary.OllamaModel = "qwen3.5:9b"
		}, http.StatusServiceUnavailable, "summary_not_ready", "Ollama isn't running. Install or start Ollama, then check again."},
		{"model missing", func(t *testing.T, s *Server) {
			ollama := fakeOllamaTagsServer(t, "translategemma:4b")
			t.Cleanup(ollama.Close)
			s.cfg.Translate.Host = ollama.URL
			s.cfg.Summary.OllamaModel = "qwen3.5:9b"
		}, http.StatusServiceUnavailable, "summary_not_ready", "The summary model qwen3.5:9b isn't downloaded yet."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store := newTestServer(t)
			m := refinableMeeting(t, s, store)
			tc.setup(t, s)
			engines := countBatchEngine(s)
			var summarized atomic.Int32
			next := s.newSummarizer
			s.newSummarizer = func(cfg *config.Config) (summarize.Summarizer, error) {
				sum, err := next(cfg)
				if err != nil {
					return nil, err
				}
				return summarizerFunc(func(ctx context.Context, in summarize.Input) (summarize.Analysis, error) {
					summarized.Add(1)
					return sum.Summarize(ctx, in)
				}), nil
			}

			start := time.Now()
			w := do(t, s, "POST", "/api/meetings/"+m.ID+"/refine", "")
			var v refineErrBody
			decode(t, w, &v)
			if w.Code != tc.status || v.Kind != tc.kind || v.Error != tc.reason {
				t.Fatalf("status = %d, body = %+v", w.Code, v)
			}
			if engines.Load() != 0 || summarized.Load() != 0 {
				t.Fatalf("batch engines built = %d, summaries = %d; want 0", engines.Load(), summarized.Load())
			}
			if d := time.Since(start); d > refineReadyTimeout {
				t.Fatalf("readiness check took %v", d)
			}
			if got, _ := store.Get(m.ID); got.Refined {
				t.Fatal("refined set although the summary wasn't ready")
			}
		})
	}
}

// summarizerFunc adapts a function to summarize.Summarizer.
type summarizerFunc func(context.Context, summarize.Input) (summarize.Analysis, error)

func (f summarizerFunc) Summarize(ctx context.Context, in summarize.Input) (summarize.Analysis, error) {
	return f(ctx, in)
}

type summaryStatusBody struct {
	Provider string  `json:"provider"`
	Ready    bool    `json:"ready"`
	Reason   *string `json:"reason"`
	Ollama   *struct {
		Reachable bool   `json:"reachable"`
		Model     string `json:"model"`
		Installed bool   `json:"installed"`
	} `json:"ollama"`
	OpenAI *struct {
		Configured bool `json:"configured"`
	} `json:"openai"`
	System *struct {
		TotalRAMGB *float64 `json:"total_ram_gb"`
		FreeDiskGB *float64 `json:"free_disk_gb"`
	} `json:"system"`
}

func getSummaryStatus(t *testing.T, s *Server) summaryStatusBody {
	t.Helper()
	w := do(t, s, "GET", "/api/summary/status", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var v summaryStatusBody
	decode(t, w, &v)
	return v
}

func TestSummaryStatusOllama(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Summary.OllamaModel = "qwen3.5:9b"

	ollama := fakeOllamaTagsServer(t, "qwen3.5:9b")
	s.cfg.Translate.Host = ollama.URL
	v := getSummaryStatus(t, s)
	if v.Provider != "ollama" || !v.Ready || v.Reason != nil || v.Ollama == nil || !v.Ollama.Reachable || !v.Ollama.Installed || v.Ollama.Model != "qwen3.5:9b" {
		t.Fatalf("installed: %+v ollama=%+v", v, v.Ollama)
	}
	ollama.Close()

	missing := fakeOllamaTagsServer(t, "translategemma:4b")
	defer missing.Close()
	s.cfg.Translate.Host = missing.URL
	v = getSummaryStatus(t, s)
	if v.Ready || v.Reason == nil || !v.Ollama.Reachable || v.Ollama.Installed {
		t.Fatalf("missing model: %+v ollama=%+v", v, v.Ollama)
	}

	s.cfg.Translate.Host = ollama.URL // closed
	v = getSummaryStatus(t, s)
	if v.Ready || v.Reason == nil || v.Ollama.Reachable {
		t.Fatalf("ollama down: %+v ollama=%+v", v, v.Ollama)
	}
}

// TestSummaryStatusSystem: the system block reports this machine's RAM
// and the free space where Ollama keeps models, rounded to one decimal.
func TestSummaryStatusSystem(t *testing.T) {
	t.Setenv("OLLAMA_MODELS", t.TempDir())
	s, _ := newTestServer(t)
	v := getSummaryStatus(t, s)
	if v.System == nil || v.System.TotalRAMGB == nil || v.System.FreeDiskGB == nil {
		t.Fatalf("system = %+v", v.System)
	}
	ram, disk := *v.System.TotalRAMGB, *v.System.FreeDiskGB
	if ram <= 0 || disk < 0 || math.Round(ram*10)/10 != ram || math.Round(disk*10)/10 != disk {
		t.Fatalf("total_ram_gb = %v, free_disk_gb = %v", ram, disk)
	}
}

func TestSummaryStatusOpenAI(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Summary.Provider = summarize.ProviderOpenAI
	v := getSummaryStatus(t, s)
	if v.Ready || v.Reason == nil || v.OpenAI == nil || v.OpenAI.Configured {
		t.Fatalf("unconfigured: %+v", v)
	}
	s.cfg.LLM = config.LLMConfig{Preset: config.LLMOpenAI, APIKey: "sk-x"}
	v = getSummaryStatus(t, s)
	if !v.Ready || !v.OpenAI.Configured {
		t.Fatalf("configured: %+v", v)
	}
}

func TestTranslatePullSummaryTarget(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Summary.OllamaModel = "qwen3.5:9b"
	var pulled string
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		pulled, _ = req["model"].(string)
		fmt.Fprintln(w, `{"status":"success"}`)
	}))
	defer ollama.Close()
	s.cfg.Translate.Host = ollama.URL

	w := do(t, s, "POST", "/api/translate/pull", `{"target":"summary"}`)
	if w.Code != http.StatusOK || pulled != "qwen3.5:9b" {
		t.Fatalf("status = %d, pulled = %q", w.Code, pulled)
	}
}

// TestConfigSummaryRedactionAndPartialPut mirrors the Soniox key tests
// for summary.openai.api_key, and covers the rest of the summary block.
func TestConfigLLMRedactionAndPartialPut(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	s, _ := newTestServer(t)

	w := do(t, s, "PUT", "/api/config", `{"summary":{"provider":"openai"},"llm":{"preset":"custom","base_url":"http://127.0.0.1:11435/v1/","strong_model":"gpt-5","api_key":"sk-sum-secret"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("put: status = %d, body = %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "sk-sum-secret") {
		t.Fatalf("put response leaks the key: %s", w.Body.String())
	}

	type body struct {
		Summary struct {
			Provider string `json:"provider"`
		} `json:"summary"`
		LLM struct {
			Preset      string `json:"preset"`
			BaseURL     string `json:"base_url"`
			StrongModel string `json:"strong_model"`
			Resolved    struct {
				BaseURL   string `json:"base_url"`
				FastModel string `json:"fast_model"`
			} `json:"resolved"`
		} `json:"llm"`
		KeySet bool `json:"llm_api_key_set"`
	}
	get := func() body {
		t.Helper()
		w := do(t, s, "GET", "/api/config", "")
		if strings.Contains(w.Body.String(), "sk-sum-secret") {
			t.Fatalf("get leaks the key: %s", w.Body.String())
		}
		var v body
		decode(t, w, &v)
		return v
	}
	v := get()
	if v.Summary.Provider != "openai" || v.LLM.BaseURL != "http://127.0.0.1:11435/v1" || v.LLM.StrongModel != "gpt-5" || !v.KeySet {
		t.Fatalf("get = %+v", v)
	}
	if v.LLM.Resolved.FastModel != "gpt-5" {
		t.Fatalf("fast model should fall back to the strong one: %+v", v.LLM.Resolved)
	}

	// Omitted or blank key keeps the stored one.
	for _, b := range []string{
		`{"llm":{"api_key":""}}`,
		`{"engine":"whisper"}`,
	} {
		if w := do(t, s, "PUT", "/api/config", b); w.Code != http.StatusOK {
			t.Fatalf("put %s: status = %d", b, w.Code)
		}
		if v := get(); !v.KeySet || v.Summary.Provider != "openai" || v.LLM.StrongModel != "gpt-5" {
			t.Fatalf("put %s lost fields: %+v", b, v)
		}
	}
	onDisk, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.LLM.APIKey != "sk-sum-secret" {
		t.Fatalf("key on disk = %q", onDisk.LLM.APIKey)
	}

	// Moving to another server (here: a preset) drops a key entered for
	// the old one; the preset's server and defaults resolve.
	do(t, s, "PUT", "/api/config", `{"llm":{"preset":"openrouter","strong_model":""}}`)
	if v := get(); v.KeySet || v.LLM.Resolved.BaseURL != "https://openrouter.ai/api/v1" || v.LLM.Resolved.FastModel != config.LLMPresets["openrouter"].FastModel {
		t.Fatalf("preset change: %+v", v)
	}

	for _, bad := range []string{
		`{"summary":{"provider":"claude"}}`,
		`{"llm":{"preset":"bard"}}`,
		`{"llm":{"base_url":"not a url"}}`,
		`{"llm":{"base_url":"ftp://x/v1"}}`,
	} {
		if w := do(t, s, "PUT", "/api/config", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("put %s: status = %d, want 400", bad, w.Code)
		}
	}
}

func TestConfigSummaryDefaultsOnGet(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	s, _ := newTestServer(t)
	s.cfg = cfg
	w := do(t, s, "GET", "/api/config", "")
	var v struct {
		Summary struct {
			Provider    string `json:"provider"`
			OllamaModel string `json:"ollama_model"`
		} `json:"summary"`
		KeySet *bool `json:"llm_api_key_set"`
	}
	decode(t, w, &v)
	if v.Summary.Provider != "ollama" || v.Summary.OllamaModel != "qwen3.5:9b" || v.KeySet == nil || *v.KeySet {
		t.Fatalf("defaults = %+v", v)
	}
}

// TestMeetingAnalysisEndpoint: refine writes analysis.json, served with
// its mind map; a meeting without one (or an unknown id) is a 404.
func TestMeetingAnalysisEndpoint(t *testing.T) {
	s, store := newTestServer(t)
	m := refinableMeeting(t, s, store)
	upWhisper(t, s)
	stubBatchEngineFor(s, []meeting.Utterance{{Speaker: "S1", Text: "We ship on Friday; Long writes the notes."}})

	w := do(t, s, "GET", "/api/meetings/"+m.ID+"/analysis", "")
	var e struct {
		Error string `json:"error"`
	}
	decode(t, w, &e)
	if w.Code != http.StatusNotFound || e.Error == "" {
		t.Fatalf("before summary: status = %d, body = %s", w.Code, w.Body.String())
	}
	if w := do(t, s, "GET", "/api/meetings/nope/analysis", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown meeting: status = %d", w.Code)
	}

	stubSummarizer(t, s, &fakeSummarizer{ex: summarize.Analysis{
		Summary:   "Shipping plan.",
		Topics:    []summarize.Topic{{ID: "t1", Title: "Release", Key: "topic:release", Evidence: []int64{1}}},
		Decisions: []summarize.AnalysisDecision{{ID: "d1", Text: "Ship on Friday", Topic: "t1", Evidence: []int64{1, 99}}},
		Actions:   []summarize.AnalysisAction{{ID: "a1", Text: "Write the notes", Owner: "Long", Evidence: []int64{1}}},
		People:    []summarize.Person{{Key: "person:long", Name: "Long"}},
	}})
	if w := do(t, s, "POST", "/api/meetings/"+m.ID+"/refine", ""); w.Code != http.StatusOK {
		t.Fatalf("refine: status = %d, body = %s", w.Code, w.Body.String())
	}

	w = do(t, s, "GET", "/api/meetings/"+m.ID+"/analysis", "")
	var v struct {
		Analysis summarize.Analysis `json:"analysis"`
		MindMap  summarize.MindNode `json:"mindmap"`
	}
	decode(t, w, &v)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	a := v.Analysis
	if a.Version != 1 || a.Generated.Transcript != "v2" || a.Generated.At == "" ||
		len(a.Decisions) != 1 || len(a.Decisions[0].Evidence) != 1 || a.Actions[0].Owner != "person:long" {
		t.Fatalf("analysis = %+v", a)
	}
	mm := v.MindMap
	if mm.Label != m.Title || len(mm.Children) != 2 || mm.Children[0].Ref != "topic:t1" ||
		mm.Children[0].Children[0].Ref != "decision:d1" || mm.Children[1].Label != "Other" {
		t.Fatalf("mindmap = %+v", mm)
	}
	got, _ := store.Get(m.ID)
	if got.Summary != "Shipping plan." || len(got.ActionItems) != 1 || got.ActionItems[0].Owner != "Long" {
		t.Fatalf("frontmatter not synced from the analysis: %+v", got)
	}
}
