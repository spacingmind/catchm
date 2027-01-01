package pairsync

import (
	"encoding/json"
	"sync"
)

// outbox queues what this computer sends, so the receiving side never
// waits on the network: if both computers did, they'd deadlock. File data
// waits for room in the window, which also bounds the queue.
type outbox struct {
	mu      sync.Mutex
	cond    *sync.Cond
	queue   [][]byte
	unacked int64
	closed  bool // no more messages; drain sends what's left
	err     error
}

func newOutbox() *outbox {
	o := &outbox{}
	o.cond = sync.NewCond(&o.mu)
	return o
}

func (o *outbox) push(frame []byte) {
	if !o.closed {
		o.queue = append(o.queue, frame)
		o.cond.Broadcast()
	}
}

func (o *outbox) control(m message) {
	b, _ := json.Marshal(m) // plain fields: can't fail
	o.mu.Lock()
	defer o.mu.Unlock()
	o.push(append([]byte{frameControl}, b...))
}

// data queues a data frame once the window has room.
func (o *outbox) data(frame []byte) error {
	n := int64(len(frame) - 1)
	o.mu.Lock()
	defer o.mu.Unlock()
	for o.err == nil && !o.closed && o.unacked+n > window {
		o.cond.Wait()
	}
	if o.err != nil {
		return o.err
	}
	if o.closed {
		return ErrPeerLeft
	}
	o.unacked += n
	o.push(frame)
	return nil
}

func (o *outbox) acked(n int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.unacked = max(0, o.unacked-n)
	o.cond.Broadcast()
}

// close lets drain finish the queue and return.
func (o *outbox) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	o.cond.Broadcast()
}

// fail wakes a sender waiting for the window; queued messages still go.
func (o *outbox) fail(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err == nil {
		o.err = err
	}
	o.cond.Broadcast()
}

// drain writes the queue until close, or until a write fails.
func (o *outbox) drain(write func([]byte) error) {
	for {
		o.mu.Lock()
		for len(o.queue) == 0 && !o.closed {
			o.cond.Wait()
		}
		if len(o.queue) == 0 {
			o.mu.Unlock()
			return
		}
		frame := o.queue[0]
		o.queue = o.queue[1:]
		o.mu.Unlock()
		if err := write(frame); err != nil {
			o.fail(err)
			o.close()
			return
		}
	}
}
