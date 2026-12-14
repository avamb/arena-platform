package salesnotify

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
)

func TestPickupCancellationGoesToOrganizer(t *testing.T) {
	org, event, session := uuid.New(), uuid.New(), uuid.New()
	store := newFakeStore(
		Subscription{ID: "operator", ChatID: "-100", OnEventChanges: true},
		Subscription{ID: "organizer", ChatID: "-200", OrgID: org.String()},
		Subscription{ID: "delivery", ChatID: "-201", OrgID: org.String(), Kinds: []string{KindShopDelivery}},
		Subscription{ID: "other", ChatID: "-300", OrgID: uuid.NewString()},
	)
	sender := &fakeSender{}
	d := NewDispatcher(store, sender, nil)
	body, err := json.Marshal(sessionchange.PickupCancellationPayload{
		SessionID: session, OrgID: org, EventID: event, EventName: "Arts & Crafts", Unclaimed: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.PickupCancellationHandler("https://events.example.test/")(context.Background(), body); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 || sender.sent[0].chat != "-200" {
		t.Fatalf("messages = %+v", sender.sent)
	}
	for _, want := range []string{"Arts &amp; Crafts", "Product orders awaiting pickup: <b>2</b>",
		"https://events.example.test/o/" + org.String() + "/events/" + event.String() + "/sessions/" + session.String() + "/handovers"} {
		if !strings.Contains(sender.sent[0].text, want) {
			t.Errorf("message missing %q: %s", want, sender.sent[0].text)
		}
	}
}
