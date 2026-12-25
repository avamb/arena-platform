package disputes

import (
	"strings"
	"testing"
)

// The "opened" notice of a dispute (not an inquiry) warns against a refund in
// the provider's dashboard: the buyer would get the money twice.
func TestOpenedNoticeWarnsAgainstARefund(t *testing.T) {
	t.Parallel()
	d := Dispute{State: StateNeedsResponse, Channel: ChannelAPI, AmountMinor: 5000, Currency: "EUR", ReasonGroup: "fraud"}
	for _, loc := range []string{"en", "ru", "es"} {
		want := noticeSet(loc).noRefund
		if want == "" {
			t.Fatalf("%s: no text", loc)
		}
		if got := noticeText("opened", d, noticeFacts{Locale: loc}, ""); !strings.Contains(got, want) {
			t.Errorf("%s opened notice lacks the warning:\n%s", loc, got)
		}
		inq := d
		inq.IsInquiry = true
		if got := noticeText("opened", inq, noticeFacts{Locale: loc}, ""); strings.Contains(got, want) {
			t.Errorf("%s inquiry notice carries the warning", loc)
		}
		if got := noticeText("due_3", d, noticeFacts{Locale: loc}, ""); strings.Contains(got, want) {
			t.Errorf("%s reminder carries the warning", loc)
		}
	}
	if !strings.Contains(noticeSet("ru").noRefund, "покупатель получит деньги дважды") {
		t.Errorf("ru text: %q", noticeSet("ru").noRefund)
	}
}
