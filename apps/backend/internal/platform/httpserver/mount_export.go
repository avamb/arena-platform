package httpserver

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/permissions"
)

func (s *Server) handleShopSalesExport(xlsx bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var db gen.DBTX
		if s.pgxPool != nil {
			db = s.pgxPool
		}
		s.exportHandler().HandleShopSales(w, r, db, xlsx)
	}
}

// mountExportRoutes mounts the organizer's CSV exports (EC-07, spec 35
// §5.8). The sales and summary files need BOTH `order.read` and
// `session.read` — they print buyers next to the session; the promo usage
// file needs `promo.read`. Every handler additionally runs
// enforceOrgMembership, and the header queries are org-scoped, so a row of
// another organization is the route's own 404.
func (s *Server) mountExportRoutes(r chi.Router) {
	if !s.authEnabled() || s.customerQueries == nil || s.pool == nil {
		return
	}
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "order.read", "orders")
		pr.Use(s.orgScoped("session.read"))
		pr.Use(permissions.RequirePermission(s.perms, "session.read", "sessions"))
		pr.Get("/organizations/{org_id}/sessions/{session_id}/sales.csv", s.handleExportSessionSales(false))
		pr.Get("/organizations/{org_id}/sessions/{session_id}/sales.xlsx", s.handleExportSessionSales(true))
		pr.Get("/organizations/{org_id}/events/{event_id}/sales.csv", s.handleExportEventSales)
		pr.Get("/organizations/{org_id}/sessions/{session_id}/summary.csv", s.handleExportSessionSummary)
		pr.Get("/organizations/{org_id}/sessions/{session_id}/guest-list.xlsx", s.handleExportSessionGuestListXLSX)
		pr.Get("/organizations/{org_id}/sessions/{session_id}/guest-list.csv", s.handleExportSessionGuestList)
		pr.Get("/organizations/{org_id}/events/{event_id}/guest-list.xlsx", s.handleExportEventGuestListXLSX)
		// The accountant's workbook for a date range (EC-V2): per session, per
		// price, per ticket. Buyers' contacts: an API key is refused.
		pr.Get("/organizations/{org_id}/exports/accounting.xlsx", s.handleExportAccounting)
	})
	// The scan log of a date (spec 69 MA-1B): scan_event.read, not order.read,
	// because it prints no contacts; the holder's name only to a person and
	// only until the names cutoff.
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "scan_event.read", "scan_events")
		pr.Use(s.orgScoped("session.read"))
		pr.Use(permissions.RequirePermission(s.perms, "session.read", "sessions"))
		pr.Get("/organizations/{org_id}/sessions/{session_id}/scan-log.csv", s.handleExportSessionScanLog)
	})
	// The automatic guest list is a setting of the calling person (package
	// guestlist); it needs order.read because the file it sends holds buyers.
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "order.read", "orders")
		pr.Get("/organizations/{org_id}/guest-list-subscription", s.handleGetGuestListSubscription)
		pr.Put("/organizations/{org_id}/guest-list-subscription", s.handlePutGuestListSubscription)
	})
	// The organization's switch for the team guest list: any member reads it,
	// the owner (org.update) changes it.
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "org.read", "organizations")
		pr.Get("/organizations/{org_id}/guest-list-settings", s.handleGetGuestListSettings)
	})
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "org.update", "organizations")
		pr.Put("/organizations/{org_id}/guest-list-settings", s.handlePutGuestListSettings)
	})
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "promo.read", "promo_codes")
		pr.Get("/organizations/{org_id}/promo-codes/{promo_code_id}/redemptions.csv", s.handleExportPromoRedemptions)
	})
}

// exportHandler builds the hexport.Handler per request, like the other
// per-domain handlers (orders_shims.go), so a test may lower the row cap
// through exportMaxRows without rebuilding the server.
func (s *Server) exportHandler() *hexport.Handler {
	h := hexport.New(s.customerQueries, s.logger).WithAudit(s.audit)
	if s.exportMaxRows > 0 {
		h.WithMaxRows(s.exportMaxRows)
	}
	return h
}

func (s *Server) handleExportSessionSales(xlsx bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.enforceOrgMembership(w, r, "org_id") {
			return
		}
		s.exportHandler().HandleSessionSales(w, r, xlsx)
	}
}

func (s *Server) handleExportEventSales(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandleEventSales(w, r)
}

func (s *Server) handleExportSessionSummary(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandleSessionSummary(w, r)
}

func (s *Server) handleExportEventGuestListXLSX(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandleEventGuestListXLSX(w, r)
}

func (s *Server) handleExportSessionGuestListXLSX(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandleSessionGuestListXLSX(w, r)
}

func (s *Server) handleExportSessionGuestList(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandleSessionGuestList(w, r)
}

func (s *Server) handleExportSessionScanLog(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandleSessionScanLog(w, r)
}

func (s *Server) handleGetGuestListSettings(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandleGetGuestListSettings(w, r)
}

func (s *Server) handlePutGuestListSettings(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandlePutGuestListSettings(w, r)
}

func (s *Server) handleGetGuestListSubscription(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandleGetGuestListSubscription(w, r)
}

func (s *Server) handlePutGuestListSubscription(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandlePutGuestListSubscription(w, r)
}

func (s *Server) handleExportPromoRedemptions(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandlePromoRedemptions(w, r)
}

func (s *Server) handleExportAccounting(w http.ResponseWriter, r *http.Request) {
	if !s.enforceOrgMembership(w, r, "org_id") {
		return
	}
	s.exportHandler().HandleAccountingXLSX(w, r)
}
