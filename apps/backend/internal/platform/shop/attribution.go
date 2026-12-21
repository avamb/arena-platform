package shop

import (
	"encoding/json"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/attribution"
)

// CleanAttribution turns the attribution object a storefront sent into what
// shop_orders.attribution stores. It goes through attribution.Clean exactly
// like the ticket orders (utm labels, placement and ad ids, landed_at and the
// first touch), and then drops ref: the shop is not attributed to sales links.
// A touch that named only a ref names nothing afterwards and is dropped too.
// Unknown keys are ignored; an empty, broken or too old object yields "{}".
// It never fails: a purchase must not fail over a label.
func CleanAttribution(raw json.RawMessage, now time.Time) json.RawMessage {
	empty := json.RawMessage("{}")
	if len(raw) == 0 {
		return empty
	}
	a, ok := attribution.Clean(raw, now)
	if !ok {
		return empty
	}
	a.Ref = ""
	if a.First != nil {
		a.First.Ref = ""
		if a.First.UTMSource == "" && a.First.UTMCampaign == "" {
			a.First = nil
		}
	}
	if a.UTMSource == "" && a.UTMCampaign == "" {
		return empty
	}
	return json.RawMessage(a.JSON())
}
