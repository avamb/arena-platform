package httpserver

import (
	"net/http"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

// handleShopPurchasesExport serves the shop purchases CSV/XLSX download.
func (s *Server) handleShopPurchasesExport(xlsx bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, _ := auth.ActorFromContext(r.Context())
		if actor.Type != auth.ActorTypeUser && actor.Type != auth.ActorTypeStubUser {
			httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope(
				"shop.purchase_export_user_required", "Sign in as a person to download shop purchases.", r))
			return
		}
		org, ok := httputil.UUIDPathParam(w, r, "org_id")
		if !ok || !s.rowOrgAccess(w, r, org, false, "org.not_found", "Organization not found.") {
			return
		}
		s.shopOrders(func(w http.ResponseWriter, r *http.Request) {
			var db gen.DBTX
			if s.pgxPool != nil {
				db = s.pgxPool
			}
			s.exportHandler().HandleShopPurchases(w, r, db, org, xlsx)
		})(w, r)
	}
}
