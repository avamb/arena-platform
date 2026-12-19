package httpserver

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/idempotency"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/permissions"
)

// mountV1Routes is the thin orchestrator for the /v1 subtree. Each business
// subsystem registers its own routes via a focused mountXxxRoutes(r) helper
// in a sibling mount_*.go file.
func (s *Server) mountV1Routes() {
	s.router.Route("/v1", func(r chi.Router) {
		s.mountInfoRoutes(r)
		s.mountDebugRoutes(r)
		s.mountDevTokenRoutes(r)
		s.mountEchoRoute(r)
		s.mountAuthRoutes(r)
		s.mountMeRoutes(r)
		s.mountOrgMeRoutes(r)
		s.mountGettingStartedRoutes(r)
		s.mountGeoRoutes(r)
		s.mountOrgRoutes(r)
		s.mountChannelRoutes(r)
		s.mountSellerRoutes(r)
		s.mountConversionRoutes(r)
		s.mountMetaConnectRoutes(r)
		s.mountLegalRoutes(r)
		s.mountMaterialsExtrasRoutes(r)
		s.mountTranslationRoutes(r)
		s.mountSalesLinkRoutes(r)
		s.mountCustomerRoutes(r)
		s.mountOrderRoutes(r)
		s.mountExportRoutes(r)
		s.mountGrowthRoutes(r)
		s.mountPageStatsRoutes(r)
		s.mountAnalyticsRoutes(r)
		s.mountAnalyticsUXRoutes(r)
		s.mountSalesFunnelRoutes(r)
		s.mountReferralRoutes(r)
		s.mountRefundOrgRoutes(r)
		s.mountDisputeRoutes(r)
		s.mountPaymentConfigRoutes(r)
		s.mountBankAccountRoutes(r)
		s.mountAPIKeyRoutes(r)
		s.mountMembershipRoutes(r)
		s.mountBotRoutes(r)
		s.mountOnboardingRoutes(r)
		s.mountVenueRoutes(r)
		s.mountFeedTokenRoutes(r)
		s.mountHoldRoutes(r)
		s.mountEventRoutes(r)
		s.mountEventMaterialRoutes(r)
		s.mountSeriesMaterialRoutes(r)
		s.mountSessionRoutes(r)
		s.mountSessionMediaRoutes(r)
		s.mountMACSExportRoutes(r)
		s.mountMACSWebhookRoutes(r)
		s.mountTierRoutes(r)
		s.mountInventoryRoutes(r)
		s.mountReservationRoutes(r)
		s.mountPublicationRoutes(r)
		s.mountPromoRoutes(r)
		s.mountPricingRoutes(r)
		s.mountCheckoutRoutes(r)
		s.mountPaymentIntentRoutes(r)
		s.mountBrevoWebhookRoutes(r)
		s.mountStripeConnectRoutes(r)
		s.mountTicketRoutes(r)
		s.mountCredentialRoutes(r)
		s.mountGDPRRoutes(r)
		s.mountRefundRoutes(r)
		s.mountBarcodeRoutes(r)
		s.mountScannerCallbackRoutes(r)
		s.mountScannerAppRoutes(r)
		s.mountReportRoutes(r)
		s.mountPublicFeedRoutes(r)
		s.mountBillingRoutes(r)
		s.mountStripeBillingRoutes(r)
		s.mountBillingAdminRoutes(r)
		s.mountHoldPolicyAdminRoutes(r)
		s.mountAccountBillingRoutes(r)
		s.mountSuperadminRoutes(r)
		s.mountAdminOrgRoutes(r)
		s.mountAdminTicketDeliveryRoutes(r)
		s.mountAdminMembershipRoutes(r)
		s.mountAdminUserRoutes(r)
		s.mountImpersonationRoutes(r)
		s.mountAllocationRoutes(r)
		s.mountComplimentaryRoutes(r)
		s.mountInvitationRoutes(r)
		s.mountBarcodeBatchRoutes(r)
		s.mountWebhookSubscriberRoutes(r)
		s.mountReconciliationRoutes(r)
		s.mountOperatorNetworkRoutes(r)
		s.mountMediaRoutes(r)
		s.mountTextRoutes(r)
		s.mountEventPageRoutes(r)
		s.mountSeatingRoutes(r)
		s.mountVenuePlanRoutes(r)
		s.mountImportRoutes(r)
		s.mountCustomerImportRoutes(r)
		s.mountShopRoutes(r)
		s.mountHandoverRoutes(r)
		s.mountOrgModuleRoutes(r)
		s.mountSalesChatRoutes(r)
	})
}

