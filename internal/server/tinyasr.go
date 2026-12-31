package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/spacingmind/catchm/internal/config"
	"github.com/spacingmind/catchm/internal/stt"
	"github.com/spacingmind/catchm/internal/tinyasr"
)

// TinyASR is the transcription engine inside the app: no key and no
// server, but a model per language that the user downloads in Settings →
// Transcription.

const engineTinyASR = "tinyasr"

// tinyasrSupported: whether this build has the native library. A var so
// tests don't depend on how they were built.
var tinyasrSupported = tinyasr.Supported

var errTinyASRUnsupported = errors.New("TinyASR isn't included in this build of CatchM. Use the desktop app, or another engine.")

// tinyasrStore is the folder of downloaded models. It belongs to this
// computer (CatchM's data folder), not to the synced meetings.
func tinyasrStore() (*tinyasr.Store, error) {
	home, err := config.HomeDir()
	if err != nil {
		return nil, err
	}
	return tinyasr.NewStore(home), nil
}

func newTinyASR() (*stt.TinyASREngine, error) {
	if !tinyasrSupported() {
		return nil, errTinyASRUnsupported
	}
	store, err := tinyasrStore()
	if err != nil {
		return nil, err
	}
	return stt.NewTinyASREngine(store), nil
}

// tinyasrUsable says why TinyASR can't transcribe with opts, or nil.
func tinyasrUsable(opts stt.Options) error {
	e, err := newTinyASR()
	if err != nil {
		return err
	}
	return e.Usable(opts)
}

// tinyasrStatus is TinyASR's entry in GET /api/stt/status. Languages are
// the downloaded ones, so a client can tell before starting whether a
// meeting's language is covered.
type tinyasrStatus struct {
	sttEngineStatus
	Supported bool     `json:"supported"`
	Languages []string `json:"languages"`
}

func readTinyASRStatus() tinyasrStatus {
	st := tinyasrStatus{Supported: tinyasrSupported(), Languages: []string{}}
	if err := tinyasrUsable(stt.Options{}); err != nil {
		st.Reason = err.Error()
		return st
	}
	st.Ready = true
	if store, err := tinyasrStore(); err == nil {
		st.Languages = store.Languages()
	}
	return st
}

// tinyasrModel is one row of GET /api/tinyasr/models. Size is what a
// download would fetch, or for an installed model what it fetched.
type tinyasrModel struct {
	ID        string   `json:"id"`
	Languages []string `json:"languages"`
	Size      int64    `json:"size"`
	Installed bool     `json:"installed"`
}

func (s *Server) handleTinyASRModels(w http.ResponseWriter, _ *http.Request) {
	store, err := tinyasrStore()
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	models := []tinyasrModel{}
	for _, p := range tinyasr.Packs() {
		m := tinyasrModel{ID: p.ID, Languages: p.Languages, Size: store.DownloadSize(p), Installed: store.Installed(p)}
		if m.Installed {
			m.Size = p.Size()
		}
		models = append(models, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": tinyasrSupported(), "models": models})
}

// tinyasrDownloads holds the ids being downloaded, so a second click (or
// window) doesn't fetch the same model again.
var tinyasrDownloads sync.Map

// tinyasrDownload is a seam for tests.
var tinyasrDownload = (*tinyasr.Store).Download

// handleTinyASRDownload downloads a model, answering NDJSON lines
// {"done","total"} (bytes) while it runs, then {"installed":true} or
// {"error"}. Closing the request cancels the download.
func (s *Server) handleTinyASRDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !tinyasrSupported() {
		httpError(w, http.StatusConflict, errTinyASRUnsupported.Error())
		return
	}
	if !tinyasr.Known(id) {
		httpError(w, http.StatusNotFound, tinyasr.ErrUnknownPack.Error())
		return
	}
	store, err := tinyasrStore()
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, busy := tinyasrDownloads.LoadOrStore(id, true); busy {
		httpError(w, http.StatusConflict, "This model is already being downloaded.")
		return
	}
	defer tinyasrDownloads.Delete(id)

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	send := func(v any) {
		_ = enc.Encode(v)
		if flusher != nil {
			flusher.Flush()
		}
	}
	var last time.Time
	err = tinyasrDownload(store, r.Context(), id, func(done, total int64) {
		if now := time.Now(); done == total || now.Sub(last) >= 100*time.Millisecond {
			last = now
			send(map[string]int64{"done": done, "total": total})
		}
	})
	switch {
	case errors.Is(err, context.Canceled):
	case err != nil:
		send(map[string]string{"error": err.Error()})
	default:
		send(map[string]bool{"installed": true})
	}
}

func (s *Server) handleTinyASRRemove(w http.ResponseWriter, r *http.Request) {
	store, err := tinyasrStore()
	if err == nil {
		err = store.Remove(r.PathValue("id"))
	}
	switch {
	case errors.Is(err, tinyasr.ErrUnknownPack):
		httpError(w, http.StatusNotFound, err.Error())
	case err != nil:
		httpError(w, http.StatusInternalServerError, err.Error())
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
