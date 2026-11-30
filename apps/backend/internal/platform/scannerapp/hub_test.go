package scannerapp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func hubDevice(org uuid.UUID, pass *uuid.UUID) Device {
	d := Device{ID: uuid.New(), OrgID: org, Kind: KindOrganizer}
	if pass != nil {
		d.Kind, d.PassID = KindPass, pass
	}
	return d
}

func register(t *testing.T, h *Hub, d Device, sessions ...uuid.UUID) *Socket {
	t.Helper()
	s, err := h.Register(context.Background(), d)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	h.SetSessions(s, sessions)
	return s
}

// waitEvents waits up to d for the socket to be woken and returns what it
// took; an empty SocketEvents when nothing came.
func waitEvents(s *Socket, d time.Duration) SocketEvents {
	select {
	case <-s.Wake():
		return s.Take()
	case <-time.After(d):
		return SocketEvents{}
	}
}

func TestHub_HintGoesOnlyToSocketsOfTheDate(t *testing.T) {
	h := NewHub(HubOptions{Debounce: 20 * time.Millisecond})
	defer h.Close()
	date, other := uuid.New(), uuid.New()
	a := register(t, h, hubDevice(uuid.New(), nil), date)
	b := register(t, h, hubDevice(uuid.New(), nil), other)

	h.SessionChanged(date)
	ev := waitEvents(a, time.Second)
	if len(ev.Sessions) != 1 || ev.Sessions[0] != date {
		t.Fatalf("socket of the date got %+v, want one hint of %s", ev, date)
	}
	if ev := waitEvents(b, 100*time.Millisecond); len(ev.Sessions) != 0 {
		t.Fatalf("socket of another date got %+v", ev)
	}
}

func TestHub_DebounceFoldsABurstIntoTwoHints(t *testing.T) {
	const gap = 150 * time.Millisecond
	h := NewHub(HubOptions{Debounce: gap})
	defer h.Close()
	date := uuid.New()
	s := register(t, h, hubDevice(uuid.New(), nil), date)

	start := time.Now()
	for i := 0; i < 20; i++ {
		h.SessionChanged(date)
	}
	first := waitEvents(s, time.Second)
	if len(first.Sessions) != 1 {
		t.Fatalf("first hint: %+v", first)
	}
	if time.Since(start) > gap/2 {
		t.Fatalf("the first hint of a burst must go at once, took %v", time.Since(start))
	}
	second := waitEvents(s, time.Second)
	if len(second.Sessions) != 1 {
		t.Fatalf("trailing hint: %+v", second)
	}
	if el := time.Since(start); el < gap-10*time.Millisecond {
		t.Fatalf("trailing hint after %v, want at least %v", el, gap)
	}
	if ev := waitEvents(s, 2*gap); len(ev.Sessions) != 0 {
		t.Fatalf("a burst gave more than two hints: %+v", ev)
	}
}

func TestHub_UnsubscribedDateIsNotHinted(t *testing.T) {
	h := NewHub(HubOptions{Debounce: 10 * time.Millisecond})
	defer h.Close()
	date := uuid.New()
	s := register(t, h, hubDevice(uuid.New(), nil), date)
	h.SetSessions(s, nil)
	if h.Subscribed(s, date) {
		t.Fatal("still subscribed after SetSessions(nil)")
	}
	h.SessionChanged(date)
	if ev := waitEvents(s, 100*time.Millisecond); len(ev.Sessions) != 0 {
		t.Fatalf("hint of a date the socket left: %+v", ev)
	}
	if len(h.bySession) != 0 || len(h.deb) != 0 {
		t.Fatalf("hub keeps state of a date without sockets: %d dates, %d debouncers", len(h.bySession), len(h.deb))
	}
}

func TestHub_FourthSocketOfADeviceClosesTheOldest(t *testing.T) {
	h := NewHub(HubOptions{MaxPerDevice: 3})
	defer h.Close()
	d := hubDevice(uuid.New(), nil)
	first := register(t, h, d)
	register(t, h, d)
	register(t, h, d)
	register(t, h, d)
	if ev := waitEvents(first, time.Second); ev.Close != CloseReplaced {
		t.Fatalf("oldest socket: %+v, want closed as replaced", ev)
	}
	if n := h.Sockets(); n != 3 {
		t.Fatalf("%d sockets, want 3", n)
	}
	if got := len(h.byDevice[d.ID]); got != 3 {
		t.Fatalf("%d sockets of the device, want 3", got)
	}
}

func TestHub_DeviceAndPassChangesAskARecheck(t *testing.T) {
	h := NewHub(HubOptions{})
	defer h.Close()
	pass := uuid.New()
	a := register(t, h, hubDevice(uuid.New(), &pass))
	b := register(t, h, hubDevice(uuid.New(), nil))

	h.Dispatch("p:" + pass.String())
	if ev := waitEvents(a, time.Second); !ev.Recheck {
		t.Fatalf("pass change: %+v, want a recheck", ev)
	}
	if ev := waitEvents(b, 50*time.Millisecond); ev.Recheck {
		t.Fatal("a device without the pass was asked to recheck")
	}
	h.Dispatch("d:" + b.DeviceID.String())
	if ev := waitEvents(b, time.Second); !ev.Recheck {
		t.Fatalf("device change: %+v, want a recheck", ev)
	}
}

