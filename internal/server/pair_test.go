package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spacingmind/catchm/internal/config"
	"github.com/spacingmind/catchm/internal/meeting"
	"github.com/spacingmind/catchm/internal/pairsync/pairtest"
)

func pairCall(t *testing.T, s *Server, method, path, body string) (int, pairStatus) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var st pairStatus
	_ = json.Unmarshal(rec.Body.Bytes(), &st)
	return rec.Code, st
}

func waitPair(t *testing.T, s *Server, ok func(pairStatus) bool) pairStatus {
	t.Helper()
	var st pairStatus
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, st = pairCall(t, s, http.MethodGet, "/api/pair", ""); ok(st) {
			return st
		}
	}
	t.Fatalf("timed out in %+v", st)
	return st
}

func inState(state string) func(pairStatus) bool {
	return func(st pairStatus) bool { return st.State == state }
}

func newPairServer(t *testing.T, relay, device string) (*Server, *meeting.Store) {
	t.Helper()
	s, store := newTestServer(t)
	s.cfg = &config.Config{Cloud: config.CloudConfig{APIBaseURL: relay, DeviceID: strings.Repeat(device, 32)}}
	return s, store
}

func TestPairSyncsTwoComputers(t *testing.T) {
	_, relay := pairtest.New(t)
	a, storeA := newPairServer(t, relay, "a")
	b, storeB := newPairServer(t, relay, "b")
	m, err := storeA.Start("Budget", time.Now(), meeting.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if _, st := pairCall(t, a, http.MethodGet, "/api/pair", ""); st.State != pairIdle {
		t.Fatalf("before: %+v", st)
	}
	if code, _ := pairCall(t, a, http.MethodPost, "/api/pair/host", `{"recordings":true}`); code != http.StatusAccepted {
		t.Fatalf("host: %d", code)
	}
	waiting := waitPair(t, a, inState("waiting"))
	if len(waiting.Code) != 9 || waiting.ExpiresAt == nil || !waiting.Host {
		t.Fatalf("waiting: %+v", waiting)
	}
	if code, _ := pairCall(t, a, http.MethodPost, "/api/pair/host", `{}`); code != http.StatusConflict {
		t.Errorf("second pairing at once: %d", code)
	}
	if code, _ := pairCall(t, b, http.MethodPost, "/api/pair/join", `{"code":"`+strings.ToLower(waiting.Code)+`"}`); code != http.StatusAccepted {
		t.Fatalf("join: %d", code)
	}
	sent, got := waitPair(t, a, inState(pairDone)), waitPair(t, b, inState(pairDone))
	if sent.Sent != 1 || got.Received != 1 || sent.Code != "" {
		t.Errorf("sent %+v, got %+v", sent, got)
	}
	if doc, err := storeB.Get(m.ID); err != nil || doc.Title != "Budget" {
		t.Errorf("copied meeting: %+v, %v", doc, err)
	}
	pairCall(t, a, http.MethodPost, "/api/pair/cancel", "")
	if _, st := pairCall(t, a, http.MethodGet, "/api/pair", ""); st.State != pairIdle {
		t.Errorf("result not cleared: %+v", st)
	}
}

func TestPairCancelAndErrors(t *testing.T) {
	_, relay := pairtest.New(t)
	s, _ := newPairServer(t, relay, "a")
	if code, _ := pairCall(t, s, http.MethodPost, "/api/pair/join", `{"code":"nope"}`); code != http.StatusBadRequest {
		t.Errorf("malformed code: %d", code)
	}
	pairCall(t, s, http.MethodPost, "/api/pair/join", `{"code":"ABCD-EFGH"}`)
	if st := waitPair(t, s, inState(pairError)); st.Error != "no_host" {
		t.Errorf("unknown code: %+v", st)
	}
	pairCall(t, s, http.MethodPost, "/api/pair/host", `{}`)
	waitPair(t, s, inState("waiting"))
	pairCall(t, s, http.MethodPost, "/api/pair/cancel", "")
	if _, st := pairCall(t, s, http.MethodGet, "/api/pair", ""); st.State != pairIdle {
		t.Errorf("after cancel: %+v", st)
	}
}

func TestDeviceIDIsMadeOnce(t *testing.T) {
	t.Setenv("CATCHM_HOME", t.TempDir())
	s, _ := newTestServer(t)
	id, err := s.deviceID()
	if err != nil || len(id) != 32 {
		t.Fatalf("%q, %v", id, err)
	}
	if again, _ := s.deviceID(); again != id {
		t.Error("changed")
	}
	if cfg, err := config.Load(); err != nil || cfg.Cloud.DeviceID != id {
		t.Errorf("not saved: %v", err)
	}
}
