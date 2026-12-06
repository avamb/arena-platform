package scannerapp

// hub.go — the hint sockets of one arena-api process (spec 69 section 5.3,
// MA-16). A socket only says "ask the changes of this date": the data always
// comes from GET .../changes by cursor, so a doubled hint spoils nothing, and
// a hint carries the date id and nothing else.
//
// Where the hints come from. Two sources, both started by the first socket of
// the process and stopped by Close:
//
//   - The JOURNAL POLLER (dates). While the process has sockets it reads, about
//     once a second, the dates of the change journal (0230) whose rows were
//     written by transactions that ENDED since its previous read, in one
//     indexed query (PollScannerCopyJournalSessions). Nothing is added to the
//     sales and scan commit path: no NOTIFY there.
//
//     Why no row is skipped although ids and xids commit out of order: the
//     poller keeps bound = pg_snapshot_xmin of its previous read and reads the
//     rows with bound <= xid < xmin of the current read. Every transaction
//     with xid below the current xmin has ended, so its rows are all visible
//     now and no new row with such an xid can ever appear. A transaction that
//     was still running at the previous read had xid >= the previous xmin
//     (= bound), so when it ends its rows fall into a later range. Each row is
//     therefore read exactly once per process, whatever order transactions
//     commit in: a row with a LOWER id or xid that commits LATER is read by
//     the first poll after its commit (TestHub_LateCommittedLowerXidIsHinted).
//     The price is the one of the change route itself (spec 69 D.2): an open
//     transaction anywhere in the cluster delays the hint, never loses it, and
//     the phone could not fetch the row earlier anyway. The debounce below
//     folds the hints of one date that several polls bring.
//
//     The first bound is taken when the first socket registers (before the
//     upgrade answers), so a change the phone's first changes request cannot
//     see yet is always hinted later. With no socket the poller stops reading
//     and forgets its bound.
//
//   - LISTEN on the channel "scanner_app" (rare writes only, 0231): d:<device>,
//     p:<pass>, u:<person> ask the sockets concerned to re-read their device
//     and dates. ONE connection per process, outside the pool, optionally to a
//     direct DSN (a transaction-mode pooler breaks LISTEN). It pings the
//     server after 30 s of silence and reconnects with a backoff that restarts
//     at 1 s after every successful connect; after a reconnect every socket is
//     asked to re-check (spread evenly over ResyncSpread), because a
//     notification sent meanwhile is lost. The socket's own 15 s re-check is
//     the floor either way.
//
// Everything a socket hears is decided here, under one lock:
//   - bySession: a socket is listed for a date only while its device sees the
//     date (SetSessions, called by the socket after it read its device); a
//     date it leaves is also dropped from its pending hints;
//   - per date at most one hint per Debounce: the first goes at once, the
//     rest of the window is folded into one hint at its end;
//   - per device at most MaxPerDevice sockets IN THIS PROCESS: a new one
//     closes the oldest (a phone that reconnects before its old socket timed
//     out). There is no cross-process cap: the per-device ticket limit and the
//     per-address connect limit bound the rest.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// NotifyChannel is the Postgres channel of the rare-write notifications
// (migration 0231).
const NotifyChannel = "scanner_app"

// Defaults of a Hub.
const (
	DefaultHintDebounce     = 500 * time.Millisecond
	DefaultSocketsPerDevice = 3
	DefaultPollEvery        = time.Second
	DefaultResyncSpread     = 5 * time.Second
	// listenerReadyWait bounds how long a first socket waits for the
	// LISTEN connection; past it the socket opens anyway.
	listenerReadyWait  = 5 * time.Second
	listenerBackoffMax = 30 * time.Second
	// listenerIdleCheck: after this much silence the listener pings the
	// server, so a dead connection is noticed.
	listenerIdleCheck = 30 * time.Second
	listenerPingWait  = 5 * time.Second
	pollQueryWait     = 10 * time.Second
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
	// Connect opens the LISTEN connection; nil runs the hub without it
	// (unit tests feed Dispatch directly).
	Connect func(ctx context.Context) (*pgx.Conn, error)
	// Journal is where the poller reads the change journal; nil runs the
	// hub without it (unit tests call SessionChanged directly).
	Journal gen.DBTX
	// PollEvery is the period of the journal poller.
	PollEvery time.Duration
	// Debounce is the shortest gap between two hints of one date.
	Debounce time.Duration
	// MaxPerDevice caps the sockets of one device in this process.
	MaxPerDevice int
	// ResyncSpread is the window over which the re-checks after a lost
	// LISTEN connection are spread.
	ResyncSpread time.Duration
	Logger       *slog.Logger
}

// SocketEvents is what a socket has to do, taken at once by Take.
type SocketEvents struct {
	// Recheck: read the device and its dates again (do it before sending
	// Sessions).
	Recheck bool
	// Sessions are the dates to hint, in arrival order, each once. Check
	// Hub.Subscribed for each right before sending it.
	Sessions []uuid.UUID
	// Close is set when the hub closed the socket.
	Close CloseReason
}

