package httpserver

// mount_sales_funnel.go — spec 50, stage A7: the organizer's read of the buyer
// sales funnel of an event. It needs report.read (held by the owner and, since
// migration 0129, the manager; no new permission) and membership of {org_id},
// and ties the event to the path organization inside the handler (a foreign or
// deleted event is the route's own 404 event.not_found). The public beacon that
// feeds it (POST /v1/public/funnel) is mounted in mount_catalog.go.
//
// The merchandise shop's funnel is served by the same handler (it shares the
// campaign names and their once-a-minute refresh) but under the shop's own
// rules: shop.read and the shop module (shopFull). Its beacon is mounted in
// mount_shop.go.

import (
	"github.com/go-chi/chi/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hsalesfunnel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/secretbox"
)

func (s *Server) mountSalesFunnelRoutes(r chi.Router) {
	// Mounted without a database too: the handler answers 503 then.
	if !s.authEnabled() {
		return
	}
	h := hsalesfunnel.New(s.customerQueries, s.logger)
	if f := s.campaignNameRefresher(); f != nil {
		h.WithCampaignNameRefresher(f)
	}
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "report.read", "reports")
		pr.Get("/organizations/{org_id}/funnel", s.orgGated(h.HandleGetOrg))
		pr.Get("/organizations/{org_id}/events/{event_id}/funnel", s.orgGated(h.HandleGet))
		pr.Get("/organizations/{org_id}/events/{event_id}/outbound-clicks", s.orgGated(h.HandleOutboundClicks))
	})
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "shop.read", "shop")
		pr.Get("/organizations/{org_id}/shop/funnel", s.orgGated(s.shopFull(h.HandleGetShop)))
	})
}

// campaignNameRefresher lets the funnel read campaign names from Meta. It is
// nil (feature off) unless the Meta connection is configured and the database
// is there.
func (s *Server) campaignNameRefresher() hsalesfunnel.CampaignNameRefresher {
	if s.pgxPool == nil || s.cfg == nil || !s.cfg.MetaEnabled() {
		return nil
	}
	box, err := secretbox.ParseKeys(s.cfg.MetaTokenEncKey)
	if err != nil || box == nil {
		return nil
	}
	graph := metaconnect.NewClient(s.cfg.MetaGraphBaseURL, s.cfg.MetaGraphVersion, s.cfg.MetaAppID, s.cfg.MetaAppSecret, nil)
	return &metaconnect.CampaignNameRefresher{Pool: s.pgxPool, Box: box, Graph: graph, Logger: s.logger}
}
