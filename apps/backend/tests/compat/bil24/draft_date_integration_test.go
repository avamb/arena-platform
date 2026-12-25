//go:build integration

package compat_bil24_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/google/uuid"
)

// A draft date of the published event is not sold by the gateway.
func TestCompatBil24_DraftDateOfPublishedEventIsNotSold(t *testing.T) {
	ctx := context.Background()
	st := setupHarness(t)
	base := startHarnessServer(t, st)
	ae := mustActionEventID(t, st, st.GAsessID)
	tier := sc6TierWireID(t, st, sc2EarlyBirdTierID(t, st))
	sess, user := createGatewayUser(t, base, st, "draft-"+uuid.NewString()[:8]+"@example.test")
	reserve := addonCartCommand(st, "RESERVE", sess, user, ae)
	reserve["categoryList"] = []any{map[string]any{"categoryPriceId": strconv.FormatInt(tier, 10), "quantity": 1}}
	setStatus := func(status string) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, `UPDATE sessions SET status = $2 WHERE id = $1`, st.GAsessID, status); err != nil {
			t.Fatal(err)
		}
	}
	setStatus("draft")
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `UPDATE sessions SET status = 'scheduled' WHERE id = $1`, st.GAsessID)
	})
	refused := postBil24(t, base, reserve)
	if code := numberField(t, refused, "resultCode"); code != 101 {
		t.Fatalf("RESERVE on a draft date = %v (%v); want 101", code, refused["description"])
	}
	setStatus("scheduled")
	sc2RequireOK(t, "RESERVE on the scheduled date", postBil24(t, base, reserve))
}
