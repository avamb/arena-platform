package httpserver

// org_isolation_flat_guard_test.go — SEC-3: the class "a route without
// {org_id} in its path must still keep the caller inside their organization".
//
// SEC-2 (org_isolation_sweep_table_test.go) walks the routes WITH {org_id}.
// This guard walks the rest. Every registered route outside /v1/organizations/
// {org_id}/... must be named by exactly one entry of flatRouteFamilies, and each
// entry states HOW the route stays inside an organization (or why it has no
// organization data at all). A new flat route that no entry covers fails the
// test: the author must read the handler, give it a guard that loads the row
// and answers the route's own 404 for a foreign one (Server.rowOrgAccess,
// orgread, or a membership check on the row's organization), and then add
// the route to the table with the name of that guard.
//
// The table is the index, the integration tests named in the notes are the
// proof: org_isolation_sweep_integration_test.go (SEC-2),
// org_isolation_flat_sweep_integration_test.go, org_isolation_checkout_
// integration_test.go, org_isolation_media_integration_test.go,
// org_isolation_billing_integration_test.go and the other org_isolation_*
// files.

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

// flatHow says how a family of routes is kept inside an organization.
type flatHow string

const (
	// flatPublic: reachable without a login by design; the credential is a
	// token in the URL, a provider signature or no credential at all.
	flatPublic flatHow = "public"
	// flatOwnAccount: acts on the caller's own account only.
	flatOwnAccount flatHow = "own account"
	// flatPlatform: gated by a platform-level permission that no organization
	// role or organization API key can hold (superadmin, operator, service token).
	flatPlatform flatHow = "platform only"
	// flatRowGuard: loads the row, then asks the organization guard
	// (Server.rowOrgAccess, orgread or a membership check) and answers the
	// route's own 404 for a foreign row.
	flatRowGuard flatHow = "row guard"
	// flatSharedRead: a catalog that is shared for reading by design; the parts
	// that are not shared are removed from the answer.
	flatSharedRead flatHow = "shared read"
	// flatNoOrgData: touches no organization data.
	flatNoOrgData flatHow = "no organization data"
)

type flatFamily struct {
	// method is an upper-case HTTP method, or "*" for every method.
	method string
	// path is a chi route with parameter names, listed EXACTLY: a new route
	// under an existing prefix is not covered until somebody reads its handler
	// and adds it. (A trailing "*" still matches a prefix, but no entry uses
	// it.) Parameter names are ignored when matching.
	path string
	how  flatHow
	// note names the guard or the credential.
	note string
}

