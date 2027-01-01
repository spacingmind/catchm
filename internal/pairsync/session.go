package pairsync

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/spacingmind/catchm/internal/meeting"
)

const (
	protocolVersion = 1

	handshakeTimeout = 30 * time.Second

	chunkSize = 256 << 10
	// window is how much file data may be on its way unacknowledged. It
	// bounds what the relay has to hold in memory.
	window   = 4 << 20
	ackEvery = 1 << 20

	manifestBatch = 500
	maxCoreSize   = 512 << 20
	// keepFree is left on the disk after receiving.
	keepFree = 1 << 30
)

var deviceRE = regexp.MustCompile(`^[a-f0-9]{16,64}$`)

// Options is what a pairing needs from the app.
type Options struct {
	Store      *meeting.Store
	StateDir   string // where per-peer merge history lives
	RelayURL   string
	DeviceID   string // random hex id of this installation
	DeviceName string
	// Busy reports a meeting that is being recorded; it's left alone.
	Busy func(id string) bool
	// FreeBytes is the free space where meetings are stored, or -1.
	FreeBytes  func() int64
	OnProgress func(Progress)
}

// Phase is where a pairing is.
type Phase string

const (
	PhaseWaiting    Phase = "waiting" // code shown, nobody joined yet
	PhaseConnecting Phase = "connecting"
	PhaseSyncing    Phase = "syncing"
)

// Progress counts both directions.
type Progress struct {
	Phase      Phase  `json:"phase"`
	PeerName   string `json:"peer_name,omitempty"`
	DoneBytes  int64  `json:"done_bytes"`
	TotalBytes int64  `json:"total_bytes"`
}

// Result lists the meetings a run touched, by id.
type Result struct {
	PeerName   string   `json:"peer_name"`
	Sent       []string `json:"sent"`
	Received   []string `json:"received"`
	Conflicted []string `json:"conflicted"`
}

