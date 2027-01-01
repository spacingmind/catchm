package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spacingmind/catchm/internal/config"
	"github.com/spacingmind/catchm/internal/pairsync"
	"github.com/spacingmind/catchm/internal/sysinfo"
)

// Pairing states, on top of pairsync's phases.
const (
	pairIdle  = "idle"
	pairDone  = "done"
	pairError = "error"
)

// pairStatus is GET /api/pair's body: the running pairing, or how the
// last one ended.
type pairStatus struct {
	State     string     `json:"state"` // idle | waiting | connecting | syncing | done | error
	Host      bool       `json:"host"`  // this computer shows the code
	Code      string     `json:"code,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	PeerName  string     `json:"peer_name,omitempty"`
	// Both directions together.
	DoneBytes  int64 `json:"done_bytes"`
	TotalBytes int64 `json:"total_bytes"`
	// Set when done.
	Sent       int           `json:"sent"`
	Received   int           `json:"received"`
	Conflicted []pairMeeting `json:"conflicted,omitempty"`
	// Set on error: a pairsync.Reason.
	Error string `json:"error,omitempty"`
}

type pairMeeting struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// pairing holds the one pairing that can run at a time.
type pairing struct {
	mu     sync.Mutex
	status pairStatus
	cancel context.CancelFunc // nil when none is running
	done   chan struct{}
}

func (s *Server) handlePairStatus(w http.ResponseWriter, _ *http.Request) {
	s.pair.mu.Lock()
	st := s.pair.status
	s.pair.mu.Unlock()
	if st.State == "" {
		st.State = pairIdle
	}
	writeJSON(w, http.StatusOK, st)
}

// handlePairHost makes a code and waits for the other computer.
func (s *Server) handlePairHost(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Recordings bool `json:"recordings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "bad json")
		return
	}
	s.startPairing(w, true, func(ctx context.Context, o pairsync.Options) (*pairsync.Result, error) {
		return pairsync.Host(ctx, o, req.Recordings, func(code string, expires time.Time) {
			s.pair.mu.Lock()
			defer s.pair.mu.Unlock()
			s.pair.status.Code, s.pair.status.ExpiresAt = code, &expires
		})
	})
}

// handlePairJoin syncs with the computer showing the typed code.
func (s *Server) handlePairJoin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "bad json")
		return
	}
	if _, err := pairsync.ParseCode(req.Code); err != nil {
		httpErrorCode(w, http.StatusBadRequest, pairsync.Reason(err), err.Error())
		return
	}
	s.startPairing(w, false, func(ctx context.Context, o pairsync.Options) (*pairsync.Result, error) {
		return pairsync.Join(ctx, o, req.Code)
	})
}

// handlePairCancel stops the running pairing, or clears how the last one
// ended. It answers once that's done.
func (s *Server) handlePairCancel(w http.ResponseWriter, _ *http.Request) {
	s.pair.mu.Lock()
	cancel, done := s.pair.cancel, s.pair.done
	if cancel == nil {
		s.pair.status = pairStatus{State: pairIdle}
	}
	s.pair.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) startPairing(w http.ResponseWriter, host bool, run func(context.Context, pairsync.Options) (*pairsync.Result, error)) {
	o, err := s.pairOptions()
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.pair.mu.Lock()
	defer s.pair.mu.Unlock()
	if s.pair.cancel != nil {
		httpErrorCode(w, http.StatusConflict, "pairing_active", "a sync is already running")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.pair.cancel, s.pair.done = cancel, done
	s.pair.status = pairStatus{State: string(pairsync.PhaseConnecting), Host: host}
	go func() {
		defer close(done)
		defer cancel()
		res, err := run(ctx, o)
		st := s.pairOutcome(host, res, err)
		s.pair.mu.Lock()
		defer s.pair.mu.Unlock()
		s.pair.status, s.pair.cancel = st, nil
	}()
	writeJSON(w, http.StatusAccepted, s.pair.status)
}

func (s *Server) pairOutcome(host bool, res *pairsync.Result, err error) pairStatus {
	if errors.Is(err, context.Canceled) {
		return pairStatus{State: pairIdle}
	}
	if err != nil {
		reason := pairsync.Reason(err)
		log.Printf("pair sync: %s: %v", reason, err)
		return pairStatus{State: pairError, Host: host, Error: reason}
	}
	st := pairStatus{State: pairDone, Host: host, PeerName: res.PeerName, Sent: len(res.Sent), Received: len(res.Received)}
	for _, id := range res.Conflicted {
		m := pairMeeting{ID: id, Title: id}
		if doc, err := s.surface.GetMeeting(id); err == nil {
			m.Title = doc.Title
		}
		st.Conflicted = append(st.Conflicted, m)
	}
	return st
}

func (s *Server) pairOptions() (pairsync.Options, error) {
	home, err := config.HomeDir()
	if err != nil {
		return pairsync.Options{}, err
	}
	id, err := s.deviceID()
	if err != nil {
		return pairsync.Options{}, err
	}
	name, _ := os.Hostname()
	name, _, _ = strings.Cut(name, ".") // "Mac.lan" → "Mac"
	if name == "" {
		name = "CatchM"
	}
	store := s.surface.Store()
	s.mu.Lock()
	relay := s.cfg.Cloud.APIBaseURL
	s.mu.Unlock()
	if relay == "" {
		relay = config.DefaultRelayURL
	}
	return pairsync.Options{
		Store:      store,
		StateDir:   home,
		RelayURL:   relay,
		DeviceID:   id,
		DeviceName: name,
		Busy: func(id string) bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.pipelines[id] != nil
		},
		FreeBytes: func() int64 { return sysinfo.FreeBytes(store.Root()) },
		OnProgress: func(p pairsync.Progress) {
			s.pair.mu.Lock()
			defer s.pair.mu.Unlock()
			st := &s.pair.status
			st.State, st.PeerName, st.DoneBytes, st.TotalBytes = string(p.Phase), p.PeerName, p.DoneBytes, p.TotalBytes
			if p.Phase != pairsync.PhaseWaiting {
				st.Code, st.ExpiresAt = "", nil // spent
			}
		},
	}, nil
}

// deviceID returns this installation's random id, making it on first
// use. The other computer remembers it to tell edits from conflicts.
func (s *Server) deviceID() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id := s.cfg.Cloud.DeviceID; id != "" {
		return id, nil
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	updated := *s.cfg
	updated.Cloud.DeviceID = hex.EncodeToString(b)
	if err := config.Save(&updated); err != nil {
		return "", err
	}
	s.cfg = &updated
	return updated.Cloud.DeviceID, nil
}
