//go:build allpaylive

// token_live_test.go — the S3 token methods against AllPay's TEST zone. A
// skeleton for gate G0 (spec 08_architecture/73_shop_subscription_execution_ru.md
// §4.5), which owns this file and extends it to every scenario there. It
// never runs in CI: it needs the build tag `allpaylive` AND a TEST
// integration's credentials (ALLPAY_TEST_LOGIN, ALLPAY_TEST_KEY, read from the
// environment, never printed). Without them every test SKIPS with the reason.
//
//	go test -count=1 -tags allpaylive -run TokenLive -v ./apps/backend/internal/adapters/allpay/
//
// The adapter is built with TestMode (test_mode=1 on every charge), so no
// real card can be charged. Optional:
//
//	ALLPAY_TEST_TOKEN_ORDER_ID  an order paid by hand with a test card: its
//	                            token is read and charged once (5 ILS).
package allpay

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func liveTokenAdapter(t *testing.T) (*Adapter, context.Context) {
	t.Helper()
	a := liveAdapter(t) // skips without ALLPAY_TEST_LOGIN / ALLPAY_TEST_KEY
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	return a, ctx
}

// An order AllPay never saw: error 6, NotFound (VERIFY-5 starts here).
func TestTokenLive_StatusOfUnknownOrder(t *testing.T) {
	a, ctx := liveTokenAdapter(t)
	st, err := a.PaymentStatusV16(ctx, "s3-live-"+uuid.NewString())
	if err != nil {
		t.Fatalf("PaymentStatusV16: %v", err)
	}
	if !st.NotFound {
		t.Fatalf("an unknown order = %+v; want NotFound", st)
	}
}

// A capture page opens and can be closed; closing again answers the same
// (VERIFY-11 needs a human on the open page as well).
func TestTokenLive_CaptureThenCancel(t *testing.T) {
	a, ctx := liveTokenAdapter(t)
	ref := "s3-capture-" + uuid.NewString()
	page, err := a.CaptureToken(ctx, payments.CaptureTokenRequest{OrderRef: ref, ExpiresAtUnix: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("CaptureToken: %v", err)
	}
	t.Logf("capture page opened for %s", ref)
	if page.URL == "" {
		t.Fatal("no page URL")
	}
	for i := 0; i < 2; i++ {
		out, err := a.CancelPayment(ctx, ref)
		if err != nil {
			t.Fatalf("CancelPayment %d: %v", i, err)
		}
		t.Logf("cancel %d: %s", i, out)
	}
}

// A token of an order paid by hand is read and charged once (VERIFY-4, -8).
func TestTokenLive_GetTokenAndCharge(t *testing.T) {
	a, ctx := liveTokenAdapter(t)
	paid := strings.TrimSpace(os.Getenv("ALLPAY_TEST_TOKEN_ORDER_ID"))
	if paid == "" {
		t.Skip("ALLPAY_TEST_TOKEN_ORDER_ID is not set (an order paid by hand with a test card)")
	}
	card, err := a.GetToken(ctx, paid)
	if err != nil {
		t.Fatalf("GetToken: %v", err)
	}
	t.Logf("card %s %s exp %s test=%v known=%v", card.Brand, card.Mask, card.ExpMMYY, card.TestMode, card.TestModeKnown)
	ref := "s3-charge-" + uuid.NewString()
	res, err := a.ChargeToken(ctx, payments.TokenChargeRequest{
		OrderRef: ref, Token: card.Token, Amount: 500, Currency: "ILS", ProductName: "S3 live check",
	})
	if err != nil {
		t.Fatalf("ChargeToken: %v", err)
	}
	t.Logf("charge %s: %+v", ref, res)
	time.Sleep(3 * time.Second) // AllPay: read a status at least 2 seconds after the attempt
	st, err := a.PaymentStatusV16(ctx, ref)
	if err != nil && !errors.Is(err, payments.ErrProviderUnreachable) {
		t.Fatalf("PaymentStatusV16: %v", err)
	}
	t.Logf("status %s: %+v", ref, st)
	if res.Outcome == payments.TokenChargeSucceeded && (st.TestMode == nil || !*st.TestMode) {
		t.Fatalf("a charge on a test integration must read back as test_mode=1, got %+v", st.TestMode)
	}
}
