package handoverlist

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestUnmarkRequiresValidReason(t *testing.T) {
	svc := New(nil, nil, nil)
	ctx := context.Background()
	id := uuid.New()
	actor := Actor{UserID: uuid.New(), Via: "web"}
	for _, reason := range []string{"", " \n\t", "text\x00", "\xff", strings.Repeat("ж", 501)} {
		if changed, err := svc.Unmark(ctx, Scope{}, GoodsTicket, id, actor, reason); changed || !errors.Is(err, ErrReason) {
			t.Errorf("Unmark reason %q: changed=%t, err=%v", reason, changed, err)
		}
	}
	if changed, err := svc.Unmark(ctx, Scope{}, GoodsTicket, id, actor, " "+strings.Repeat("ж", 500)+" "); changed || !errors.Is(err, ErrUnavailable) {
		t.Errorf("Unmark with 500 characters: changed=%t, err=%v", changed, err)
	}
}