// applyAuth adds the canonical auth + permission middleware pair to pr.
// Use inside a r.Group(...) closure to scope the middleware to a sub-tree.
//
// s.authMiddleware() accepts BOTH a user JWT and an organization API key
// (`Authorization: Bearer ak_…`, spec §13.1) — see server_apikey_auth.go.
func (s *Server) applyAuth(pr chi.Router, perm, scope string) {
	s.applyAuthScoped(pr, perm, scope, true)
}

// applyAuthAcrossOrgs is applyAuth for the routes that act across two
// organizations through one path (see orgScopedFor).
func (s *Server) applyAuthAcrossOrgs(pr chi.Router, perm, scope string) {
	s.applyAuthScoped(pr, perm, scope, false)
}

func (s *Server) applyAuthScoped(pr chi.Router, perm, scope string, orgScope bool) {
	if dc, ok := s.perms.(*permissions.DBChecker); ok && !dc.DecidesPerOrganization() {
		// A database checker that cannot read roles inside one organization
		// would decide every org-scoped route wrongly: refuse to mount.
		// allow:panic: boot-time wiring invariant, runs while routes mount.
		panic("httpserver: permission checker cannot resolve roles per organization")
	}
	pr.Use(s.authMiddleware())
	pr.Use(s.orgScopedFor(perm, orgScope))
	pr.Use(permissions.RequirePermission(s.perms, perm, scope))
	pr.Use(s.markSuperadminOrgAccess)
	pr.Use(s.refuseArchivedOrganization)
}

// markSuperadminOrgAccess derives the cross-tenant marker from the actual
// permission checker. Membership guards consume this marker only after also
// requiring X-Admin-Reason, so a JWT role label alone can never bypass org
// isolation.
func (s *Server) markSuperadminOrgAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, authenticated := auth.ActorFromContext(r.Context())
		if authenticated && s.superadminOrgBypass(r.Context(), actor) {
			r = r.WithContext(auth.WithSuperadminOrgAccess(r.Context()))
			s.auditSuperadminOrgAccess(r)
		}
		next.ServeHTTP(w, r)
	})
}

// superadminOrgBypass decides whether actor should receive the cross-tenant
// organization-membership bypass marker (feature #531).
//
// Real login/refresh-issued JWTs carry no roles claim (hauth/login.go issues
// tokens with a nil roles argument), so a JWT-claim-only check never fires
// for a genuine superadmin session. When s.perms implements
// permissions.SuperadminBypassChecker (the production DBChecker), roles are
// instead resolved server-side: JWT roles unioned with membership-derived
// roles fetched fresh from the database, exactly like every other permission
// check on this server. Checkers that don't implement the interface
// (AllowAllChecker/DenyAllChecker, used by simpler test wiring) fall back to
// the historical JWT-claim-only check.
func (s *Server) superadminOrgBypass(ctx context.Context, actor auth.Actor) bool {
	// A door-scanner device never gets the superadmin bypass, whatever roles
	// a mis-built device actor carries and whichever checker is wired.
	if actor.IsDevice() {
		return false
	}
	if bypasser, ok := s.perms.(permissions.SuperadminBypassChecker); ok {
		return bypasser.SuperadminOrgBypass(ctx, actor)
	}
	return hasRole(actor.Roles, "platform_superadmin") &&
		s.perms.Check(ctx, "superadmin.read", "organizations") == nil
}

