package scannerapp

// hub.go — the hint sockets of one arena-api process (spec 69 section 5.3,
// MA-16). A socket only says "ask the changes of this date": the data always
// comes from GET .../changes by cursor, so a lost or doubled hint spoils
// nothing, and a hint carries the date id and nothing else.
//
// Fan-out between processes is Postgres LISTEN/NOTIFY on the channel
// "scanner_app" (migration 0232): the journal triggers of 0231 notify, and
// Postgres delivers a notification only after the writing transaction
// committed, whatever code path wrote it. The Hub opens ONE connection of its
// own (outside the pool) the first time a socket registers, and keeps it
// until Close; after a lost connection it reconnects and asks every socket
// to re-check and every date to be fetched again (a notification sent while
// it was away is lost).
//
// Everything a socket hears is decided here, under one lock:
//   - bySession: a socket is listed for a date only while its device sees the
//     date (SetSessions, called by the socket after it read its device);
//   - per date at most one hint per Debounce: the first goes at once, the
//     rest of the window is folded into one hint at its end;
//   - per device at most MaxPerDevice sockets: a new one closes the oldest
//     (a phone that reconnects before its old socket timed out).

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// NotifyChannel is the Postgres channel of the hints (migration 0232).
const NotifyChannel = "scanner_app"

// Defaults of a Hub.
const (
	DefaultHintDebounce     = 500 * time.Millisecond
	DefaultSocketsPerDevice = 3
	// listenerReadyWait bounds how long a first socket waits for the
	// LISTEN connection; past it the socket opens anyway.
	listenerReadyWait  = 5 * time.Second
	listenerBackoffMax = 30 * time.Second
)

// CloseReason says why the hub closes a socket.
type CloseReason string

const (
	// CloseReplaced: the device opened more than MaxPerDevice sockets and
	// this was the oldest.
	CloseReplaced CloseReason = "replaced"
	// CloseShutdown: the process is stopping.
	CloseShutdown CloseReason = "shutdown"
)

// HubOptions configure a Hub.
type HubOptions struct {
	// Connect opens the LISTEN connection; nil runs the hub without fan-out
	// (unit tests feed Dispatch directly).
	Connect func(ctx context.Context) (*pgx.Conn, error)
	// Debounce is the shortest gap between two hints of one date.
	Debounce time.Duration
	// MaxPerDevice caps the sockets of one device.
	MaxPerDevice int
	Logger       *slog.Logger
}

// SocketEvents is what a socket has to do, taken at once by Take.
type SocketEvents struct {
	// Recheck: read the device and its dates again (do it before sending
	// Sessions, and send only the dates still subscribed).
	Recheck bool
	// Sessions are the dates to hint, in arrival order, each once.
	Sessions []uuid.UUID
	// Close is set when the hub closed the socket.
	Close CloseReason
}

// Socket is one open hint socket as the hub sees it.
type Socket struct {
	DeviceID uuid.UUID
	OrgID    uuid.UUID
	PassID   *uuid.UUID

	wake chan struct{}

	mu         sync.Mutex
	pending    []uuid.UUID
	pendingSet map[uuid.UUID]struct{}
	recheck    bool
	closed     CloseReason

	// sessions is guarded by Hub.mu.
	sessions map[uuid.UUID]struct{}
}

// Wake is signalled whenever Take has something new.
func (s *Socket) Wake() <-chan struct{} { return s.wake }

// Take returns and clears what the socket has to do.
func (s *Socket) Take() SocketEvents {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev := SocketEvents{Recheck: s.recheck, Sessions: s.pending, Close: s.closed}
	s.pending, s.pendingSet, s.recheck = nil, map[uuid.UUID]struct{}{}, false
	return ev
}

func (s *Socket) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Socket) push(id uuid.UUID) {
	s.mu.Lock()
	if _, dup := s.pendingSet[id]; !dup && s.closed == "" {
		s.pendingSet[id] = struct{}{}
		s.pending = append(s.pending, id)
	}
	s.mu.Unlock()
	s.signal()
}

func (s *Socket) askRecheck() {
	s.mu.Lock()
	s.recheck = true
	s.mu.Unlock()
	s.signal()
}

func (s *Socket) close(reason CloseReason) {
	s.mu.Lock()
	if s.closed == "" {
		s.closed = reason
	}
	s.mu.Unlock()
	s.signal()
}

type debounceState struct {
	last  time.Time
	timer *time.Timer
}

