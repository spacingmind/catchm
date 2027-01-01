package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spacingmind/catchm/internal/config"
	"github.com/spacingmind/catchm/internal/meeting"
	"github.com/spacingmind/catchm/internal/summarize"
	"github.com/spacingmind/catchm/internal/sysinfo"
	"github.com/spacingmind/catchm/internal/translate"
)

// summaryStatusTimeout bounds the Ollama probe so the status check
// answers quickly when it is unreachable.
const summaryStatusTimeout = 3 * time.Second

// refineReadyTimeout bounds refine's readiness probe, so checking before
// the batch pass never adds noticeable delay.
const refineReadyTimeout = 2 * time.Second

// summaryStatus is GET /api/summary/status's body. Ready and Reason are
// for the active provider; every provider's block is included so the
// settings page can show each option's readiness.
type summaryStatus struct {
	Provider string              `json:"provider"`
	Ready    bool                `json:"ready"`
	Reason   string              `json:"reason,omitempty"`
	Ollama   *ollamaSummaryState `json:"ollama,omitempty"`
	OpenAI   *openaiSummaryState `json:"openai,omitempty"`
	System   *sysinfo.Info       `json:"system,omitempty"`
}

type ollamaSummaryState struct {
	Reachable bool   `json:"reachable"`
	Model     string `json:"model"`
	Installed bool   `json:"installed"`
}

type openaiSummaryState struct {
	Configured bool `json:"configured"`
}

// handleSummaryStatus reports whether summaries can run with the chosen
// provider. It always answers 200: an unreachable Ollama is a
// status, not a server error. It never sends meeting data anywhere.
func (s *Server) handleSummaryStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg := *s.cfg
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), summaryStatusTimeout)
	defer cancel()
	st := summaryReadiness(ctx, &cfg, true)
	info := sysinfo.Read()
	st.System = &info
	writeJSON(w, http.StatusOK, st)
}

// summaryReadiness probes the providers and sets Ready and Reason for
// the active one. With all, every provider's block is
// probed (for the settings page); otherwise only the active provider's.
// It never sends meeting data anywhere.
func summaryReadiness(ctx context.Context, cfg *config.Config, all bool) summaryStatus {
	provider := summarize.ProviderOf(cfg)
	ollama := &ollamaSummaryState{Model: cfg.Summary.OllamaModel}
	if all || provider == summarize.ProviderOllama {
		if names, err := translate.ListModels(ctx, cfg.Translate.Host); err == nil {
			ollama.Reachable = true
			ollama.Installed = modelInstalled(names, cfg.Summary.OllamaModel)
		}
	}
	openai := &openaiSummaryState{Configured: cfg.LLM.Ready()}

	st := summaryStatus{Provider: provider, Ollama: ollama, OpenAI: openai}
	switch st.Provider {
	case summarize.ProviderOllama:
		switch {
		case !ollama.Reachable:
			st.Reason = "Ollama isn't running. Install or start Ollama, then check again."
		case !ollama.Installed:
			st.Reason = fmt.Sprintf("The summary model %s isn't downloaded yet.", ollama.Model)
		}
	case summarize.ProviderOpenAI:
		if !openai.Configured {
			st.Reason = "Set up your AI provider (API key and model) in Settings → Summaries."
		}
	default:
		st.Reason = fmt.Sprintf("Unknown summary provider %q. Pick one in Settings → Summaries.", st.Provider)
	}
	st.Ready = st.Reason == ""
	return st
}

// err is st's not-ready state as a classified summary error, or nil
// when ready.
func (st summaryStatus) err() error {
	if st.Ready {
		return nil
	}
	return &summarize.Error{Kind: summarize.KindNotReady, Message: st.Reason}
}

// modelInstalled matches Ollama's tag list, where an untagged name is
// listed as "<name>:latest".
func modelInstalled(names []string, model string) bool {
	if model == "" {
		return false
	}
	for _, n := range names {
		if n == model || n == model+":latest" {
			return true
		}
	}
	return false
}

// validateSummaryBaseURL checks an OpenAI-compatible base URL: absolute
// http(s) with a host and no userinfo, query or fragment. The trailing
// slash is trimmed as normalization.
func validateSummaryBaseURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("must be an absolute http or https URL")
	}
	if u.User != nil {
		return "", fmt.Errorf("userinfo not allowed")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return "", fmt.Errorf("query and fragment not allowed")
	}
	return trimmed, nil
}

// handleMeetingAnalysis answers GET /api/meetings/{id}/analysis with the
// meeting's analysis.json and the mind map derived from it, or 404 when
// the meeting (or its analysis) doesn't exist.
func (s *Server) handleMeetingAnalysis(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m, err := s.surface.GetMeeting(id)
	if err != nil {
		respondErr(w, err)
		return
	}
	raw, err := s.surface.Store().ReadAnalysis(id)
	if errors.Is(err, meeting.ErrNoAnalysis) {
		httpErrorCode(w, http.StatusNotFound, "summary_required", "This meeting has no analysis yet. Create a summary to make one.")
		return
	}
	if err != nil {
		respondErr(w, err)
		return
	}
	var a summarize.Analysis
	if err := json.Unmarshal(raw, &a); err != nil {
		httpError(w, http.StatusInternalServerError, "The meeting's analysis.json can't be read: "+err.Error())
		return
	}
	writeAnalysis(w, a, m.Title)
}

// writeAnalysis answers 200 with an analysis and its derived mind map,
// the body of GET /analysis and POST /flows.
func writeAnalysis(w http.ResponseWriter, a summarize.Analysis, title string) {
	writeJSON(w, http.StatusOK, struct {
		Analysis summarize.Analysis `json:"analysis"`
		MindMap  summarize.MindNode `json:"mindmap"`
	}{a, summarize.BuildMindMap(a, title)})
}

// handleFindFlows answers POST /api/meetings/{id}/flows: it runs the
// on-demand flows pass over the meeting's transcript, stores the flows
// in analysis.json and answers like GET /analysis. It needs an analysis
// (409 otherwise) and a ready provider; errors are {error, kind} as for
// refine.
func (s *Server) handleFindFlows(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m, err := s.surface.GetMeeting(id)
	if err != nil {
		respondErr(w, err)
		return
	}
	noAnalysis := func() { httpErrorCode(w, http.StatusConflict, "summary_required", "Create a summary first.") }
	if _, err := s.surface.Store().ReadAnalysis(id); errors.Is(err, meeting.ErrNoAnalysis) {
		noAnalysis()
		return
	} else if err != nil {
		respondErr(w, err)
		return
	}
	s.mu.Lock()
	cfg := *s.cfg
	s.mu.Unlock()
	readyCtx, cancel := context.WithTimeout(r.Context(), refineReadyTimeout)
	st := summaryReadiness(readyCtx, &cfg, false)
	cancel()
	if err := st.err(); err != nil {
		respondSummaryErr(w, err)
		return
	}
	sum, err := s.newSummarizer(&cfg)
	if err != nil {
		respondSummaryErr(w, err)
		return
	}
	ff, ok := sum.(summarize.FlowFinder)
	if !ok {
		respondSummaryErr(w, &summarize.Error{Kind: summarize.KindNotReady, Message: "Finding flows isn't available with this summary provider."})
		return
	}
	defer s.hold(id)()
	a, err := summarize.FindMeetingFlows(r.Context(), s.surface.Store(), id, ff)
	switch {
	case errors.Is(err, meeting.ErrNoAnalysis):
		noAnalysis()
	case err != nil:
		respondSummaryErr(w, err)
	default:
		writeAnalysis(w, a, m.Title)
	}
}