func TestHub_DispatchIgnoresGarbage(t *testing.T) {
	h := NewHub(HubOptions{Debounce: 10 * time.Millisecond})
	defer h.Close()
	date := uuid.New()
	s := register(t, h, hubDevice(uuid.New(), nil), date)
	for _, p := range []string{"", "s", "s:", "s:not-a-uuid", "x:" + date.String(), date.String()} {
		h.Dispatch(p)
	}
	if ev := waitEvents(s, 50*time.Millisecond); len(ev.Sessions) != 0 || ev.Recheck {
		t.Fatalf("garbage reached the socket: %+v", ev)
	}
	h.Dispatch("s:" + date.String())
	if ev := waitEvents(s, time.Second); len(ev.Sessions) != 1 {
		t.Fatalf("valid payload: %+v", ev)
	}
}

func TestHub_ResyncSpreadsRechecksAndHintsNoDate(t *testing.T) {
	const spread = 300 * time.Millisecond
	h := NewHub(HubOptions{ResyncSpread: spread})
	defer h.Close()
	socks := make([]*Socket, 0, 20)
	for i := 0; i < 20; i++ {
		socks = append(socks, register(t, h, hubDevice(uuid.New(), nil), uuid.New()))
	}
	start := time.Now()
	h.Resync()
	var first, last time.Duration
	for i, s := range socks {
		ev := waitEvents(s, 2*time.Second)
		if !ev.Recheck || len(ev.Sessions) != 0 {
			t.Fatalf("socket %d after resync: %+v, want a recheck and no date", i, ev)
		}
		el := time.Since(start)
		if i == 0 || el < first {
			first = el
		}
		if el > last {
			last = el
		}
	}
	if last > spread+200*time.Millisecond {
		t.Fatalf("rechecks took %v, spread is %v", last, spread)
	}
}

func TestHub_UserChangedRechecksOrganizerSockets(t *testing.T) {
	h := NewHub(HubOptions{})
	defer h.Close()
	user := uuid.New()
	d := hubDevice(uuid.New(), nil)
	d.UserID = &user
	org := register(t, h, d)
	pass := uuid.New()
	other := register(t, h, hubDevice(uuid.New(), &pass))
	h.Dispatch("u:" + user.String())
	if ev := waitEvents(org, time.Second); !ev.Recheck {
		t.Fatalf("organizer socket: %+v, want a recheck", ev)
	}
	if ev := waitEvents(other, 50*time.Millisecond); ev.Recheck {
		t.Fatal("a socket of another person was asked to recheck")
	}
}

// A hint queued before the device lost the date is dropped, and Subscribed
// is false for it, so the socket never sends it.
func TestHub_LeavingADateDropsItsQueuedHint(t *testing.T) {
	h := NewHub(HubOptions{Debounce: 10 * time.Millisecond})
	defer h.Close()
	kept, gone := uuid.New(), uuid.New()
	s := register(t, h, hubDevice(uuid.New(), nil), kept, gone)
	h.SessionChanged(gone)
	h.SessionChanged(kept)
	h.SetSessions(s, []uuid.UUID{kept})
	ev := waitEvents(s, time.Second)
	if len(ev.Sessions) != 1 || ev.Sessions[0] != kept {
		t.Fatalf("queued hints after leaving a date: %+v", ev)
	}
	if h.Subscribed(s, gone) || !h.Subscribed(s, kept) {
		t.Fatal("Subscribed does not follow SetSessions")
	}
	h.Unregister(s)
	if h.Subscribed(s, kept) {
		t.Fatal("an unregistered socket is still subscribed")
	}
}

func TestHub_CloseShutsEverySocketAndRefusesNewOnes(t *testing.T) {
	h := NewHub(HubOptions{})
	s := register(t, h, hubDevice(uuid.New(), nil), uuid.New())
	h.Close()
	if ev := waitEvents(s, time.Second); ev.Close != CloseShutdown {
		t.Fatalf("after Close: %+v", ev)
	}
	if _, err := h.Register(context.Background(), hubDevice(uuid.New(), nil)); !errors.Is(err, ErrHubClosed) {
		t.Fatalf("Register after Close: %v", err)
	}
	h.Close() // twice is fine
}

func TestWSTicketShape(t *testing.T) {
	tok, _, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimPrefix(tok, TokenWirePrefix)
	if !LooksLikeWSTicket(WSTicketWirePrefix + body) {
		t.Fatal("a ticket shape is refused")
	}
	for _, bad := range []string{"", tok, RefreshTokenWirePrefix + body, WSTicketWirePrefix + body + "x", WSTicketWirePrefix + "short"} {
		if LooksLikeWSTicket(bad) {
			t.Fatalf("%q taken for a ticket", bad)
		}
	}
}