// Hub holds the hint sockets of one process.
type Hub struct {
	opts HubOptions
	log  *slog.Logger

	// ctx and cancel are set by the first Register (startOnce) and end
	// with Close.
	ctx    context.Context
	cancel context.CancelFunc

	startOnce sync.Once
	readyOnce sync.Once
	ready     chan struct{}
	done      chan struct{}

	mu        sync.Mutex
	closed    bool
	bySession map[uuid.UUID]map[*Socket]struct{}
	byDevice  map[uuid.UUID][]*Socket
	byPass    map[uuid.UUID]map[*Socket]struct{}
	all       map[*Socket]struct{}
	deb       map[uuid.UUID]*debounceState
}

// NewHub makes a hub. It opens nothing until the first socket registers.
func NewHub(o HubOptions) *Hub {
	if o.Debounce <= 0 {
		o.Debounce = DefaultHintDebounce
	}
	if o.MaxPerDevice <= 0 {
		o.MaxPerDevice = DefaultSocketsPerDevice
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Hub{
		opts: o, log: log,
		ready: make(chan struct{}), done: make(chan struct{}),
		bySession: map[uuid.UUID]map[*Socket]struct{}{},
		byDevice:  map[uuid.UUID][]*Socket{},
		byPass:    map[uuid.UUID]map[*Socket]struct{}{},
		all:       map[*Socket]struct{}{},
		deb:       map[uuid.UUID]*debounceState{},
	}
}

// ErrHubClosed: the hub is closed (the process is stopping).
var ErrHubClosed = errors.New("scannerapp: hint hub closed")

// Register adds a socket of d, listening to no date yet (SetSessions). The
// oldest socket of the device is closed when it already has MaxPerDevice. The
// first call starts the LISTEN connection and waits for it a few seconds.
func (h *Hub) Register(ctx context.Context, d Device) (*Socket, error) {
	h.startOnce.Do(func() {
		// The listener lives until Close, not until this request ends.
		h.ctx, h.cancel = context.WithCancel(context.WithoutCancel(ctx))
		if h.opts.Connect == nil {
			h.readyOnce.Do(func() { close(h.ready) })
			close(h.done)
			return
		}
		go h.listen()
	})
	t := time.NewTimer(listenerReadyWait)
	select {
	case <-h.ready:
	case <-t.C:
		h.log.Warn("scannerapp: hint listener not ready, the socket opens without it")
	case <-ctx.Done():
	}
	t.Stop()

	s := &Socket{
		DeviceID: d.ID, OrgID: d.OrgID, PassID: devicePass(d),
		wake: make(chan struct{}, 1), pendingSet: map[uuid.UUID]struct{}{},
		sessions: map[uuid.UUID]struct{}{},
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrHubClosed
	}
	list := h.byDevice[d.ID]
	for len(list) >= h.opts.MaxPerDevice {
		oldest := list[0]
		h.removeLocked(oldest)
		oldest.close(CloseReplaced)
		list = h.byDevice[d.ID]
	}
	h.byDevice[d.ID] = append(h.byDevice[d.ID], s)
	if s.PassID != nil {
		m := h.byPass[*s.PassID]
		if m == nil {
			m = map[*Socket]struct{}{}
			h.byPass[*s.PassID] = m
		}
		m[s] = struct{}{}
	}
	h.all[s] = struct{}{}
	return s, nil
}

// Unregister removes a socket; safe to call twice.
func (h *Hub) Unregister(s *Socket) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeLocked(s)
}

