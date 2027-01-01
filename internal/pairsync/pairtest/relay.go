// Package pairtest is a stand-in for the pairing relay in tests.
package pairtest

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Relay mirrors catchm-api's src/pair.ts: two sockets per room,
// binary passed across, everyone out when one leaves.
type Relay struct {
	mu    sync.Mutex
	rooms map[string]map[string]*relayPeer
	// seen is every byte that crossed the relay.
	seen bytes.Buffer
	// cutAfter hangs up on both once this many bytes crossed; 0 = never.
	cutAfter int
}

type relayPeer struct {
	ws  *websocket.Conn
	out chan []byte // big: the real relay buffers instead of blocking
}

// New starts a relay for the test and returns it and its address.
func New(t *testing.T) (*Relay, string) {
	r := &Relay{rooms: map[string]map[string]*relayPeer{}}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return r, srv.URL
}

func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	room, role := strings.TrimPrefix(req.URL.Path, "/pair/"), req.URL.Query().Get("role")
	other := "guest"
	if role == "guest" {
		other = "host"
	}
	r.mu.Lock()
	peers := r.rooms[room]
	if role == "guest" && peers["host"] == nil {
		r.mu.Unlock()
		http.Error(w, "no host", http.StatusNotFound)
		return
	}
	if peers[role] != nil {
		r.mu.Unlock()
		http.Error(w, "in use", http.StatusConflict)
		return
	}
	ws, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
	if err != nil {
		r.mu.Unlock()
		return
	}
	me := &relayPeer{ws: ws, out: make(chan []byte, 4096)}
	if peers == nil {
		peers = map[string]*relayPeer{}
		r.rooms[room] = peers
	}
	peers[role] = me
	if role == "guest" {
		_ = peers["host"].ws.WriteMessage(websocket.TextMessage, []byte("joined"))
	}
	r.mu.Unlock()
	go func() {
		for msg := range me.out {
			_ = ws.WriteMessage(websocket.BinaryMessage, msg)
		}
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4001, ""), time.Now().Add(time.Second))
	}()
	defer ws.Close()
	for {
		_, msg, err := ws.ReadMessage()
		r.mu.Lock()
		p := peers[other]
		if err == nil {
			r.seen.Write(msg)
		}
		if err != nil || p == nil || r.cutAfter > 0 && r.seen.Len() > r.cutAfter {
			for k, p := range peers {
				close(p.out)
				delete(peers, k)
			}
			if r.rooms[room] != nil && len(r.rooms[room]) == 0 {
				delete(r.rooms, room)
			}
			r.mu.Unlock()
			// Like the real relay, let the client close: hanging up on
			// unread data would lose what it hasn't read yet.
			for err == nil {
				_, _, err = ws.ReadMessage()
			}
			return
		}
		p.out <- msg
		r.mu.Unlock()
	}
}

// Seen is every byte that crossed the relay so far.
func (r *Relay) Seen() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return bytes.Clone(r.seen.Bytes())
}

// CutAfter makes the relay drop both computers once n bytes crossed; 0
// means never.
func (r *Relay) CutAfter(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cutAfter = n
}