// flatRouteFamilies is matched in order, the first entry that fits wins, so a
// specific route sits above the family it is carved out of.
var flatRouteFamilies = []flatFamily{
	// ── operations and diagnostics ──────────────────────────────────────────
	{"GET", "/healthz", flatPublic, "liveness probe"},
	{"GET", "/readyz", flatPublic, "readiness probe"},
	{"GET", "/go", flatPublic, "short-link host root: redirect to the storefront"},
	{"HEAD", "/go", flatPublic, "short-link host root: redirect to the storefront"},
	{"GET", "/go/*", flatPublic, "short-link redirect of a printed QR code; reveals only the public page address"},
	{"HEAD", "/go/*", flatPublic, "short-link redirect of a printed QR code, never counted"},
	{"GET", "/metrics", flatPlatform, "scrape token"},
	{"*", "/v1/info", flatPublic, "build information"},
	{"*", "/v1/info-slow", flatPublic, "graceful-shutdown probe"},
	{"*", "/v1/server-info", flatPublic, "build information"},
	{"*", "/v1/echo", flatPublic, "diagnostic echo"},
	// /v1/dev/*  (flatPublic): development token helpers
	{"POST", "/v1/dev/auth/token", flatPublic, "development token helpers"},
	{"POST", "/v1/dev/token", flatPublic, "development token helpers"},
	// /compat/bil24/*  (flatPublic): gateway token of the sales channel
	{"GET", "/compat/bil24/image", flatPublic, "gateway token of the sales channel"},
	{"POST", "/compat/bil24/json", flatPublic, "gateway token of the sales channel"},

	// ── sign-in, own account ────────────────────────────────────────────────
	// /v1/auth/*  (flatPublic): credentials in the request body
	{"GET", "/v1/auth/verify", flatPublic, "a one-time token from the letter in the query; changes nothing"},
	{"POST", "/v1/auth/verify", flatPublic, "credentials in the request body"},
	{"POST", "/v1/auth/login", flatPublic, "credentials in the request body"},
	{"POST", "/v1/auth/logout", flatPublic, "credentials in the request body"},
	{"POST", "/v1/auth/step-up", flatOwnAccount, "the caller's own password, checked against the caller's own account"},
	{"POST", "/v1/auth/password-reset/confirm", flatPublic, "credentials in the request body"},
	{"POST", "/v1/auth/web/link", flatPublic, "a one-time code from the bot in the request body, bound to one person"},
	{"POST", "/v1/auth/telegram-miniapp", flatPublic, "Telegram-signed launch data in the request body, bound to the person the bot linked to that account"},
	{"POST", "/v1/auth/web-sessions/revoke", flatOwnAccount, "ends the caller's own web sessions only"},
	{"POST", "/v1/auth/password-reset/request", flatPublic, "credentials in the request body"},
	{"POST", "/v1/auth/refresh", flatPublic, "credentials in the request body"},
	{"POST", "/v1/auth/register", flatPublic, "credentials in the request body"},
	{"*", "/v1/me", flatOwnAccount, "the caller's own profile"},
	// /v1/me/*  (flatOwnAccount): the caller's own data requests
	{"GET", "/v1/me/data-requests", flatOwnAccount, "the caller's own data requests"},
	{"POST", "/v1/me/consent", flatOwnAccount, "the caller's own data requests"},
	{"POST", "/v1/me/data-delete", flatOwnAccount, "the caller's own data requests"},
	{"POST", "/v1/me/data-export", flatOwnAccount, "the caller's own data requests"},
	{"POST", "/v1/me/t", flatRowGuard, "own events only (user from the token); the body's org_id is kept only for a member or a superadmin, else stored empty (hanalytics, TestAnalytics_EventCenterUserFromTokenAndOrgChecked)"},
	{"POST", "/v1/t", flatPublic, "no credential; writes anonymous website events through the dictionary, answers nothing about why (spec 50)"},

	// ── anonymous buyer and widget flows ────────────────────────────────────
	// /v1/public/*  (flatPublic): feed token or checkout token in the URL
	{"GET", "/v1/public/checkout/{checkout_token}", flatPublic, "feed token or checkout token in the URL"},
	{"PUT", "/v1/public/checkout/{checkout_token}/shop-items", flatPublic, "checkout token in the URL; changes products of only that checkout"},
	{"GET", "/v1/public/checkout/{checkout_token}/tickets/{ticket_id}/pdf", flatPublic, "feed token or checkout token in the URL"},
	{"GET", "/v1/public/feeds/{feed_token}/events", flatPublic, "feed token or checkout token in the URL"},
	{"GET", "/v1/public/feeds/{feed_token}/events/{event_id}", flatPublic, "feed token or checkout token in the URL"},
	{"GET", "/v1/public/feeds/{feed_token}/series", flatPublic, "feed token or checkout token in the URL"},
	{"GET", "/v1/public/feeds/{feed_token}/series/{series_id}", flatPublic, "feed token or checkout token in the URL"},
	{"GET", "/v1/public/feeds/{feed_token}/site", flatPublic, "feed token in the URL, reads only the thank_you block of the token's own channel settings"},
	{"GET", "/v1/public/pages/{org_slug}/series/{series_slug}", flatPublic, "public page slugs; a tour of the organization on its hosted page"},
	{"GET", "/v1/public/pages/{org_slug}", flatPublic, "feed token or checkout token in the URL"},
	{"GET", "/v1/public/pages/{org_slug}/{event_slug}", flatPublic, "feed token or checkout token in the URL"},
	{"GET", "/v1/public/pages/{org_slug}/terms", flatPublic, "public page slug; the organizer's published terms, a feed token of another organization answers 404 (hlegal)"},
	{"POST", "/v1/public/pages/{org_slug}/{event_slug}/track", flatPublic, "public page slugs; writes one anonymous counter, answers nothing about the event (HP-2a)"},
	{"POST", "/v1/public/funnel", flatPublic, "feed token or public page slugs; writes one anonymous counter, answers nothing about the event (spec 50 A7)"},
	{"GET", "/v1/public/payment-return", flatPublic, "feed token or checkout token in the URL"},
	{"POST", "/v1/public/checkout/{checkout_token}/recover", flatPublic, "feed token or checkout token in the URL"},
	{"POST", "/v1/public/checkout/{checkout_token}/cancel", flatPublic, "checkout token in the URL; acts only on that checkout (spec 62 P-2)"},
	{"POST", "/v1/public/checkout/{checkout_token}/hosted", flatPublic, "checkout token in the URL; replaces only that checkout's embedded payment page, with that checkout's organization's own provider config (spec 65)"},
	{"POST", "/v1/public/checkout/{checkout_token}/buyer", flatPublic, "checkout token in the URL; writes the buyer of only that checkout's order, with that checkout's channel rules (spec 65 prepared order)"},
	{"POST", "/v1/public/checkout/{checkout_token}/paying", flatPublic, "checkout token in the URL; marks the payment in progress on only that checkout's hold and order (spec 67 section 4.8)"},
	{"POST", "/v1/public/checkout/{checkout_token}/payment-info", flatPublic, "checkout token in the URL; queues AddPaymentInfo of only that checkout, with that checkout's stored consent and buyer context (spec 68 section 3.2)"},
	{"PATCH", "/v1/public/checkout/{checkout_token}/consent", flatPublic, "checkout token in the URL; writes only that checkout's consent (spec 62 P-20)"},
	{"GET", "/v1/public/checkout/{checkout_token}/referral", flatPublic, "feed token or checkout token in the URL"},
	{"POST", "/v1/public/checkout/{checkout_token}/marketing", flatPublic, "checkout token in the URL; subscribes only that paid order's buyer e-mail to its own organization's mailings"},
	{"POST", "/v1/public/organizer-contact/{org_slug}", flatPublic, "public page slug; reads only whether the page has a form, never answers the address (hcontact)"},
	{"POST", "/v1/public/feeds/{feed_token}/checkout/start", flatPublic, "feed token or checkout token in the URL"},
	{"POST", "/v1/public/feeds/{feed_token}/checkout/quote", flatPublic, "feed token or checkout token in the URL"},
	{"POST", "/v1/public/feeds/{feed_token}/holds", flatPublic, "feed token in the URL; holds seats of only a session published to that feed, adds only to a hold of the presented hold token or of the same device (spec 67 section 4.1)"},
	{"GET", "/v1/public/holds/{hold_token}", flatPublic, "hold token in the URL; reads only that hold, an unknown token is 404 (spec 67 section 4.3)"},
	{"DELETE", "/v1/public/holds/{hold_token}", flatPublic, "hold token in the URL; releases only that hold (spec 67 section 4.2)"},
	{"DELETE", "/v1/public/holds/{hold_token}/seats/{seat_key}", flatPublic, "hold token in the URL; releases only a seat of that hold (spec 67 section 4.2)"},
	{"POST", "/v1/public/holds/{hold_token}/extend", flatPublic, "hold token in the URL; extends only that hold and its own order (spec 67 section 4.7)"},
	{"GET", "/v1/public/shop/by-host", flatPublic, "public storefront of an organization slug or host, or the order token in the URL; reads only active catalog rows (hshop)"},
	{"GET", "/v1/public/shop/checkout/{order_token}", flatPublic, "public storefront of an organization slug or host, or the order token in the URL; reads only active catalog rows (hshop)"},
	{"GET", "/v1/public/shop/checkout/{order_token}/referral", flatPublic, "the order token in the URL is the buyer's capability; shows the personal code of that one paid order, no buyer data (hshop)"},
	{"GET", "/v1/public/shop/checkout/{order_token}/downloads", flatPublic, "the order token in the URL is the buyer's capability; lists only the paid order's digital files (hshop)"},
	{"GET", "/v1/public/shop/checkout/{order_token}/downloads/{item_id}", flatPublic, "the order token in the URL is the buyer's capability; serves one digital line of that paid order, the line is looked up inside the order (hshop)"},
	{"GET", "/v1/public/shop/pages/{org_slug}", flatPublic, "public storefront of an organization slug or host, or the order token in the URL; reads only active catalog rows (hshop)"},
	{"GET", "/v1/public/shop/{org_slug}", flatPublic, "public storefront of an organization slug or host, or the order token in the URL; reads only active catalog rows (hshop)"},
	{"GET", "/v1/public/shop/{org_slug}/products/{slug}", flatPublic, "public storefront of an organization slug or host, or the order token in the URL; reads only active catalog rows (hshop)"},
	{"GET", "/v1/public/shop/{org_slug}/pages/{slug}", flatPublic, "public storefront of an organization slug or host, or the order token in the URL; reads only active catalog rows (hshop)"},
	{"GET", "/v1/public/shop/{org_slug}/sales/{page_slug}", flatPublic, "public sale page resolved within the open storefront organization; only published or stopped sales and active products (hshop)"},
	{"POST", "/v1/public/shop/{org_slug}/checkout", flatPublic, "public storefront of an organization slug or host, or the order token in the URL; reads only active catalog rows (hshop)"},
	{"POST", "/v1/public/shop/{org_slug}/funnel", flatPublic, "public storefront of an organization slug; writes one anonymous counter of that open shop, answers nothing about it (hshop)"},
	{"GET", "/v1/public/shop/{org_slug}/subscription-plans/{plan_slug}", flatPublic, "public storefront: published plan of the organization slug; no login by design; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/shop/{org_slug}/subscriptions", flatPublic, "public storefront: creates a subscription of the slug's organization only (captcha, Idempotency-Key); no login by design; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/shop/{org_slug}/subscriptions/link", flatPublic, "always 202, the letter goes to the typed address for the slug's organization; no login by design; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/shop/subscriptions/session", flatPublic, "one-time token from the sign-in letter, bound to one organization and address; no login by design; 501 stub until spec 73 S6b"},
	{"GET", "/v1/public/shop/subscription", flatPublic, "the signed subscription link or the subscriber session names one subscription of one organization; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/shop/subscription/cycles/{cycle_id}/skip", flatPublic, "the signed subscription link or the subscriber session names one subscription of one organization; 501 stub until spec 73 S6b; the cycle is looked up inside it"},
	{"POST", "/v1/public/shop/subscription/cycles/{cycle_id}/unskip", flatPublic, "the signed subscription link or the subscriber session names one subscription of one organization; 501 stub until spec 73 S6b; the cycle is looked up inside it"},
	{"POST", "/v1/public/shop/subscription/cancel", flatPublic, "the signed subscription link or the subscriber session names one subscription of one organization; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/shop/subscription/code", flatPublic, "the signed subscription link; the code is mailed to that subscription's own address; 501 stub until spec 73 S6b"},
	{"PUT", "/v1/public/shop/subscription/items", flatPublic, "a subscriber session, or the subscription link plus the e-mailed code, for that one subscription; 501 stub until spec 73 S6b"},
	{"PUT", "/v1/public/shop/subscription/address", flatPublic, "a subscriber session, or the subscription link plus the e-mailed code, for that one subscription; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/shop/subscription/card", flatPublic, "a subscriber session, or the subscription link plus the e-mailed code, for that one subscription; 501 stub until spec 73 S6b"},
	{"DELETE", "/v1/public/shop/subscription/card/old", flatPublic, "a subscriber session, or the subscription link plus the e-mailed code, for that one subscription; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/shop/subscription/resume", flatPublic, "a subscriber session, or the subscription link plus the e-mailed code, for that one subscription; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/shop/subscription/pay-now", flatPublic, "a subscriber session, or the subscription link plus the e-mailed code, for that one subscription; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/shop/subscription/revoke-links", flatPublic, "a subscriber session, or the subscription link plus the e-mailed code, for that one subscription; 501 stub until spec 73 S6b"},
	{"POST", "/v1/public/feeds/{feed_token}/events", flatPublic, "feed token or checkout token in the URL"},
	{"POST", "/v1/public/payment-return", flatPublic, "feed token or checkout token in the URL"},
	{"POST", "/v1/public/feeds/{feed_token}/sessions/{session_id}/sale-subscriptions", flatPublic, "feed token in the URL, the session must be on that feed"},
	{"GET", "/v1/public/sale-subscriptions/confirm", flatPublic, "one-time token from the confirmation letter"},
	{"POST", "/v1/public/pages/{org_slug}/{event_slug}/conversion", flatPublic, "public page slugs; queues a ViewContent or TicketsClick only with the visitor's explicit consent, answers nothing about the event (spec 68)"},
	{"POST", "/v1/public/pages/{org_slug}/series/{series_slug}/conversion", flatPublic, "public tour page slugs; same consent-only queue as the event page route (spec 68)"},
	{"POST", "/v1/public/feeds/{feed_token}/track", flatPublic, "feed token in the URL, the organization is the token's channel; counts only an event published to that token (hsite, spec 63 L-10)"},
	{"POST", "/v1/public/feeds/{feed_token}/organizer-contact", flatPublic, "feed token in the URL, the organization is the token's channel; never answers an address (hsite, spec 62 P-17)"},
	{"POST", "/v1/public/feeds/{feed_token}/marketing-subscriptions", flatPublic, "feed token in the URL, the grant is written for the token's channel organization only (hsite, spec 62 P-10)"},
	{"POST", "/v1/public/feeds/{feed_token}/my-tickets/link", flatPublic, "feed token in the URL, the organization is the token's channel (mytickets, spec 62 §7)"},
	{"POST", "/v1/public/my-tickets/link", flatPublic, "anonymous, always 202: each letter goes to the typed address and opens a session of ONE organization that has orders for it (mytickets.RequestLinkAllOrgs), Turnstile always"},
	{"GET", "/v1/public/my-tickets/config", flatPublic, "anonymous, answers only the public Turnstile site key"},
	{"POST", "/v1/public/my-tickets/session", flatPublic, "one-time token from the my-tickets letter, exchanged once"},
	{"DELETE", "/v1/public/my-tickets/session", flatPublic, "bearer session token, scoped to one organization and one address"},
	{"GET", "/v1/public/my-tickets/orders", flatPublic, "bearer session token, lists only the session's organization and address"},
	{"GET", "/v1/public/my-tickets/orders/{order_id}/shop-topup", flatPublic, "my-tickets bearer token and order ownership checked by ReadTopUpOrder"},
	{"POST", "/v1/public/my-tickets/orders/{order_id}/shop-topup", flatPublic, "my-tickets bearer token and order ownership checked inside the checkout transaction"},
	{"GET", "/v1/public/my-tickets/orders/{order_id}/tickets/{ticket_id}/pdf", flatPublic, "bearer session token, ownership checked on organization, address, order and ticket (OwnsTicket)"},
	{"GET", "/v1/public/checkout/{checkout_token}/resume", flatPublic, "checkout token in the URL, redirect only (spec 51-1)"},
	{"GET", "/v1/public/marketing/confirm", flatPublic, "one-time token from the marketing confirmation letter, reads its organization name"},
	{"POST", "/v1/public/marketing/confirm", flatPublic, "one-time token from the marketing confirmation letter"},
	{"GET", "/v1/public/marketing/withdraw", flatPublic, "withdraw-only token of one subscription, reads its organization name"},
	{"POST", "/v1/public/marketing/withdraw", flatPublic, "withdraw-only token of one subscription"},
	{"GET", "/v1/feeds/{token}", flatPublic, "feed token in the URL"},
	{"GET", "/v1/event-sessions/{id}/schema", flatPublic, "published sessions only"},
	{"GET", "/v1/event-sessions/{id}/seat-status", flatPublic, "published sessions only"},
	{"GET", "/v1/event-sessions/{id}/layout.svg", flatPublic, "published sessions only"},
	{"GET", "/v1/media-files/{id}", flatPublic, "signed URL"},
	{"GET", "/v1/geo/countries", flatPublic, "reference data"},
	{"GET", "/v1/geo/cities", flatPublic, "reference data"},
	{"GET", "/v1/geo/countries/{iso2}/currency", flatPublic, "reference data"},
	{"GET", "/v1/geo/countries/{iso2}/timezones", flatPublic, "reference data"},
	{"GET", "/v1/geo/world-countries", flatPublic, "reference data"},
	// /v1/onboarding/*  (flatPublic): applicant access token
	{"GET", "/v1/onboarding/applications/{id}", flatPublic, "applicant access token"},
	{"GET", "/v1/onboarding/form-schema", flatPublic, "applicant access token"},
	{"POST", "/v1/onboarding/applications", flatPublic, "applicant access token"},
	{"POST", "/v1/onboarding/applications/{id}/submit", flatPublic, "applicant access token"},
	{"POST", "/v1/onboarding/confirm", flatPublic, "applicant access token"},
	{"POST", "/v1/onboarding/resume", flatPublic, "applicant access token"},
	{"PUT", "/v1/onboarding/applications/{id}/answers", flatPublic, "applicant access token"},
	{"GET", "/v1/billing/tariffs/active", flatRowGuard, "the platform default tariff when org_id is absent; with ?org_id= (it may be an individual rate) hbilling.RowOrgAccess"},

	// ── provider callbacks ──────────────────────────────────────────────────
	{"POST", "/v1/payment-intents/webhook", flatPublic, "provider signature"},
	{"POST", "/v1/payment-intents/webhook/{config_id}", flatPublic, "provider signature of that configuration"},
	{"POST", "/v1/refunds/webhook", flatPublic, "provider signature"},
	{"POST", "/v1/billing/stripe/webhook", flatPublic, "provider signature"},
	{"POST", "/v1/billing/bank/webhook/{provider}", flatPublic, "HMAC of BILLING_BANK_WEBHOOK_SECRET"},
	{"POST", "/v1/macs/scan-events", flatPublic, "HMAC of the MACS subscriber named in X-MACS-Subscriber-Id; tickets resolved only inside that subscriber's organization, any other ticket rejected per scan as not found"},
	{"POST", "/v1/webhooks/brevo", flatPublic, "BREVO_WEBHOOK_TOKEN as a bearer header; letters matched by the tracking header or the message id"},
	{"POST", "/v1/webhooks/brevo/{token}", flatPublic, "BREVO_WEBHOOK_TOKEN in the path; letters matched by the tracking header or the message id"},
	{"GET", "/v1/integrations/meta/callback", flatPublic, "HMAC-signed state names the organization and the person; metaconnect.UserCanConnect re-checks org.update in that organization (hmetaconnect integration test)"},
	{"POST", "/v1/integrations/meta/deauthorize", flatPublic, "Meta signed_request (HMAC of META_APP_SECRET); connections found by the signed app-scoped user id only"},
	{"POST", "/v1/integrations/meta/data-deletion", flatPublic, "Meta signed_request (HMAC of META_APP_SECRET); connections found by the signed app-scoped user id only"},
	{"GET", "/v1/integrations/meta/webhook", flatPublic, "Meta subscription check: hub.verify_token compared in constant time with META_WEBHOOK_VERIFY_TOKEN; reads and changes nothing"},
	{"POST", "/v1/integrations/meta/webhook", flatPublic, "X-Hub-Signature-256 (HMAC of the raw body with META_APP_SECRET); business_integration_uninstall revokes only the connections to the signed business id"},

	// ── platform operators, service tokens ──────────────────────────────────
	{"GET", "/v1/admin/tickets", flatPlatform, "superadmin.read"},
	{"GET", "/v1/admin/analytics/flows", flatPlatform, "superadmin.read; counts of dictionary steps, no organization data (hanalytics.AdminHandler)"},
	{"GET", "/v1/admin/analytics/errors", flatPlatform, "superadmin.read; counts of dictionary errors, no organization data (hanalytics.AdminHandler)"},
	{"GET", "/v1/admin/analytics/people/{person_id}/timeline", flatPlatform, "superadmin.read; one analytics person, no organization data (hanalytics.AdminHandler)"},
	// /v1/admin/tickets/*  (flatRowGuard): htickets.RowOrgAccess
	{"GET", "/v1/admin/tickets/{id}/delivery", flatRowGuard, "htickets.RowOrgAccess"},
	{"GET", "/v1/admin/tickets/{id}/scans", flatRowGuard, "htickets.RowOrgAccess"},
	{"POST", "/v1/admin/tickets/{id}/delivery/resend", flatRowGuard, "htickets.RowOrgAccess"},
	// /v1/admin/*  (flatPlatform): superadmin or platform permission
	{"DELETE", "/v1/admin/networks/{id}/agents/{orgId}", flatPlatform, "superadmin or platform permission"},
	{"DELETE", "/v1/admin/networks/{id}/organizers/{orgId}", flatPlatform, "superadmin or platform permission"},
	{"DELETE", "/v1/admin/networks/{id}/users/{userId}", flatPlatform, "superadmin or platform permission"},
	{"PATCH", "/v1/admin/venues/{id}/review", flatPlatform, "venue.curate + superadmin marker in the handler"},
	// Hall plan intakes (spec 64): venue_plan_intake.curate (platform_superadmin
	// only, never an API key scope) + the superadmin marker in hvenueplan;
	// writes and the source download also need X-Admin-Reason.
	{"GET", "/v1/admin/plan-intakes", flatPlatform, "venue_plan_intake.curate + superadmin marker in the handler"},
	{"GET", "/v1/admin/plan-intakes/{intake_id}", flatPlatform, "venue_plan_intake.curate + superadmin marker in the handler"},
	{"GET", "/v1/admin/plan-intakes/{intake_id}/drafts/{n}/svg", flatPlatform, "venue_plan_intake.curate + superadmin marker in the handler"},
	{"GET", "/v1/admin/plan-intakes/{intake_id}/sources/{source_id}", flatPlatform, "venue_plan_intake.curate + superadmin marker + X-Admin-Reason in the handler"},
	{"POST", "/v1/admin/plan-intakes/{intake_id}/approve", flatPlatform, "venue_plan_intake.curate + superadmin marker + X-Admin-Reason in the handler"},
	{"POST", "/v1/admin/plan-intakes/{intake_id}/claim", flatPlatform, "venue_plan_intake.curate + superadmin marker + X-Admin-Reason in the handler"},
	{"POST", "/v1/admin/plan-intakes/{intake_id}/drafts", flatPlatform, "venue_plan_intake.curate + superadmin marker + X-Admin-Reason in the handler"},
	{"POST", "/v1/admin/plan-intakes/{intake_id}/reject", flatPlatform, "venue_plan_intake.curate + superadmin marker + X-Admin-Reason in the handler"},
	{"POST", "/v1/admin/plan-intakes/{intake_id}/return", flatPlatform, "venue_plan_intake.curate + superadmin marker + X-Admin-Reason in the handler"},
	{"GET", "/v1/admin/seating-plans", flatPlatform, "seating_plan.verify + superadmin marker in the handler"},
	{"POST", "/v1/admin/seating-plans/{plan_id}/verify", flatPlatform, "seating_plan.verify + superadmin marker + X-Admin-Reason in the handler"},
	{"POST", "/v1/admin/seating-plans/{plan_id}/needs-fix", flatPlatform, "seating_plan.verify + superadmin marker + X-Admin-Reason in the handler"},
	{"DELETE", "/v1/admin/users/{user_id}", flatPlatform, "superadmin or platform permission"},
	{"DELETE", "/v1/admin/users/{user_id}/global-roles/{role}", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/customer-imports/{id}", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/customer-imports/{id}/rows", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/networks/{id}/agents", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/networks/{id}/organizers", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/networks/{id}/users", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/onboarding/applications", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/onboarding/applications/{id}", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/onboarding/settings", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/orders", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/organizations", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/organizations/{id}/sender-dns", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/refunds", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/users", flatPlatform, "superadmin or platform permission"},
	{"PATCH", "/v1/admin/geo/cities/{id}", flatPlatform, "superadmin or platform permission"},
	{"PATCH", "/v1/admin/geo/countries/{iso2}", flatPlatform, "superadmin or platform permission"},
	{"PATCH", "/v1/admin/organizations/{id}", flatPlatform, "superadmin or platform permission"},
	{"PATCH", "/v1/admin/users/{user_id}", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/customer-imports", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/customer-imports/{id}/apply", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/customer-imports/{id}/dry-run", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/geo/cities", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/geo/countries", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/impersonate", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/analytics/contact-codes", flatPlatform, "superadmin.read + X-Admin-Reason, audited; CRM contact codes are platform-wide (hanalytics.CRMHandler)"},
	{"GET", "/v1/admin/analytics/profiles", flatPlatform, "superadmin.read; platform-wide profiles for the CRM sync (hanalytics.CRMHandler)"},
	{"POST", "/v1/service/analytics/contact-codes", flatPlatform, "static ANALYTICS_SYNC_TOKEN (httputil.RequireStaticBearer, 503 while unset); platform-wide, audited as actor type service (hanalytics.CRMHandler)"},
	{"GET", "/v1/service/analytics/profiles", flatPlatform, "static ANALYTICS_SYNC_TOKEN (httputil.RequireStaticBearer, 503 while unset); platform-wide (hanalytics.CRMHandler)"},
	// /v1/admin/billing/*  (flatPlatform): billing.admin AND a platform superadmin
	{"GET", "/v1/admin/billing/accounts", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/accounts/{account_id}/terms", flatPlatform, "billing.admin and platform superadmin"},
	{"GET", "/v1/admin/billing/price-lists", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/price-lists", flatPlatform, "billing.admin and platform superadmin"},
	{"GET", "/v1/admin/billing/price-lists/{id}", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/price-lists/{id}/revoke", flatPlatform, "billing.admin and platform superadmin"},
	{"GET", "/v1/admin/billing/rate-overrides", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/rate-overrides", flatPlatform, "billing.admin and platform superadmin"},
	{"DELETE", "/v1/admin/billing/rate-overrides/{id}", flatPlatform, "billing.admin and platform superadmin"},
	{"GET", "/v1/admin/billing/white-label", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/white-label", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/white-label/{id}/end", flatPlatform, "billing.admin and platform superadmin"},
	{"GET", "/v1/admin/hold-policy", flatPlatform, "superadmin.read and platform superadmin (spec 67 seat hold settings)"},
	{"PUT", "/v1/admin/hold-policy/{profile}", flatPlatform, "superadmin.read and platform superadmin (spec 67 seat hold settings)"},
	{"PUT", "/v1/admin/events/{event_id}/hold-profile", flatPlatform, "superadmin.read and platform superadmin (spec 67 seat hold settings)"},
	{"POST", "/v1/admin/org-modules/{id}/end", flatPlatform, "superadmin.read and platform superadmin (spec 61 org modules)"},
	{"POST", "/v1/admin/org-modules/{id}/reprice", flatPlatform, "superadmin.read and platform superadmin (spec 61 org modules)"},
	{"GET", "/v1/admin/sales-chats/operator", flatPlatform, "superadmin.read and platform superadmin (spec 61 sales chats)"},
	{"POST", "/v1/admin/sales-chats/operator/connect-codes", flatPlatform, "superadmin.read and platform superadmin (spec 61 sales chats)"},
	{"PATCH", "/v1/admin/sales-chats/{id}", flatPlatform, "superadmin.read and platform superadmin (spec 61 sales chats)"},
	{"DELETE", "/v1/admin/sales-chats/{id}", flatPlatform, "superadmin.read and platform superadmin (spec 61 sales chats)"},
	{"POST", "/v1/admin/billing/rate-overrides/{id}/close", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/accounts/{account_id}/invoices", flatPlatform, "billing.admin and platform superadmin"},
	{"GET", "/v1/admin/billing/invoices", flatPlatform, "billing.admin and platform superadmin"},
	{"GET", "/v1/admin/billing/invoices/{invoice_id}", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/invoices/{invoice_id}/issue", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/invoices/{invoice_id}/mark-paid", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/invoices/{invoice_id}/void", flatPlatform, "billing.admin and platform superadmin"},
	{"GET", "/v1/admin/billing/payment-fees", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/payment-fees", flatPlatform, "billing.admin and platform superadmin"},
	{"GET", "/v1/admin/billing/bank-transactions", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/bank-transactions", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/bank-transactions/{transaction_id}/match", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/billing/bank-transactions/{transaction_id}/ignore", flatPlatform, "billing.admin and platform superadmin"},
	{"POST", "/v1/admin/networks/{id}/agents", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/networks/{id}/organizers", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/networks/{id}/users", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/onboarding/applications/{id}/approve", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/onboarding/applications/{id}/extend", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/onboarding/applications/{id}/notes", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/onboarding/applications/{id}/purge", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/onboarding/applications/{id}/recheck", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/onboarding/applications/{id}/reject", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/onboarding/applications/{id}/request-info", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/onboarding/applications/{id}/resend", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/organizations", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/organizations/{id}/archive", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/users", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/users/{user_id}/deactivate", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/users/{user_id}/global-roles", flatPlatform, "superadmin or platform permission"},
	{"POST", "/v1/admin/users/{user_id}/reactivate", flatPlatform, "superadmin or platform permission"},
	{"PUT", "/v1/admin/onboarding/settings", flatPlatform, "superadmin or platform permission"},
	{"GET", "/v1/admin/legal-documents", flatPlatform, "legal.manage"},
	{"POST", "/v1/admin/legal-documents", flatPlatform, "legal.manage"},
	{"GET", "/v1/admin/legal-documents/{id}", flatPlatform, "legal.manage"},
	{"POST", "/v1/admin/legal-documents/{id}/publish", flatPlatform, "legal.manage"},
	{"*", "/v1/operator-networks", flatPlatform, "network.* permissions"},
	// /v1/operator-networks/*  (flatPlatform): network.* permissions
	{"GET", "/v1/operator-networks/{id}", flatPlatform, "network.* permissions"},
	{"PATCH", "/v1/operator-networks/{id}", flatPlatform, "network.* permissions"},
	{"POST", "/v1/operator-networks/{id}/archive", flatPlatform, "network.* permissions"},
	// /v1/bot/*  (flatPlatform): service token of the Telegram bot
	{"GET", "/v1/bot/onboarding/application", flatPlatform, "service token of the Telegram bot"},
	{"GET", "/v1/bot/onboarding/form-schema", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/invitations/accept", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/invitations/pdf-notices/claim", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/guest-list-deliveries/claim", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/guest-list-deliveries/{id}/finish", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/web-login-codes", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/web-login-notices/claim", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/venue-plan-notices/claim", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/telegram-connect/preview", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/telegram-connect/accept", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/shop-delivery/steps", flatPlatform, "service token of the bot; the chat must be a shop_delivery chat of the order's organization (hsaleschats)"},
	{"POST", "/v1/bot/shop-delivery/card", flatPlatform, "service token of the bot; the chat must be a shop_delivery chat of the order's organization (hsaleschats)"},
	{"POST", "/v1/bot/sales-chats/connect", flatPlatform, "service token of the bot; a one-time code from the superadmin"},
	{"POST", "/v1/bot/sales-chats/removed", flatPlatform, "service token of the bot"},
	{"POST", "/v1/bot/sales-chats/migrated", flatPlatform, "service token of the bot"},
	{"POST", "/v1/bot/onboarding/applications", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/onboarding/applications/{id}/confirm-email", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/onboarding/applications/{id}/email-code", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/onboarding/applications/{id}/site-link", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/onboarding/applications/{id}/submit", flatPlatform, "service token of the Telegram bot"},
	{"POST", "/v1/bot/onboarding/notifications/claim", flatPlatform, "service token of the Telegram bot"},
	{"PUT", "/v1/bot/onboarding/applications/{id}/answers", flatPlatform, "service token of the Telegram bot"},
	{"*", "/v1/webhooks/subscribers", flatPlatform, "requirePlatformSuperadmin"},
	// /v1/webhooks/subscribers/*  (flatPlatform): requirePlatformSuperadmin
	{"DELETE", "/v1/webhooks/subscribers/{id}", flatPlatform, "requirePlatformSuperadmin"},
	{"GET", "/v1/webhooks/subscribers/{id}", flatPlatform, "requirePlatformSuperadmin"},
	{"GET", "/v1/webhooks/subscribers/{id}/recent-deliveries", flatPlatform, "requirePlatformSuperadmin"},
	{"PATCH", "/v1/webhooks/subscribers/{id}", flatPlatform, "requirePlatformSuperadmin"},
	{"GET", "/v1/reconciliation/exceptions", flatPlatform, "reconciliation.review"},
	{"PATCH", "/v1/reconciliation/reports/{id}/review", flatPlatform, "reconciliation.review"},
	{"PATCH", "/v1/reconciliation/reports/{id}/lines/{line_id}", flatPlatform, "reconciliation.review"},
	{"POST", "/v1/billing/tariffs", flatPlatform, "billing.admin"},
	{"POST", "/v1/billing/invoices/generate", flatPlatform, "billing.admin"},
	// /v1/barcode-batches* and POST /v1/barcodes/authorities  (flatPlatform):
	// platform superadmin only (requireBarcodeSuperadmin, mount_scanning.go).
	{"GET", "/v1/barcode-batches", flatPlatform, "requirePlatformSuperadmin: requireBarcodeSuperadmin"},
	{"POST", "/v1/barcode-batches", flatPlatform, "requirePlatformSuperadmin: requireBarcodeSuperadmin"},
	{"GET", "/v1/barcode-batches/{id}", flatPlatform, "requirePlatformSuperadmin: requireBarcodeSuperadmin"},
	{"POST", "/v1/barcode-batches/{id}/approve", flatPlatform, "requirePlatformSuperadmin: requireBarcodeSuperadmin"},
	{"POST", "/v1/barcode-batches/{id}/reject", flatPlatform, "requirePlatformSuperadmin: requireBarcodeSuperadmin"},
	{"POST", "/v1/barcodes/authorities", flatPlatform, "requirePlatformSuperadmin: requireBarcodeSuperadmin"},

	// ── rows of one organization behind a row guard ─────────────────────────
	{"GET", "/v1/checkout/{id}/tickets", flatRowGuard, "htickets.RowOrgAccess"},
	{"GET", "/v1/tickets/{id}/credential", flatRowGuard, "htickets.RowOrgAccess"},
	{"POST", "/v1/tickets/{id}/cancel", flatRowGuard, "rowOrgAccess on the ticket's own organization"},
	{"POST", "/v1/complimentary/{id}/revoke", flatRowGuard, "enforceMembershipInOrg on the issuance"},
	// /v1/checkout/*  (flatRowGuard): hcheckout.RowOrgAccess
	{"GET", "/v1/checkout/quote", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"GET", "/v1/checkout/{id}", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"GET", "/v1/checkout/{id}/price-breakdown", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"POST", "/v1/checkout/promo-validate", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"POST", "/v1/checkout/start", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"POST", "/v1/checkout/{id}/abandon", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"POST", "/v1/checkout/{id}/complete", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"POST", "/v1/checkout/{id}/confirm", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"*", "/v1/reservations", flatRowGuard, "hcheckout.RowOrgAccess"},
	// /v1/reservations/*  (flatRowGuard): hcheckout.RowOrgAccess
	{"DELETE", "/v1/reservations/{id}", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"GET", "/v1/reservations/{id}", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"PATCH", "/v1/reservations/{id}/activate", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"*", "/v1/refunds", flatRowGuard, "hcheckout.RowOrgAccess"},
	// /v1/refunds/*  (flatRowGuard): hcheckout.RowOrgAccess
	{"GET", "/v1/refunds/{id}", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"POST", "/v1/refunds/{id}/approve", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"POST", "/v1/refunds/{id}/reject", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"*", "/v1/payment-intents", flatRowGuard, "hcheckout.RowOrgAccess"},
	// /v1/payment-intents/*  (flatRowGuard): hcheckout.RowOrgAccess
	{"GET", "/v1/payment-intents/{id}", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"POST", "/v1/payment-intents/{id}/transition", flatRowGuard, "hcheckout.RowOrgAccess"},
	{"*", "/v1/media", flatRowGuard, "hmedia.RowOrgAccess"},
	// /v1/media/*  (flatRowGuard): hmedia.RowOrgAccess
	{"DELETE", "/v1/media/{id}", flatRowGuard, "hmedia.RowOrgAccess"},
	{"GET", "/v1/media/{id}", flatRowGuard, "hmedia.RowOrgAccess"},
	// /v1/billing/invoices/*  (flatRowGuard): hbilling.RowOrgAccess
	{"GET", "/v1/billing/invoices/{id}", flatRowGuard, "hbilling.RowOrgAccess"},
	{"POST", "/v1/billing/invoices/{id}/issue", flatRowGuard, "hbilling.RowOrgAccess"},
	{"POST", "/v1/billing/invoices/{id}/pay", flatRowGuard, "hbilling.RowOrgAccess"},
	{"POST", "/v1/billing/invoices/{id}/void", flatRowGuard, "hbilling.RowOrgAccess"},
	// /v1/billing/stripe/*  (flatRowGuard): hbilling.RowOrgAccess
	{"POST", "/v1/billing/stripe/push-invoice/{id}", flatRowGuard, "hbilling.RowOrgAccess"},
	{"GET", "/v1/reconciliation/reports/{id}", flatRowGuard, "reportReadable (partner or session organization)"},
	{"POST", "/v1/reconciliation/reports", flatRowGuard, "membership of the allocation's organizations"},
	{"*", "/v1/events", flatRowGuard, "orgread"},
	// /v1/events/*  (flatRowGuard): orgread, requireEventInOrg
	{"DELETE", "/v1/events/{event_id}/publications/{feed_token_id}", flatRowGuard, "orgread, requireEventInOrg"},
	{"GET", "/v1/events/{event_id}/publications", flatRowGuard, "orgread, requireEventInOrg"},
	{"GET", "/v1/events/{event_id}/report", flatRowGuard, "orgread, requireEventInOrg"},
	{"GET", "/v1/events/{id}", flatRowGuard, "orgread, requireEventInOrg"},
	{"POST", "/v1/events/{event_id}/publications", flatRowGuard, "orgread, requireEventInOrg"},
	{"POST", "/v1/events/{event_id}/report", flatRowGuard, "orgread, requireEventInOrg"},
	{"*", "/v1/organizations/{id}", flatRowGuard, "membership authority on the path organization"},
	{"*", "/v1/sessions/{id}/media", flatRowGuard, "requireOrgMembership on the session's organization"},
	// /v1/event-sessions/{id}/seats/*  (flatRowGuard): membership on the session's organization
	{"GET", "/v1/event-sessions/{id}/seats/admin", flatRowGuard, "membership on the session's organization"},
	{"GET", "/v1/event-sessions/{id}/schema/admin", flatRowGuard, "membership on the session's organization"},
	{"PATCH", "/v1/event-sessions/{id}/seats/category", flatRowGuard, "membership on the session's organization"},
	{"POST", "/v1/venues/{venue_id}/seating-plans", flatRowGuard, "membership of the owner organization"},
	{"PATCH", "/v1/seating-plans/{id}", flatRowGuard, "membership of the owner organization"},
	{"POST", "/v1/seating-plans/{id}/versions", flatRowGuard, "membership of the owner organization"},
	{"POST", "/v1/seating-plans/{id}/fork", flatRowGuard, "membership of the target organization; a source of another organization must be an active operator_verified or public_template plan, else 404"},

	// ── catalog shared for reading ──────────────────────────────────────────
	{"GET", "/v1/venues", flatSharedRead, "contacts of other organizations removed"},
	{"GET", "/v1/venues/{id}", flatSharedRead, "contacts of other organizations removed"},
	{"GET", "/v1/venues/{venue_id}/seating-plans", flatRowGuard, "hseating planReadAccess: a private plan only for its owner organization or a superadmin, others left out"},
	{"GET", "/v1/seating-plans/{id}", flatRowGuard, "hseating planReadAccess: a private plan only for its owner organization or a superadmin, else 404"},
	{"GET", "/v1/seating-plans/{id}/versions", flatRowGuard, "hseating planReadAccess: a private plan only for its owner organization or a superadmin, else 404"},
	{"GET", "/v1/seating-plans/{id}/versions/{n}", flatRowGuard, "hseating planReadAccess: a private plan only for its owner organization or a superadmin, else 404"},

	// ── nothing of an organization ──────────────────────────────────────────
	{"POST", "/v1/organizations", flatOwnAccount, "creates a new organization, touches no existing one"},
	{"GET", "/v1/organizations", flatRowGuard, "lists the caller's memberships only"},
	// /v1/stripe/connect/*  (flatNoOrgData): OAuth redirect helpers, nothing is stored
	{"GET", "/v1/stripe/connect/authorize", flatNoOrgData, "OAuth redirect helpers, nothing is stored"},
	{"GET", "/v1/stripe/connect/callback", flatNoOrgData, "OAuth redirect helpers, nothing is stored"},

	// ── barcode inventory and door scanner ──────────────────────────────────
	// The flat single-barcode, scan and scanner snapshot/validate routes were
	// retired on 2026-11-21 (TestBarcode142_RetiredFlatRoutesNotMounted).
	// POST /v1/barcodes/authorities and /v1/barcode-batches* are listed with
	// the platform-only routes above.
	{"GET", "/v1/barcodes/authorities", flatNoOrgData, "barcode.read; the platform-wide authority list (type and label), no organization data"},
	{"POST", "/v1/scanner/scan-events", flatPublic, "retired callback always returns 410 without reading the request"},
	{"GET", "/v1/scanner-app/me", flatOwnAccount, "scanner device token only (deviceAuthMiddleware, no JWT, no API key); answers the device's own row, its organization from scanner_devices.org_id and a pass's dates re-joined to that organization (TestScannerAppMA10_)"},
	{"DELETE", "/v1/scanner-app/device", flatOwnAccount, "scanner device token only (deviceAuthMiddleware); revokes the device of the token, its organization from the device row (TestScannerAppMA11_)"},
	{"GET", "/v1/scanner-app/sessions", flatOwnAccount, "scanner device token only; the organization comes from scanner_devices.org_id and a pass's dates are re-joined to it, other organizations' dates never listed (TestScannerAppMA13_Isolation)"},
	{"GET", "/v1/scanner-app/sessions/{session_id}", flatOwnAccount, "scanner device token only; one date of the device's organization and pass, anything else the route's own 404 scanner_app.session_not_found (TestScannerAppMA13_Isolation)"},
	{"GET", "/v1/scanner-app/sessions/{session_id}/copy", flatOwnAccount, "scanner device token only; the copy holds only tickets of the date of the device's organization and pass, a date outside it is 404 scanner_app.session_not_found (TestScannerAppMA15_)"},
	{"GET", "/v1/scanner-app/sessions/{session_id}/changes", flatOwnAccount, "scanner device token only; the journal rows of one date, their tickets re-read inside the device's scope, anything else removed or 404 scanner_app.session_not_found (TestScannerAppMA15_)"},
	{"GET", "/v1/scanner-app/sessions/{session_id}/conflicts", flatOwnAccount, "scanner device token only; an organizer device lists the conflicts of a date of its own organization (the date is read through the device scope first), a pass device 403 scanner_app.organizer_only, anything else 404 scanner_app.session_not_found (TestScannerAppMA17_)"},
	{"GET", "/v1/scanner-app/sessions/{session_id}/scan-log.csv", flatOwnAccount, "scanner device token only; an organizer device reads the scan log of a date of its own organization (the date is read through the device scope first, the log query filters by the device's org_id), a pass device 403 scanner_app.organizer_only, anything else 404 scanner_app.session_not_found (TestScannerAppMA1B_)"},
	{"POST", "/v1/scanner-app/scans", flatOwnAccount, "scanner device token only; a ticket is looked up only in the device's organization and its dates, anything else not_found without a card (TestScannerAppMA13_Isolation)"},
	{"POST", "/v1/scanner-app/ws-ticket", flatOwnAccount, "scanner device token only (deviceAuthMiddleware, scan.perform, active device); stores a one-time ticket bound to the device row and its organization, answers no organization data (TestScannerAppMA16_)"},
	{"GET", "/v1/scanner-app/ws", flatPublic, "a one-time socket ticket in the query (only its SHA-256 is stored, deleted on use); the socket takes the device and organization of the ticket row and hears only the dates that device sees, never another organization's (TestScannerAppMA16_)"},
	{"POST", "/v1/scanner-app/pair", flatPublic, "a pairing code in the body (only its SHA-256 is stored); the new device takes the organization of the code row, never of the request; attempts limited in the database (TestScannerAppMA11_Pair)"},
	{"POST", "/v1/scanner-app/token/refresh", flatPublic, "a device refresh token in the body (only its SHA-256 is stored); rotates the pair of that one device, answers no organization data (TestScannerAppMA11_Refresh)"},
	{"GET", "/scan/pair", flatNoOrgData, "static pairing page of the scanner app; the code stays in the URL fragment"},
	{"GET", "/scan/pair/", flatNoOrgData, "same static pairing page with a trailing slash"},
	{"GET", "/scan/pair.js", flatNoOrgData, "static script of the pairing page"},
	{"GET", "/.well-known/apple-app-site-association", flatNoOrgData, "iOS association file built from server config"},
	{"GET", "/.well-known/assetlinks.json", flatNoOrgData, "Android association file built from server config"},
}

var flatParamName = regexp.MustCompile(`\{[^}/]*\}`)

func flatNormalize(path string) string {
	return flatParamName.ReplaceAllString(path, "{}")
}

func (f flatFamily) matches(method, path string) bool {
	if f.method != "*" && f.method != method {
		return false
	}
	want := flatNormalize(f.path)
	if strings.HasSuffix(want, "/*") {
		prefix := strings.TrimSuffix(want, "*")
		return strings.HasPrefix(path, prefix)
	}
	return want == path
}

// TestOrgIsolationFlatRoutes_EveryFlatRouteIsClassified fails when a route
// without {org_id} is not named by flatRouteFamilies, and when an entry names
// nothing (renamed or removed route).
func TestOrgIsolationFlatRoutes_EveryFlatRouteIsClassified(t *testing.T) {
	s := buildDriftTestServer(t)
	routes := chiRouteSet(t, s.router)

	used := make([]bool, len(flatRouteFamilies))
	var unclassified []string
	for path, methods := range routes {
		if strings.Contains(path, "{org_id}") {
			continue
		}
		norm := flatNormalize(path)
		for method := range methods {
			method = strings.ToUpper(method)
			found := false
			for i, fam := range flatRouteFamilies {
				if fam.matches(method, norm) {
					used[i] = true
					found = true
					break
				}
			}
			if !found {
				unclassified = append(unclassified, method+" "+path)
			}
		}
	}
	sort.Strings(unclassified)
	if len(unclassified) > 0 {
		t.Errorf("%d route(s) without {org_id} are not classified in flatRouteFamilies.\n"+
			"Such a route is gated by a permission only: its handler must load the row it acts on and\n"+
			"answer the route's own 404 when the row belongs to another organization (Server.rowOrgAccess,\n"+
			"orgread, or a membership check on the row's organization). Read the handler, add the guard, add a\n"+
			"case to the matching org_isolation_*_integration_test.go, then add the route here:\n  %s",
			len(unclassified), strings.Join(unclassified, "\n  "))
	}
	for i, fam := range flatRouteFamilies {
		if !used[i] {
			t.Errorf("flatRouteFamilies entry %q %q matches no registered route (renamed or removed?)", fam.method, fam.path)
		}
		if fam.how == "" || strings.TrimSpace(fam.note) == "" {
			t.Errorf("flatRouteFamilies entry %q %q needs a how and a note", fam.method, fam.path)
		}
	}
}
