package salesnotify

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
)

type scanFake struct {
	*fakeStore
	vip  VIPEntry
	conf ScanConflict
}

func (f *scanFake) VIPEntry(context.Context, string) (VIPEntry, error)         { return f.vip, nil }
func (f *scanFake) ScanConflict(context.Context, string) (ScanConflict, error) { return f.conf, nil }

func TestScanNotice_DispatchKeepsOnlyFirstAdmissions(t *testing.T) {
	d := NewDispatcher(newFakeStore(), &fakeSender{}, nil)
	plain := outbox.Event{EventType: EventTicketScanned, Payload: map[string]any{"result": "admitted"}}
	if err := d.Dispatch(context.Background(), plain); err != nil || len(d.queue) != 0 {
		t.Fatalf("a scan that is not a first admission was queued (%d)", len(d.queue))
	}
	notVIP := outbox.Event{EventType: EventTicketScanned, Payload: map[string]any{"result": "admitted", "first_admission": true, "vip": false}}
	if err := d.Dispatch(context.Background(), notVIP); err != nil || len(d.queue) != 0 {
		t.Fatalf("a non-VIP first admission was queued (%d)", len(d.queue))
	}
	first := outbox.Event{EventType: EventTicketScanned, Payload: map[string]any{"result": "admitted", "first_admission": true, "vip": true}}
	_ = d.Dispatch(context.Background(), first)
	_ = d.Dispatch(context.Background(), outbox.Event{EventType: EventScanConflict})
	if len(d.queue) != 2 {
		t.Fatalf("queued = %d, want 2", len(d.queue))
	}
}

func TestScanNotice_OnlyOwnOrganizationAndSwitches(t *testing.T) {
	store := &scanFake{
		fakeStore: newFakeStore(
			Subscription{ID: "op", ChatID: "-1", OnVIPScan: true, OnScanConflict: true},
			Subscription{ID: "a", OrgID: "org-a", ChatID: "-2", OnVIPScan: true},
			Subscription{ID: "a2", OrgID: "org-a", ChatID: "-3", OnScanConflict: true},
			Subscription{ID: "b", OrgID: "org-b", ChatID: "-4", OnVIPScan: true, OnScanConflict: true},
		),
		vip:  VIPEntry{OrgID: "org-a", OrgName: "A", EventName: "Show", TicketNumber: 7, VIP: true, HolderName: "Dana"},
		conf: ScanConflict{OrgID: "org-a", OrgName: "A", EventName: "Show", TicketNumber: 7},
	}
	snd := &fakeSender{}
	d := NewDispatcher(store, snd, nil)
	d.Handle(context.Background(), outbox.Event{EventType: EventTicketScanned, AggregateID: "t1",
		Payload: map[string]any{"ticket_id": "t1", "result": "admitted", "first_admission": true, "gate": "G", "scanner_label": "Ann", "scanned_at": "2026-11-30T19:00:00Z"}})
	d.Handle(context.Background(), outbox.Event{EventType: EventScanConflict, Payload: map[string]any{"scan_record_id": "r1"}})
	d.Handle(context.Background(), outbox.Event{EventType: EventScanConflict, Payload: map[string]any{"scan_record_id": "r1"}})
	if len(snd.sent) != 2 || snd.sent[0].chat != "-2" || snd.sent[1].chat != "-3" {
		t.Fatalf("sent = %+v, want one VIP message to -2 and one conflict message to -3", snd.sent)
	}
	if !strings.Contains(snd.sent[0].text, "Dana") || !strings.Contains(snd.sent[0].text, " · G") || !strings.Contains(snd.sent[0].text, "Controller: Ann") {
		t.Errorf("VIP text: %s", snd.sent[0].text)
	}
	// A ticket that is not VIP (any more) says nothing.
	store.vip.VIP = false
	d.Handle(context.Background(), outbox.Event{EventType: EventTicketScanned, AggregateID: "t2",
		Payload: map[string]any{"ticket_id": "t2", "first_admission": true}})
	if len(snd.sent) != 2 {
		t.Errorf("a non-VIP ticket was announced")
	}
}

func TestScanNotice_ConflictTextHasBothEntriesAndNoName(t *testing.T) {
	at := time.Date(2026, 11, 30, 18, 42, 0, 0, time.UTC)
	text := FormatScanConflict(ScanConflict{
		OrgName: "A", EventName: "Show", TicketNumber: 1000123, TimeZone: "Europe/Madrid",
		First: ScanEntryInfo{At: at, Gate: "Gate A"}, Second: ScanEntryInfo{At: at.Add(2 * time.Minute), Gate: "Gate B", Controller: "Ivan"},
	})
	for _, want := range []string{"1000123", "19:42:00 · Gate A", "19:44:00 · Gate B, Ivan"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
}