// Socket is one open hint socket as the hub sees it.
type Socket struct {
	DeviceID uuid.UUID
	OrgID    uuid.UUID
	PassID   *uuid.UUID
	UserID   *uuid.UUID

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

// drop removes a pending hint of the date (the socket left it).
func (s *Socket) drop(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pendingSet[id]; !ok {
		return
	}
	delete(s.pendingSet, id)
	for i, x := range s.pending {
		if x == id {
			s.pending = append(s.pending[:i:i], s.pending[i+1:]...)
			break
		}
	}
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
	workers   sync.WaitGroup

	// pollMu guards bound, the poller's xmin of its previous read (nil:
	// none, the poller is idle).
	pollMu sync.Mutex
	bound  *int64

	mu        sync.Mutex
	closed    bool
	bySession map[uuid.UUID]map[*Socket]struct{}
	byDevice  map[uuid.UUID][]*Socket
	byPass    map[uuid.UUID]map[*Socket]struct{}
	byUser    map[uuid.UUID]map[*Socket]struct{}
	all       map[*Socket]struct{}
	deb       map[uuid.UUID]*debounceState
}

// NewHub makes a hub. It opens and reads nothing until the first socket
// registers.
func NewHub(o HubOptions) *Hub {
	if o.Debounce <= 0 {
		o.Debounce = DefaultHintDebounce
	}
	if o.MaxPerDevice <= 0 {
		o.MaxPerDevice = DefaultSocketsPerDevice
	}
	if o.PollEvery <= 0 {
		o.PollEvery = DefaultPollEvery
	}
	if o.ResyncSpread <= 0 {
		o.ResyncSpread = DefaultResyncSpread
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Hub{
		opts: o, log: log,
		ready:     make(chan struct{}),
		bySession: map[uuid.UUID]map[*Socket]struct{}{},
		byDevice:  map[uuid.UUID][]*Socket{},
		byPass:    map[uuid.UUID]map[*Socket]struct{}{},
		byUser:    map[uuid.UUID]map[*Socket]struct{}{},
		all:       map[*Socket]struct{}{},
		deb:       map[uuid.UUID]*debounceState{},
	}
}

// ErrHubClosed: the hub is closed (the process is stopping).
var ErrHubClosed = errors.New("scannerapp: hint hub closed")

// Register adds a socket of d, listening to no date yet (SetSessions). The
// oldest socket of the device is closed when it already has MaxPerDevice. The
// first call starts the listener and the poller and waits for the listener a
// few seconds; when the poller is idle its first bound is taken here, before
// the upgrade answers.
func (h *Hub) Register(ctx context.Context, d Device) (*Socket, error) {
	h.startOnce.Do(func() {
		// The workers live until Close, not until this request ends.
		h.ctx, h.cancel = context.WithCancel(context.WithoutCancel(ctx))
		if h.opts.Connect != nil {
			h.workers.Add(1)
			go h.listen()
		} else {
			h.readyOnce.Do(func() { close(h.ready) })
		}
		if h.opts.Journal != nil {
			h.workers.Add(1)
			go h.poll()
		}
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
	if d.Kind == KindOrganizer && d.UserID != nil {
		u := *d.UserID
		s.UserID = &u
	}
	if err := h.add(s); err != nil {
		return nil, err
	}
	h.ensureBound(ctx)
	return s, nil
}

func (h *Hub) add(s *Socket) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrHubClosed
	}
	for len(h.byDevice[s.DeviceID]) >= h.opts.MaxPerDevice {
		oldest := h.byDevice[s.DeviceID][0]
		h.removeLocked(oldest)
		oldest.close(CloseReplaced)
	}
	h.byDevice[s.DeviceID] = append(h.byDevice[s.DeviceID], s)
	if s.PassID != nil {
		addTo(h.byPass, *s.PassID, s)
	}
	if s.UserID != nil {
		addTo(h.byUser, *s.UserID, s)
	}
	h.all[s] = struct{}{}
	return nil
}

func addTo(m map[uuid.UUID]map[*Socket]struct{}, key uuid.UUID, s *Socket) {
	set := m[key]
	if set == nil {
		set = map[*Socket]struct{}{}
		m[key] = set
	}
	set[s] = struct{}{}
}

func removeFrom(m map[uuid.UUID]map[*Socket]struct{}, key uuid.UUID, s *Socket) {
	if set := m[key]; set != nil {
		delete(set, s)
		if len(set) == 0 {
			delete(m, key)
		}
	}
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
		removeFrom(h.byPass, *s.PassID, s)
	}
	if s.UserID != nil {
		removeFrom(h.byUser, *s.UserID, s)
	}
}

func (h *Hub) unsubscribeLocked(s *Socket, id uuid.UUID) {
	delete(s.sessions, id)
	s.drop(id)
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
		addTo(h.bySession, id, s)
	}
}

