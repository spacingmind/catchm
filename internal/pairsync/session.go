package pairsync

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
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
	maxFileSize   = 1 << 40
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
	// Busy reports a meeting whose files are still being written (it's
	// being recorded or transcribed); it's left alone.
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

	// item, skip, applied, declined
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
	left      map[string]bool  // meetings whose new version didn't go in
	incoming  *incoming
	unackedIn int64

	mu       sync.Mutex        // guards what the sender and receiver both touch
	inFlight map[string]string // step key to the checksum sent
	toSend   int               // steps not yet applied by the peer
	toGet    int               // steps not yet received
	weEnded  bool              // everything we send is queued
	theyDid  bool              // everything they send has arrived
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
		left:     map[string]bool{},
		written:  make(chan struct{}),
	}
	s.lib.sweep()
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
		t, there := theirs[id]
		there = there && !t.Gone
		switch {
		case e.Gone && !there: // gone from both
			s.state.agree(id, kindMeeting, "")
			s.state.agree(id, kindAnalysis, "")
		case !e.Gone && there:
			if t.Sum == e.Sum {
				s.state.agree(id, kindMeeting, e.Sum)
			}
			if t.Analysis == e.Analysis {
				s.state.agree(id, kindAnalysis, e.Analysis)
			}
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
	mine, err := s.lib.entries(s.state)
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
				min(e.Size, e.AnalysisSize, e.AudioSize) < 0 || max(e.Size, e.AnalysisSize, e.AudioSize) > maxFileSize {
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
	skipped := map[string]bool{}
	for _, st := range steps {
		// Recording or transcribing may have begun, and the meeting may
		// have been deleted, since the lists were made.
		if skipped[st.id] || s.lib.isBusy(st.id) || !s.lib.exists(st.id) {
			skipped[st.id] = true
			s.skip(st)
			continue
		}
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
		var c core
		err := s.lib.store.Exclusive(func() (err error) { c, err = s.lib.readCore(st.id); return err })
		if errors.Is(err, os.ErrNotExist) {
			s.skip(st)
			return nil
		}
		if err != nil {
			return err
		}
		m := message{T: "item", ID: st.id, Kind: st.kind, Mod: c.mod, Sum: c.sum()}
		s.sending(st, m.Sum)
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
		data, sum, err := s.lib.readAnalysis(st.id)
		if err != nil {
			return err
		}
		if st.drop != (sum == "") { // made or removed since the lists
			s.skip(st)
			return nil
		}
		m := message{T: "item", ID: st.id, Kind: st.kind, Mod: s.mine[st.id].AnalysisMod, Sum: sum}
		if !st.drop {
			m.Files = []fileInfo{{analysisFile, int64(len(data))}}
		}
		s.sending(st, sum)
		s.out.control(m)
		return s.sendBytes(data)
	default:
		return s.sendAudio(st)
	}
}

func (s *session) sendAudio(st step) error {
	name := s.mine[st.id].Audio
	f, err := os.Open(s.lib.path(st.id, name))
	if errors.Is(err, os.ErrNotExist) {
		s.skip(st)
		return nil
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

// sending remembers what was sent, to agree on once it's applied.
func (s *session) sending(st step, sum string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight[stepKey(st.id, st.kind)] = sum
}

func (s *session) skip(st step) {
	s.out.control(message{T: "skip", ID: st.id, Kind: st.kind})
	s.mu.Lock()
	s.toSend--
	s.mu.Unlock()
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
			if m.Kind == kindMeeting {
				s.left[m.ID] = true
			}
		case msgApplied, msgDeclined:
			s.answered(m)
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

// The receiver's answer to an item: it's in place, or it was left out
// because that meeting is being recorded or was deleted in the meantime.
const (
	msgApplied  = "applied"
	msgDeclined = "declined"
)

func (s *session) answered(m message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toSend--
	key := stepKey(m.ID, m.Kind)
	sum, tracked := s.inFlight[key]
	delete(s.inFlight, key)
	if m.T == msgDeclined {
		return
	}
	if tracked {
		s.state.agree(m.ID, m.Kind, sum)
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
	// Only a meeting has more than one file, and only an analysis that's
	// to be removed has none.
	if n := len(m.Files); m.Kind != kindMeeting && n != 1 && !(st.drop && n == 0) || st.drop && n != 0 {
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
			valid = audioRE.MatchString(f.Name)
		}
		limit := int64(maxCoreSize)
		if m.Kind == kindAudio {
			limit = maxFileSize
		}
		if !valid || f.Size < 0 || f.Size > limit-in.left {
			return errProtocol
		}
		in.left += f.Size
	}
	if m.Kind == kindAudio {
		f, err := os.OpenFile(s.lib.tmp(m.ID, "recording"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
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
	id, k := in.msg.ID, in.msg.Kind
	var answer string
	// Nothing else may edit or delete the meeting while it's replaced.
	err := s.lib.store.Exclusive(func() (err error) {
		switch {
		case s.lib.isBusy(id):
			answer = msgDeclined
		case k == kindMeeting:
			answer, err = s.finishMeeting(in)
		case s.left[id] || !s.lib.exists(id):
			answer = msgDeclined
		case k == kindAnalysis:
			answer, err = msgApplied, s.finishAnalysis(in)
		default:
			answer, err = msgApplied, s.finishAudio(in)
		}
		return err
	})
	if err != nil {
		return err
	}
	in.discard()
	s.incoming = nil
	s.got(id, k)
	if k == kindMeeting && answer == msgDeclined {
		s.left[id] = true
	}
	if answer == msgApplied && s.lib.exists(id) {
		s.mu.Lock()
		s.result.Received = addID(s.result.Received, id)
		s.mu.Unlock()
	}
	s.out.control(message{T: answer, ID: id, Kind: k})
	return nil
}

func (s *session) finishMeeting(in *incoming) (answer string, err error) {
	id := in.msg.ID
	c := core{files: map[string][]byte{}, mod: in.msg.Mod}
	rest := in.buf
	for _, f := range in.msg.Files {
		c.files[f.Name], rest = rest[:f.Size], rest[f.Size:]
	}
	if c.sum() != in.msg.Sum {
		return "", errProtocol
	}
	before, listed := s.mine[id]
	if listed && !before.Gone && !s.lib.exists(id) {
		// Deleted here while the sync was running. Both sides remember
		// this version, so the next sync knows that too.
		s.agree(id, kindMeeting, in.msg.Sum, false)
		return msgApplied, nil
	}
	keep := false
	if local, err := s.lib.readCore(id); err == nil && local.sum() != in.msg.Sum {
		// Also keep an edit made here while the sync was running.
		keep = in.step.keep || local.sum() != before.Sum
	}
	if err := s.lib.applyCore(id, c, keep); err != nil {
		return "", err
	}
	s.agree(id, kindMeeting, in.msg.Sum, keep)
	return msgApplied, nil
}

func (s *session) finishAnalysis(in *incoming) error {
	id, sum := in.msg.ID, ""
	if !in.step.drop {
		sum = checksum(in.buf)
	}
	_, local, err := s.lib.readAnalysis(id)
	if err != nil {
		return err
	}
	keep := local != "" && local != sum && (in.step.keep || local != s.mine[id].Analysis)
	if keep {
		if err := s.lib.keepCopy(id, analysisFile); err != nil {
			return err
		}
	}
	if in.step.drop {
		err = removeIfExists(s.lib.path(id, analysisFile))
	} else {
		err = s.lib.write(id, analysisFile, in.buf, in.msg.Mod)
	}
	if err != nil {
		return err
	}
	s.agree(id, kindAnalysis, sum, keep)
	return nil
}

func (s *session) finishAudio(in *incoming) error {
	tmp := in.audio.Name()
	if err := in.audio.Close(); err != nil {
		return err
	}
	if err := s.lib.commit(tmp, s.lib.path(in.msg.ID, in.msg.Files[0].Name), in.msg.Mod); err != nil {
		return err
	}
	in.audio = nil
	return nil
}

// agree records that both computers have this version; kept says a copy
// of the one it replaced was saved.
func (s *session) agree(id string, k kind, sum string, kept bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.agree(id, k, sum)
	if kept {
		s.result.Conflicted = addID(s.result.Conflicted, id)
	}
}