// Host shows a code (through onCode) and syncs with the computer that
// joins with it. audio false leaves recordings out.
func Host(ctx context.Context, o Options, audio bool, onCode func(code string, expires time.Time)) (*Result, error) {
	var conn *relayConn
	var code Code
	for try := 0; ; try++ {
		code = NewCode()
		var err error
		if conn, err = dialRelay(ctx, o.RelayURL, code.room, roleHost); err == nil {
			break
		}
		if !errors.Is(err, errRoomTaken) || try == 4 {
			return nil, err
		}
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	expires := time.Now().Add(CodeTTL)
	onCode(code.String(), expires)
	o.progress(Progress{Phase: PhaseWaiting})
	expired := make(chan struct{})
	timer := time.AfterFunc(CodeTTL, func() { close(expired); conn.Close() })
	err := conn.waitPeer()
	timer.Stop()
	select {
	case <-expired:
		return nil, ErrExpired
	default:
	}
	if err != nil {
		return nil, ctxErr(ctx, err)
	}
	o.progress(Progress{Phase: PhaseConnecting})
	stop() // from here a cancel says goodbye first
	return runSession(ctx, o, conn, code, true, audio)
}

// Join syncs with the computer showing code.
func Join(ctx context.Context, o Options, typed string) (*Result, error) {
	code, err := ParseCode(typed)
	if err != nil {
		return nil, err
	}
	o.progress(Progress{Phase: PhaseConnecting})
	conn, err := dialRelay(ctx, o.RelayURL, code.room, roleGuest)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return runSession(ctx, o, conn, code, false, false)
}

func (o Options) progress(p Progress) {
	if o.OnProgress != nil {
		o.OnProgress(p)
	}
}

func ctxErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Message kinds inside the encrypted channel.
const (
	frameControl byte = 1 // JSON message
	frameData    byte = 2 // the next bytes of the announced item's files
)

type fileInfo struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// message is every control message; T says which fields matter.
type message struct {
	T string `json:"t"`

	// hello
	Version int    `json:"v,omitempty"`
	Device  string `json:"device,omitempty"`
	Name    string `json:"name,omitempty"`
	Audio   bool   `json:"audio,omitempty"` // host's choice

	// manifest
	Meetings []entry `json:"meetings,omitempty"`
	Last     bool    `json:"last,omitempty"`

	// item, skip, applied
	ID    string     `json:"id,omitempty"`
	Kind  kind       `json:"kind,omitempty"`
	Files []fileInfo `json:"files,omitempty"`
	Mod   int64      `json:"mod,omitempty"`
	Sum   string     `json:"sum,omitempty"`

	Bytes int64  `json:"bytes,omitempty"` // ack
	Code  string `json:"code,omitempty"`  // error
}

type session struct {
	o    Options
	lib  library
	ch   *channel
	out  *outbox
	host bool
	// written closes when everything queued was sent, or can't be.
	written chan struct{}

	peer      string
	peerName  string
	state     peerState
	mine      map[string]entry // this computer's list when the sync began
	expect    map[string]step  // still to receive
	incoming  *incoming
	unackedIn int64

	mu       sync.Mutex // guards what the sender and receiver both touch
	inFlight map[string]string
	toSend   int  // steps not yet applied by the peer
	toGet    int  // steps not yet received
	weEnded  bool // everything we send is queued
	theyDid  bool // everything they send has arrived
	saidBye  bool
	progress Progress
	result   Result
}

func stepKey(id string, k kind) string { return string(k) + "/" + id }

func runSession(ctx context.Context, o Options, t transport, code Code, host, audio bool) (*Result, error) {
	// Someone who joins and says nothing mustn't hold the code forever.
	hsCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	stop := context.AfterFunc(hsCtx, func() { t.Close() })
	ch, err := handshake(t, code, host)
	stop()
	cancel()
	if err != nil {
		return nil, ctxErr(ctx, err)
	}
	s := &session{
		o: o, ch: ch, out: newOutbox(), host: host,
		lib:      library{store: o.Store, busy: o.Busy},
		inFlight: map[string]string{},
		written:  make(chan struct{}),
	}
	go func() {
		defer close(s.written)
		s.out.drain(ch.send)
	}()
	stop = context.AfterFunc(ctx, func() { s.hangUp(ctx.Err()) })
	defer stop()

	err = s.run(audio)
	if err != nil {
		err = ctxErr(ctx, err)
	}
	s.hangUp(err)
	for {
		if _, e := t.Read(); e != nil {
			break
		}
	}
	_ = t.Close()
	if s.incoming != nil {
		s.incoming.discard()
	}
	// Whatever did finish counts, even when the rest failed.
	if s.peer != "" && s.state.Meetings != nil {
		s.mu.Lock()
		s.state.Name, s.state.LastSync = s.peerName, time.Now()
		saveErr := saveState(o.StateDir, s.peer, s.state)
		s.mu.Unlock()
		if err == nil {
			err = saveErr
		}
	}
	if err != nil {
		return nil, err
	}
	s.result.PeerName = s.peerName
	return &s.result, nil
}

// hangUp tells the other computer why (unless it already knows), sends
// what's still queued and says that was all. Closing outright could lose
// those last messages, so whoever is reading goes on until the relay
// closes. Both waits are bounded: the link may be dead. Safe to call more
// than once.
func (s *session) hangUp(err error) {
	if err != nil && !isRemote(err) {
		s.out.control(message{T: "error", Code: wireCode(err)})
	}
	s.out.close()
	select {
	case <-s.written:
	case <-time.After(3 * time.Second):
	}
	s.ch.t.Finish()
	time.AfterFunc(2*time.Second, func() { _ = s.ch.t.Close() })
}

// isRemote reports errors where the other side is gone or already knows.
func isRemote(err error) bool {
	for _, e := range []error{ErrPeerLeft, ErrPeerCanceled, ErrPeerFailed, ErrPeerNoSpace, ErrOffline, ErrLimit} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

func (s *session) run(audio bool) error {
	audio, err := s.hello(audio)
	if err != nil {
		return err
	}
	theirs, err := s.exchangeLists()
	if err != nil {
		return err
	}
	var send, receive []step
	if s.host {
		send, receive = plan(s.mine, theirs, audio)
	} else {
		receive, send = plan(theirs, s.mine, audio)
	}

	s.expect = make(map[string]step, len(receive))
	var in, total int64
	for _, st := range receive {
		s.expect[stepKey(st.id, st.kind)] = st
		in += st.size
	}
	total = in
	for _, st := range send {
		total += st.size
	}
	// A full computer can still send everything to a new one.
	if s.o.FreeBytes != nil && in > 0 {
		if free := s.o.FreeBytes(); free >= 0 && in+keepFree > free {
			return ErrNoSpace
		}
	}
	s.mu.Lock()
	// Meetings that already match are agreed on from now.
	for id, e := range s.mine {
		if t, ok := theirs[id]; ok && t.Sum == e.Sum {
			s.state.Meetings[id] = e.Sum
		}
	}
	for id := range s.state.Meetings {
		_, here := s.mine[id]
		_, there := theirs[id]
		if !here && !there {
			delete(s.state.Meetings, id)
		}
	}
	s.toSend, s.toGet = len(send), len(receive)
	s.progress = Progress{Phase: PhaseSyncing, PeerName: s.peerName, TotalBytes: total}
	s.o.progress(s.progress)
	s.mu.Unlock()

	sendErr := make(chan error, 1)
	go func() {
		err := s.sendAll(send)
		sendErr <- err
		if err != nil {
			s.hangUp(err) // unblocks receiveAll
		}
	}()
	err = s.receiveAll()
	if err != nil {
		s.out.fail(err) // unblocks the sender
	}
	if e := <-sendErr; e != nil && !errors.Is(e, err) && (err == nil || errors.Is(err, ErrOffline)) {
		return e
	}
	return err
}

func (s *session) hello(audio bool) (bool, error) {
	s.out.control(message{T: "hello", Version: protocolVersion, Device: s.o.DeviceID, Name: s.o.DeviceName, Audio: audio})
	m, err := s.expectMessage("hello")
	if err != nil {
		return false, err
	}
	if m.Version != protocolVersion {
		return false, ErrVersion
	}
	if !deviceRE.MatchString(m.Device) {
		return false, errProtocol
	}
	s.peer, s.peerName = m.Device, m.Name
	s.state = loadState(s.o.StateDir, s.peer)
	if !s.host {
		audio = m.Audio
	}
	return audio, nil
}

func (s *session) exchangeLists() (map[string]entry, error) {
	mine, err := s.lib.entries(s.state.Meetings)
	if err != nil {
		return nil, err
	}
	s.mine = mine
	list := make([]entry, 0, len(mine))
	for _, e := range mine {
		list = append(list, e)
	}
	for {
		n := min(len(list), manifestBatch)
		s.out.control(message{T: "manifest", Meetings: list[:n], Last: n == len(list)})
		if list = list[n:]; len(list) == 0 {
			break
		}
	}
	theirs := map[string]entry{}
	for {
		m, err := s.expectMessage("manifest")
		if err != nil {
			return nil, err
		}
		for _, e := range m.Meetings {
			if !idRE.MatchString(e.ID) || e.Audio != "" && !audioRE.MatchString(e.Audio) ||
				min(e.Size, e.AnalysisSize, e.AudioSize) < 0 {
				return nil, errProtocol
			}
			theirs[e.ID] = e
		}
		if m.Last {
			return theirs, nil
		}
	}
}

func (s *session) expectMessage(t string) (message, error) {
	frame, err := s.ch.recv()
	if err != nil {
		return message{}, err
	}
	m, err := parseControl(frame)
	if err != nil {
		return message{}, err
	}
	if m.T == "error" {
		return message{}, fromWire(m.Code)
	}
	if m.T != t {
		return message{}, errProtocol
	}
	return m, nil
}

func parseControl(frame []byte) (message, error) {
	var m message
	if len(frame) == 0 || frame[0] != frameControl || json.Unmarshal(frame[1:], &m) != nil {
		return message{}, errProtocol
	}
	return m, nil
}

// --- sending ---

func (s *session) sendAll(steps []step) error {
	for _, st := range steps {
		if err := s.sendStep(st); err != nil {
			return err
		}
	}
	s.out.control(message{T: "end"})
	s.mu.Lock()
	s.weEnded = true
	s.mu.Unlock()
	s.sayBye()
	return nil
}

// sayBye says goodbye once nothing is left to send or receive, and
// reports whether that's so. The sender and the receiver both call it:
// either can be the one that finishes last.
func (s *session) sayBye() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.saidBye && s.weEnded && s.theyDid && s.toSend == 0 && s.toGet == 0 {
		s.saidBye = true
		s.out.control(message{T: "bye"})
	}
	return s.saidBye
}

// got crosses a step off the list of what's still to come.
func (s *session) got(id string, k kind) {
	key := stepKey(id, k)
	if _, ok := s.expect[key]; !ok {
		return
	}
	delete(s.expect, key)
	s.mu.Lock()
	s.toGet--
	s.mu.Unlock()
}

func (s *session) sendStep(st step) error {
	switch st.kind {
	case kindMeeting:
		c, err := s.lib.readCore(st.id)
		if errors.Is(err, os.ErrNotExist) {
			return s.skip(st) // deleted since the lists were made
		}
		if err != nil {
			return err
		}
		sum := c.sum()
		s.mu.Lock()
		s.inFlight[st.id] = sum
		s.mu.Unlock()
		m := message{T: "item", ID: st.id, Kind: st.kind, Mod: c.mod, Sum: sum}
		var data []byte
		for _, name := range coreFiles {
			if b, ok := c.files[name]; ok {
				m.Files = append(m.Files, fileInfo{name, int64(len(b))})
				data = append(data, b...)
			}
		}
		s.out.control(m)
		return s.sendBytes(data)
	case kindAnalysis:
		data, err := os.ReadFile(s.lib.path(st.id, analysisFile))
		if errors.Is(err, os.ErrNotExist) {
			return s.skip(st)
		}
		if err != nil {
			return err
		}
		s.out.control(message{T: "item", ID: st.id, Kind: st.kind, Mod: s.mine[st.id].AnalysisMod,
			Files: []fileInfo{{analysisFile, int64(len(data))}}})
		return s.sendBytes(data)
	default:
		return s.sendAudio(st)
	}
}

func (s *session) sendAudio(st step) error {
	name := s.mine[st.id].Audio
	f, err := os.Open(s.lib.path(st.id, name))
	if errors.Is(err, os.ErrNotExist) {
		return s.skip(st)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	s.out.control(message{T: "item", ID: st.id, Kind: st.kind, Mod: info.ModTime().UnixMilli(),
		Files: []fileInfo{{name, info.Size()}}})
	for left := info.Size(); left > 0; {
		buf := make([]byte, 1+min(left, chunkSize))
		buf[0] = frameData
		if _, err := io.ReadFull(f, buf[1:]); err != nil {
			return err
		}
		if err := s.out.data(buf); err != nil {
			return err
		}
		left -= int64(len(buf) - 1)
	}
	return nil
}

func (s *session) skip(st step) error {
	s.out.control(message{T: "skip", ID: st.id, Kind: st.kind})
	s.mu.Lock()
	s.toSend--
	s.mu.Unlock()
	return nil
}

func (s *session) sendBytes(data []byte) error {
	for len(data) > 0 {
		n := min(len(data), chunkSize)
		if err := s.out.data(append([]byte{frameData}, data[:n]...)); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// --- receiving ---

// incoming is the item being received: text in memory, recordings
// straight to a temporary file.
type incoming struct {
	step  step
	msg   message
	left  int64
	buf   []byte
	audio *os.File
}

func (in *incoming) discard() {
	if in.audio != nil {
		_ = in.audio.Close()
		_ = os.Remove(in.audio.Name())
		in.audio = nil
	}
}

func (s *session) receiveAll() error {
	for {
		s.sayBye()
		frame, err := s.ch.recv()
		if err != nil {
			if s.sayBye() {
				return nil // all done; the other side just hung up first
			}
			return err
		}
		if len(frame) == 0 {
			return errProtocol
		}
		if frame[0] == frameData {
			if err := s.receiveData(frame[1:]); err != nil {
				return err
			}
			continue
		}
		m, err := parseControl(frame)
		if err != nil {
			return err
		}
		switch m.T {
		case "item":
			err = s.receiveItem(m)
		case "skip":
			s.got(m.ID, m.Kind)
		case "applied":
			s.applied(m)
		case "ack":
			s.out.acked(m.Bytes)
			s.advance(m.Bytes)
		case "end":
			s.mu.Lock()
			s.theyDid = true
			s.mu.Unlock()
		case "bye":
			// They have everything and we were told so, but our own
			// "end" may be a moment behind.
			s.mu.Lock()
			ok := s.theyDid && s.toSend == 0 && s.toGet == 0
			s.mu.Unlock()
			if !ok {
				return errProtocol
			}
			return nil
		case "error":
			return fromWire(m.Code)
		default:
			return errProtocol
		}
		if err != nil {
			return err
		}
	}
}

// applied: the other side stored something we sent.
func (s *session) applied(m message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toSend--
	if sum, ok := s.inFlight[m.ID]; ok && m.Kind == kindMeeting {
		s.state.Meetings[m.ID] = sum
		delete(s.inFlight, m.ID)
	}
	s.result.Sent = addID(s.result.Sent, m.ID)
}

func addID(ids []string, id string) []string {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

func (s *session) advance(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Files can have grown since the lists were made; never pass 100%.
	s.progress.DoneBytes = min(s.progress.DoneBytes+n, s.progress.TotalBytes)
	s.o.progress(s.progress)
}

func (s *session) receiveItem(m message) error {
	st, ok := s.expect[stepKey(m.ID, m.Kind)]
	if !ok || s.incoming != nil {
		return errProtocol
	}
	in := &incoming{step: st, msg: m}
	for _, f := range m.Files {
		valid := false
		switch m.Kind {
		case kindMeeting:
			valid = slices.Contains(coreFiles, f.Name)
		case kindAnalysis:
			valid = f.Name == analysisFile
		case kindAudio:
			valid = audioRE.MatchString(f.Name) && len(m.Files) == 1
		}
		if !valid || f.Size < 0 {
			return errProtocol
		}
		in.left += f.Size
	}
	if m.Kind != kindAudio && in.left > maxCoreSize {
		return errProtocol
	}
	if m.Kind == kindAudio {
		if err := os.MkdirAll(filepath.Join(s.lib.store.Root(), m.ID), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(s.lib.path(m.ID, ".incoming-recording"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		in.audio = f
	}
	s.incoming = in
	if in.left == 0 {
		return s.finishItem()
	}
	return nil
}

func (s *session) receiveData(b []byte) error {
	in := s.incoming
	if in == nil || len(b) == 0 || int64(len(b)) > in.left {
		return errProtocol
	}
	if in.audio != nil {
		if _, err := in.audio.Write(b); err != nil {
			return err
		}
	} else {
		in.buf = append(in.buf, b...)
	}
	in.left -= int64(len(b))
	s.unackedIn += int64(len(b))
	s.advance(int64(len(b)))
	if s.unackedIn >= ackEvery || in.left == 0 {
		s.out.control(message{T: "ack", Bytes: s.unackedIn})
		s.unackedIn = 0
	}
	if in.left == 0 {
		return s.finishItem()
	}
	return nil
}

// finishItem puts a complete item in place and tells the sender.
func (s *session) finishItem() error {
	in := s.incoming
	id := in.msg.ID
	switch in.msg.Kind {
	case kindMeeting:
		if err := s.finishMeeting(in); err != nil {
			return err
		}
	case kindAnalysis:
		if err := s.lib.write(id, analysisFile, in.buf, in.msg.Mod); err != nil {
			return err
		}
	case kindAudio:
		tmp := in.audio.Name()
		err := in.audio.Close()
		in.audio = nil
		if err == nil {
			err = s.lib.commit(tmp, s.lib.path(id, in.msg.Files[0].Name), in.msg.Mod)
		}
		if err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	s.incoming = nil
	s.got(id, in.msg.Kind)
	s.mu.Lock()
	s.result.Received = addID(s.result.Received, id)
	s.mu.Unlock()
	s.out.control(message{T: "applied", ID: id, Kind: in.msg.Kind})
	return nil
}

func (s *session) finishMeeting(in *incoming) error {
	id := in.msg.ID
	c := core{files: map[string][]byte{}, mod: in.msg.Mod}
	rest := in.buf
	for _, f := range in.msg.Files {
		c.files[f.Name], rest = rest[:f.Size], rest[f.Size:]
	}
	if c.sum() != in.msg.Sum {
		return errProtocol
	}
	keep := false
	if local, err := s.lib.readCore(id); err == nil && local.sum() != in.msg.Sum {
		// Also keep an edit made here while the sync was running.
		keep = in.step.keep || local.sum() != s.mine[id].Sum
	}
	if err := s.lib.applyCore(id, c, keep, in.step.dropAnalysis); err != nil {
		return err
	}
	s.mu.Lock()
	s.state.Meetings[id] = in.msg.Sum
	if keep {
		s.result.Conflicted = append(s.result.Conflicted, id)
	}
	s.mu.Unlock()
	return nil
}