// Subscribed reports whether the socket listens to the date now. The socket
// asks it right before every send.
func (h *Hub) Subscribed(s *Socket, id uuid.UUID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.all[s]; !ok {
		return false
	}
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

// UserChanged asks the sockets of the person's organizer devices to
// re-check (a membership changed).
func (h *Hub) UserChanged(id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.byUser[id] {
		s.askRecheck()
	}
}

// Resync asks every socket to re-check, spread evenly over ResyncSpread in
// the (random) iteration order of the map, so a reconnect does not send
// every socket to the database at once. It hints no date: the dates come from
// the poller, which loses nothing.
func (h *Hub) Resync() {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := len(h.all)
	i := 0
	for s := range h.all {
		delay := h.opts.ResyncSpread * time.Duration(i) / time.Duration(n)
		time.AfterFunc(delay, s.askRecheck)
		i++
	}
}

// Dispatch routes one notification payload ("s:<uuid>", "d:<uuid>",
// "p:<uuid>", "u:<uuid>"); anything else is ignored.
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
	case "u":
		h.UserChanged(id)
	}
}

// Sockets is the number of open sockets (tests, metrics).
func (h *Hub) Sockets() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.all)
}

// Close stops the listener and the poller and closes every socket with
// CloseShutdown.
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
	// A hub that never started has nothing to stop. After Do, h.cancel is
	// set exactly when the hub started.
	h.startOnce.Do(func() {})
	if h.cancel != nil {
		h.cancel()
	}
	h.readyOnce.Do(func() { close(h.ready) })
	done := make(chan struct{})
	go func() { h.workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(listenerReadyWait):
		h.log.Warn("scannerapp: hint workers did not stop in time")
	}
}

// ── the journal poller ──────────────────────────────────────────────────────

// ensureBound takes the poller's first bound when it has none. Called after
// the socket was added, so the poller cannot forget it again before the
// socket is gone.
func (h *Hub) ensureBound(ctx context.Context) {
	if h.opts.Journal == nil {
		return
	}
	h.pollMu.Lock()
	defer h.pollMu.Unlock()
	if h.bound != nil {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, pollQueryWait)
	defer cancel()
	b, _, err := gen.New(h.opts.Journal).PollScannerCopyJournalSessions(qctx, nil)
	if err != nil {
		h.log.Warn("scannerapp: hint poller bound failed, taken at the next poll", "error", err.Error())
		return
	}
	h.bound = &b
}

func (h *Hub) poll() {
	defer h.workers.Done()
	t := time.NewTicker(h.opts.PollEvery)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-t.C:
		}
		ids, err := h.pollOnce()
		switch {
		case err != nil && h.ctx.Err() != nil:
			return
		case err != nil:
			if !failing {
				h.log.Warn("scannerapp: hint poller read failed, retrying", "error", err.Error())
			}
			failing = true
			continue
		case failing:
			h.log.Info("scannerapp: hint poller recovered")
			failing = false
		}
		for _, id := range ids {
			h.SessionChanged(id)
		}
	}
}

// pollOnce reads the dates changed since the previous read; with no socket
// it reads nothing and forgets the bound.
func (h *Hub) pollOnce() ([]uuid.UUID, error) {
	h.pollMu.Lock()
	defer h.pollMu.Unlock()
	if h.Sockets() == 0 {
		h.bound = nil
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(h.ctx, pollQueryWait)
	defer cancel()
	b, ids, err := gen.New(h.opts.Journal).PollScannerCopyJournalSessions(ctx, h.bound)
	if err != nil {
		return nil, err // the bound stays: the next read covers this one
	}
	h.bound = &b
	return ids, nil
}

// ── the LISTEN connection ───────────────────────────────────────────────────

// listen keeps one LISTEN connection until the hub closes.
func (h *Hub) listen() {
	defer h.workers.Done()
	backoff := time.Second
	everConnected := false
	for h.ctx.Err() == nil {
		connected, err := h.listenOnce(everConnected)
		if h.ctx.Err() != nil {
			return
		}
		// The first socket must not wait for a database that is down.
		h.readyOnce.Do(func() { close(h.ready) })
		if connected {
			everConnected = true
			backoff = time.Second
		}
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

// listenOnce runs one connection; connected reports that LISTEN succeeded.
func (h *Hub) listenOnce(reconnect bool) (connected bool, err error) {
	conn, err := h.opts.Connect(h.ctx)
	if err != nil {
		return false, err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(h.ctx), 2*time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	}()
	if _, err := conn.Exec(h.ctx, "LISTEN "+NotifyChannel); err != nil {
		return false, err
	}
	h.readyOnce.Do(func() { close(h.ready) })
	if reconnect {
		h.log.Info("scannerapp: hint listener reconnected")
		h.Resync()
	}
	for {
		wctx, cancel := context.WithTimeout(h.ctx, listenerIdleCheck)
		n, err := conn.WaitForNotification(wctx)
		idle := wctx.Err() != nil && h.ctx.Err() == nil
		cancel()
		if err == nil {
			h.Dispatch(n.Payload)
			continue
		}
		if !idle {
			return true, err
		}
		// Silence: make sure the server is still there.
		pctx, pcancel := context.WithTimeout(h.ctx, listenerPingWait)
		perr := conn.Ping(pctx)
		pcancel()
		if perr != nil {
			return true, perr
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