func hasRole(roles []string, wanted string) bool {
	for _, role := range roles {
		if role == wanted {
			return true
		}
	}
	return false
}

// auditSuperadminOrgAccess records every request that has received the
// permission-derived superadmin marker. The membership guard additionally
// rejects missing X-Admin-Reason before any bypass occurs; recording at this
// shared boundary prevents sub-package handlers from omitting the audit trail.
func (s *Server) auditSuperadminOrgAccess(r *http.Request) {
	if s.audit == nil {
		return
	}
	if strings.TrimSpace(r.Header.Get("X-Admin-Reason")) == "" {
		return
	}
	actor, _ := auth.ActorFromContext(r.Context())
	_ = s.audit.Write(r.Context(), audit.Event{OccurredAt: time.Now().UTC(), ActorType: "user", ActorID: actor.ID,
		Action: "superadmin.organization_access", ResourceType: "organization", ResourceID: organizationIDFromPath(r.URL.Path),
		RequestID: logging.RequestID(r.Context()), TraceID: logging.TraceID(r.Context()), IP: httputil.ExtractClientIP(r),
		Metadata: map[string]any{"reason": strings.TrimSpace(r.Header.Get("X-Admin-Reason")), "path": r.URL.Path}})
}

func organizationIDFromPath(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i := range parts {
		if parts[i] == "organizations" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// mountInfoRoutes mounts /v1/info, /v1/server-info, and /v1/info-slow.
func (s *Server) mountInfoRoutes(r chi.Router) {
	r.Get("/info", s.handleInfo)
	// GET /v1/server-info — minimal public endpoint demonstrating the full
	// router → handler → sqlc → response chain (feature #104). No auth required.
	r.Get("/server-info", s.handleServerInfo)
	// /v1/info-slow simulates long-running requests for graceful-shutdown tests.
	r.Get("/info-slow", s.handleInfoSlow)
}

// mountDebugRoutes mounts /v1/debug/* when DEBUG_ROUTES_ENABLED=true.
// MUST NOT be enabled in production.
func (s *Server) mountDebugRoutes(r chi.Router) {
	if !s.debugRoutesEnabled {
		return
	}
	r.Get("/debug/panic", s.handleDebugPanic)
	// GET /v1/debug/slow — sleeps for debugSlowDelay (default 35s) to exercise
	// the per-request timeout (feature #53).
	r.Get("/debug/slow", s.handleDebugSlow)
}

// mountDevTokenRoutes mounts the dev-only JWT mint endpoints when the stub
// auth provider is enabled.
func (s *Server) mountDevTokenRoutes(r chi.Router) {
	if s.stub == nil || !s.stub.Enabled() {
		return
	}
	// /v1/dev/token — original endpoint using the manual HMAC issuer.
	r.Post("/dev/token", s.handleDevToken)
	// /v1/dev/auth/token — jwt/v5-backed IssueJWT issuer (feature #96).
	r.Post("/dev/auth/token", s.handleDevAuthToken)
}

// mountEchoRoute mounts the JWT-protected, idempotent echo endpoint used as
// the canonical transactional command example.
func (s *Server) mountEchoRoute(r chi.Router) {
	if !s.authEnabled() || s.idem == nil || s.audit == nil || s.pool == nil {
		return
	}
	r.Group(func(pr chi.Router) {
		pr.Use(auth.Middleware(s.authProvider(), auth.MiddlewareOptions{Logger: s.logger}))
		idemOpts := idempotency.Options{
			Scope: "POST /v1/echo",
			TTL:   24 * time.Hour,
			ActorID: func(ctx context.Context) string {
				if a, ok := auth.ActorFromContext(ctx); ok {
					return a.ID
				}
				return ""
			},
		}
		if s.typedMetrics != nil {
			idemOpts.OnReplay = func() {
				s.typedMetrics.IdempotencyReplaysTotal.Inc()
			}
		}
		pr.Use(idempotency.Middleware(s.idem, idemOpts))
		pr.Post("/echo", s.handleEcho)
	})
}
