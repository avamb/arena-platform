package httpserver

import (
	"github.com/go-chi/chi/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hshop"
)

// mountCounterPromoRoutes registers the counter promo routes of the shop
// (spec 74 part 2). The partner's codes are money, so even the reads need
// shop.manage: the caller mounts them inside its shop.manage group.
func (s *Server) mountCounterPromoRoutes(pr chi.Router, h *hshop.Handler, base string) {
	counter, oneCounter := base+"/counter-promos", base+"/counter-promos/{counter_promo_id}"
	pr.Get(counter, s.orgGated(s.shopFull(h.HandleListCounterPromos)))
	pr.Post(counter, s.orgGated(s.shopFull(h.HandleCreateCounterPromo)))
	pr.Get(oneCounter, s.orgGated(s.shopFull(h.HandleGetCounterPromo)))
	pr.Patch(oneCounter, s.orgGated(s.shopFull(h.HandlePatchCounterPromo)))
	pr.Post(oneCounter+"/codes/preview", s.orgGated(s.shopFull(h.HandlePreviewCounterPromoCodes)))
	pr.Post(oneCounter+"/codes", s.orgGated(s.shopFull(h.HandleSaveCounterPromoCodes)))
	pr.Get(oneCounter+"/codes/issued", s.orgGated(s.shopFull(h.HandleCounterPromoIssuedCSV)))
}
