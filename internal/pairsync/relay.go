package pairsync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// transport carries whole messages to the other computer, in order.
type transport interface {
	Read() ([]byte, error)
	Write([]byte) error
	// Finish says nothing more will be written. The other side closes
	// once it has read everything, which ends Read.
	Finish()
	Close() error
}

const (
	roleHost  = "host"
	roleGuest = "guest"

	pingEvery   = 25 * time.Second
	readTimeout = 75 * time.Second // three missed pings
	maxMessage  = 1 << 20          // the relay's own limit
)

// Relay close codes (catchm-api src/pair.ts).
const (
	closePeerLeft = 4001
	closeLimit    = 4003
)

// relayConn is a room on the pairing relay.
type relayConn struct {
	ws     *websocket.Conn
	done   chan struct{}
	closed sync.Once
}

// dialRelay opens (host) or joins (guest) a room.
func dialRelay(ctx context.Context, baseURL, room, role string) (*relayConn, error) {
	// http→ws, https→wss.
	url := "ws" + strings.TrimPrefix(strings.TrimRight(baseURL, "/"), "http") + "/pair/" + room + "?role=" + role
	dialer := &websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: 10 * time.Second}
	ws, resp, err := dialer.DialContext(ctx, url, nil)
	// No answer at all is often a moment's trouble on the way.
	for try := 1; err != nil && resp == nil && ctx.Err() == nil && try < 3; try++ {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			ws, resp, err = dialer.DialContext(ctx, url, nil)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if resp == nil {
			return nil, fmt.Errorf("%w: %v", ErrOffline, err)
		}
		switch {
		case resp.StatusCode == http.StatusConflict && role == roleHost:
			return nil, errRoomTaken
		case resp.StatusCode == http.StatusConflict:
			return nil, ErrCodeInUse
		case resp.StatusCode == http.StatusNotFound && role == roleGuest:
			return nil, ErrNoHost
		case resp.StatusCode == http.StatusNotFound:
			return nil, ErrUnavailable
		case resp.StatusCode == http.StatusTooManyRequests:
			return nil, ErrRateLimited
		}
		return nil, fmt.Errorf("%w: HTTP %d", ErrOffline, resp.StatusCode)
	}
	c := &relayConn{ws: ws, done: make(chan struct{})}
	ws.SetReadLimit(maxMessage)
	_ = ws.SetReadDeadline(time.Now().Add(readTimeout))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(readTimeout)) })
	go c.ping()
	return c, nil
}

// ping keeps idle connections open through proxies and notices dead ones.
func (c *relayConn) ping() {
	t := time.NewTicker(pingEvery)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			_ = c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
		}
	}
}

// waitPeer blocks a host until a guest joins.
func (c *relayConn) waitPeer() error {
	for {
		kind, msg, err := c.ws.ReadMessage()
		if err != nil {
			return relayErr(err)
		}
		if kind == websocket.TextMessage && string(msg) == "joined" {
			return nil
		}
	}
}

func (c *relayConn) Read() ([]byte, error) {
	for {
		kind, msg, err := c.ws.ReadMessage()
		if err != nil {
			return nil, relayErr(err)
		}
		_ = c.ws.SetReadDeadline(time.Now().Add(readTimeout))
		if kind == websocket.BinaryMessage {
			return msg, nil
		}
	}
}

func (c *relayConn) Write(msg []byte) error {
	_ = c.ws.SetWriteDeadline(time.Now().Add(readTimeout))
	if err := c.ws.WriteMessage(websocket.BinaryMessage, msg); err != nil {
		return relayErr(err)
	}
	return nil
}

func (c *relayConn) Finish() {
	_ = c.ws.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
}

func (c *relayConn) Close() error {
	c.closed.Do(func() {
		close(c.done)
		c.Finish()
		_ = c.ws.Close()
	})
	return nil
}

func relayErr(err error) error {
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		switch ce.Code {
		case closePeerLeft:
			return ErrPeerLeft
		case closeLimit:
			return ErrLimit
		}
	}
	return ErrOffline
}
