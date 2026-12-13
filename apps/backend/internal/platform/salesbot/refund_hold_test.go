package salesbot

import (
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
)

// A press refused because a refund keeps the goods on the shelf tells the
// group not to ship, in every language, never "already set".
func TestOutcomeNote_RefundHold(t *testing.T) {
	step := "packed"
	for _, loc := range []string{"en", "ru", "uk", "es", "cs", "he"} {
		got := outcomeNote(loc, Answer{Outcome: OutcomeRefundHold, Step: &step})
		want := salesnotify.Say(loc, "salesnotify.bot.toast_refund_hold", nil)
		if got != want || strings.HasPrefix(got, "salesnotify.") || strings.TrimSpace(got) == "" {
			t.Errorf("%s: refund_hold note = %q; want %q", loc, got, want)
		}
		if got == outcomeNote(loc, Answer{Outcome: OutcomeStale, Step: &step}) {
			t.Errorf("%s: refund_hold reads like stale: %q", loc, got)
		}
	}
}