func (h *Hub) removeLocked(s *Socket) {
	if _, ok := h.all[s]; !ok {
		return
	}
	delete(h.all, s)
	for id := range s.sessions {
		h.unsubscribeLocked(s, id)
	}
	list := h.byDevice[s.DeviceID]
	for i, x := range list {
		if x == s {
			list = append(list[:i:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(h.byDevice, s.DeviceID)
	} else {
		h.byDevice[s.DeviceID] = list
	}
	if s.PassID != nil {
		if m := h.byPass[*s.PassID]; m != nil {
			delete(m, s)
			if len(m) == 0 {
				delete(h.byPass, *s.PassID)
			}
		}
	}
}

func (h *Hub) unsubscribeLocked(s *Socket, id uuid.UUID) {
	delete(s.sessions, id)
	m := h.bySession[id]
	if m == nil {
		return
	}
	delete(m, s)
	if len(m) == 0 {
		delete(h.bySession, id)
		if d := h.deb[id]; d != nil {
			if d.timer != nil {
				d.timer.Stop()
			}
			delete(h.deb, id)
		}
	}
}

// SetSessions makes the socket listen to exactly the dates ids.
func (h *Hub) SetSessions(s *Socket, ids []uuid.UUID) {
	want := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		want[id] = struct{}{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.all[s]; !ok {
		return
	}
	for id := range s.sessions {
		if _, keep := want[id]; !keep {
			h.unsubscribeLocked(s, id)
		}
	}
	for id := range want {
		if _, has := s.sessions[id]; has {
			continue
		}
		s.sessions[id] = struct{}{}
		m := h.bySession[id]
		if m == nil {
			m = map[*Socket]struct{}{}
			h.bySession[id] = m
		}
		m[s] = struct{}{}
	}
}

// Subscribed reports whether the socket listens to the date now.
func (h *Hub) Subscribed(s *Socket, id uuid.UUID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := s.sessions[id]
	return ok
}

// SessionChanged hints the date to its sockets, at most once per Debounce.
func (h *Hub) SessionChanged(id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.bySession[id]) == 0 {
		return
	}
	d := h.deb[id]
	if d == nil {
		d = &debounceState{}
		h.deb[id] = d
	}
	if d.timer != nil {
		return // a hint at the end of the window is already due
	}
	now := time.Now()
	if wait := d.last.Add(h.opts.Debounce).Sub(now); wait > 0 {
		d.timer = time.AfterFunc(wait, func() { h.fire(id, d) })
		return
	}
	d.last = now
	h.deliverLocked(id)
}

func (h *Hub) fire(id uuid.UUID, d *debounceState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.deb[id] != d {
		return // the date lost its last socket meanwhile
	}
	d.timer = nil
	d.last = time.Now()
	h.deliverLocked(id)
}

func (h *Hub) deliverLocked(id uuid.UUID) {
	for s := range h.bySession[id] {
		s.push(id)
	}
}

// DeviceChanged asks the sockets of the device to re-check it.
func (h *Hub) DeviceChanged(id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.byDevice[id] {
		s.askRecheck()
	}
}

// PassChanged asks the sockets of the pass's devices to re-check.
func (h *Hub) PassChanged(id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.byPass[id] {
		s.askRecheck()
	}
}

// Resync asks every socket to re-check and to fetch every date it listens
// to: notifications may have been lost.
func (h *Hub) Resync() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.all {
		for id := range s.sessions {
			s.push(id)
		}
		s.askRecheck()
	}
}

// Dispatch routes one notification payload ("s:<uuid>", "d:<uuid>",
// "p:<uuid>"); anything else is ignored.
func (h *Hub) Dispatch(payload string) {
	kind, rest, ok := strings.Cut(payload, ":")
	if !ok {
		return
	}
	id, err := uuid.Parse(rest)
	if err != nil {
		return
	}
	switch kind {
	case "s":
		h.SessionChanged(id)
	case "d":
		h.DeviceChanged(id)
	case "p":
		h.PassChanged(id)
	}
}

// Sockets is the number of open sockets (tests, metrics).
func (h *Hub) Sockets() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.all)
}

// Close stops the listener and closes every socket with CloseShutdown.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	for s := range h.all {
		h.removeLocked(s)
		s.close(CloseShutdown)
	}
	for id, d := range h.deb {
		if d.timer != nil {
			d.timer.Stop()
		}
		delete(h.deb, id)
	}
	h.mu.Unlock()
	// A hub that never started has no listener to wait for. After Do,
	// h.cancel is set exactly when the hub started.
	h.startOnce.Do(func() { close(h.done) })
	if h.cancel != nil {
		h.cancel()
	}
	h.readyOnce.Do(func() { close(h.ready) })
	select {
	case <-h.done:
	case <-time.After(listenerReadyWait):
		h.log.Warn("scannerapp: hint listener did not stop in time")
	}
}

// listen keeps one LISTEN connection until the hub closes.
func (h *Hub) listen() {
	defer close(h.done)
	backoff := time.Second
	first := true
	for h.ctx.Err() == nil {
		err := h.listenOnce(first)
		if h.ctx.Err() != nil {
			return
		}
		if first {
			// The first socket must not wait for a database that is down.
			h.readyOnce.Do(func() { close(h.ready) })
		}
		first = false
		h.log.Warn("scannerapp: hint listener lost its connection", "error", errText(err), "retry_in", backoff.String())
		select {
		case <-time.After(backoff):
		case <-h.ctx.Done():
			return
		}
		backoff *= 2
		if backoff > listenerBackoffMax {
			backoff = listenerBackoffMax
		}
	}
}

func (h *Hub) listenOnce(first bool) error {
	conn, err := h.opts.Connect(h.ctx)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(h.ctx), 2*time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	}()
	if _, err := conn.Exec(h.ctx, "LISTEN "+NotifyChannel); err != nil {
		return err
	}
	h.readyOnce.Do(func() { close(h.ready) })
	if !first {
		h.log.Info("scannerapp: hint listener reconnected")
		h.Resync()
	}
	for {
		n, err := conn.WaitForNotification(h.ctx)
		if err != nil {
			return err
		}
		h.Dispatch(n.Payload)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
