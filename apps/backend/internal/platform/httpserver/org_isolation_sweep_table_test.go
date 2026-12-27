package httpserver

// org_isolation_sweep_table_test.go — the data half of the organization
// isolation sweep (SEC-2) and the coverage guard that keeps it complete.
//
// THE CLASS. A route with {org_id} in its path plus a child id ({event_id},
// {session_id}, {channel_id}, {id}, ...) is gated twice by the router: a
// permission (RBAC) and "is the caller a member of {org_id}". Neither proves
// that the CHILD belongs to {org_id}. The permission checker unions the roles
// of ALL a caller's memberships and every organization API key carries the
// scopes it was issued with, so an owner of organization B holds feed_token.*,
// inventory.*, session.update, ... and, without a third check, reaches
// organization A's rows by their UUIDs (which the public feeds and hosted pages
// publish). Every such handler must verify that the child's organization is the
// path organization and answer the route's own 404 when it is not.
//
// The sweep (org_isolation_sweep_integration_test.go) calls each hole as the
// attacker (an org-B owner, an org-B manager, an org-B API key) with org A's
// ids under /v1/organizations/<B>/... and proves A's rows did not move. This
// untagged file holds the table and the guard:
//
//   - sweepRows is the table. Add a row for every new route of the class.
//   - TestOrgIsolationCoverage_EveryOrgChildRouteIsSwept walks the real router
//     and FAILS when a route containing {org_id} plus another path parameter is
//     neither in sweepRows nor in orgIsolationAuditedSafe below.
//   - orgIsolationAuditedSafe lists the routes audited safe, grouped by the
//     package that guards them. An entry is a promise that the handler checks
//     the child's organization; say HOW in the group comment.

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// sweepIDs names the rows a sweep request is built from. In the attack run
// Org is the attacker's organization (B) while every other id belongs to the
// victim (A); in the control run all of them belong to Org.
type sweepIDs struct {
	Org        uuid.UUID // {org_id} of the path
	OwnVenue   uuid.UUID // a venue of Org (create-session body)
	EventOther uuid.UUID // an event of Org (event/session mismatch rows)

	Event    uuid.UUID
	Session1 uuid.UUID // GA session: ledger, tier, places, allocation, issuance
	Session2 uuid.UUID // empty GA session: seating bind target
	Session3 uuid.UUID // seated session: block/unblock target
	Session4 uuid.UUID // CRUD session with a paid order and a contact e-mail
	Tier     uuid.UUID
	Channel  uuid.UUID

	FeedToken   uuid.UUID
	Alloc       uuid.UUID
	Issuance    uuid.UUID
	PlanVersion uuid.UUID
	PlanVenue   uuid.UUID // the venue of PlanVersion's plan (not verified)
	PartnerOrg  uuid.UUID // partner of Alloc
	SalesLink   uuid.UUID // a tracked sales link of the event (QL-4)

	// A hall plan intake of the world's venue (spec 64): in review with draft
	// 1 (a source SVG), one source file and one open question of that draft.
	Intake         uuid.UUID
	IntakeSource   uuid.UUID
	IntakeQuestion uuid.UUID
}

// sweepRow is one hole x one method.
type sweepRow struct {
	hole  string // H3..H8, SUSPECT
	name  string
	route string // "METHOD /v1/..." exactly as the router registers it
	perm  string // permission the route's gate asks for
	path  func(id sweepIDs) string
	body  func(id sweepIDs) string
	// attackOnly rows have no meaningful control run (they mix the caller's
	// event with the victim's session).
	attackOnly bool
	// controlStatus is the status the control run must NOT be refused with;
	// zero means "any 2xx".
	controlStatus int
	// alsoPerm is a second permission the route asks in the same
	// organization ("" for none); a caller who lacks it is refused 403 too.
	alsoPerm string
}

// lacksAny reports whether a caller lacks one of the row's permissions.
func (r sweepRow) lacksAny(lacks func(string) bool) bool {
	return lacks(r.perm) || (r.alsoPerm != "" && lacks(r.alsoPerm))
}

func orgPath(id sweepIDs) string { return "/v1/organizations/" + id.Org.String() }

func sessionBase(id sweepIDs, event, session uuid.UUID) string {
	return orgPath(id) + "/events/" + event.String() + "/sessions/" + session.String()
}

func qtyBody(_ sweepIDs) string { return `{"quantity":5}` }

func futureTime(hours int) string {
	return time.Now().UTC().Add(time.Duration(hours) * time.Hour).Truncate(time.Hour).Format(time.RFC3339)
}

// sweepRows is the table. Order matters only for readability.
func sweepRows() []sweepRow {
	const inv = "/v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/inventory"
	rows := []sweepRow{
		// ── H3 feed tokens: {channel_id} is not tied to {org_id}; the raw token is returned.
		{hole: "H3", name: "feed tokens list", route: "GET /v1/organizations/{org_id}/channels/{channel_id}/feed-tokens", perm: "feed_token.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/channels/" + id.Channel.String() + "/feed-tokens" }},
		{hole: "H3", name: "feed token mint", route: "POST /v1/organizations/{org_id}/channels/{channel_id}/feed-tokens", perm: "feed_token.create",
			path:          func(id sweepIDs) string { return orgPath(id) + "/channels/" + id.Channel.String() + "/feed-tokens" },
			body:          func(_ sweepIDs) string { return `{"label":"sweep"}` },
			controlStatus: 201},
		{hole: "H3", name: "feed token get", route: "GET /v1/organizations/{org_id}/channels/{channel_id}/feed-tokens/{id}", perm: "feed_token.read",
			path: func(id sweepIDs) string {
				return orgPath(id) + "/channels/" + id.Channel.String() + "/feed-tokens/" + id.FeedToken.String()
			}},
		{hole: "H3", name: "feed token revoke", route: "DELETE /v1/organizations/{org_id}/channels/{channel_id}/feed-tokens/{id}", perm: "feed_token.delete",
			path: func(id sweepIDs) string {
				return orgPath(id) + "/channels/" + id.Channel.String() + "/feed-tokens/" + id.FeedToken.String()
			},
			controlStatus: 200},

		// ── H4 inventory ledger: {event_id}/{session_id} are not tied to {org_id}.
		{hole: "H4", name: "inventory list", route: "GET " + inv, perm: "inventory.read",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session1) + "/inventory" }},
		{hole: "H4", name: "inventory init", route: "POST " + inv, perm: "inventory.reserve",
			path:          func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session2) + "/inventory" },
			body:          func(_ sweepIDs) string { return `{"capacity_total":1}` },
			controlStatus: 201},
		{hole: "H4", name: "inventory reserve", route: "POST " + inv + "/reserve", perm: "inventory.reserve",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session1) + "/inventory/reserve" }, body: qtyBody},
		{hole: "H4", name: "inventory release", route: "POST " + inv + "/release", perm: "inventory.release",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session1) + "/inventory/release" }, body: qtyBody},
		{hole: "H4", name: "inventory confirm", route: "POST " + inv + "/confirm", perm: "inventory.confirm",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session1) + "/inventory/confirm" }, body: qtyBody},
		// The same five with the caller's OWN event and the victim's session: the
		// session must belong to the path event, not only to the path organization.
		{hole: "H4", name: "inventory list (own event, foreign session)", route: "GET " + inv, perm: "inventory.read", attackOnly: true,
			path: func(id sweepIDs) string { return sessionBase(id, id.EventOther, id.Session1) + "/inventory" }},
		{hole: "H4", name: "inventory reserve (own event, foreign session)", route: "POST " + inv + "/reserve", perm: "inventory.reserve", attackOnly: true,
			path: func(id sweepIDs) string { return sessionBase(id, id.EventOther, id.Session1) + "/inventory/reserve" }, body: qtyBody},
		{hole: "H4", name: "inventory release (own event, foreign session)", route: "POST " + inv + "/release", perm: "inventory.release", attackOnly: true,
			path: func(id sweepIDs) string { return sessionBase(id, id.EventOther, id.Session1) + "/inventory/release" }, body: qtyBody},
		{hole: "H4", name: "inventory confirm (own event, foreign session)", route: "POST " + inv + "/confirm", perm: "inventory.confirm", attackOnly: true,
			path: func(id sweepIDs) string { return sessionBase(id, id.EventOther, id.Session1) + "/inventory/confirm" }, body: qtyBody},

		// ── H5 external allocations: {org_id} is the PARTNER; session/tier come from the body.
		{hole: "H5", name: "allocation get", route: "GET /v1/organizations/{org_id}/external-allocations/{id}", perm: "allocation.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/external-allocations/" + id.Alloc.String() }},
		{hole: "H5", name: "allocation patch", route: "PATCH /v1/organizations/{org_id}/external-allocations/{id}", perm: "allocation.update",
			path: func(id sweepIDs) string { return orgPath(id) + "/external-allocations/" + id.Alloc.String() },
			body: func(_ sweepIDs) string { return `{"status":"active"}` }},
		{hole: "H5", name: "allocation create (no category)", route: "POST /v1/organizations/{org_id}/external-allocations", perm: "allocation.create",
			path: func(id sweepIDs) string { return orgPath(id) + "/external-allocations" },
			body: func(id sweepIDs) string {
				return fmt.Sprintf(`{"session_id":%q,"quota_qty":3,"status":"active"}`, id.Session1)
			},
			controlStatus: 201},
		{hole: "H5", name: "allocation create (category)", route: "POST /v1/organizations/{org_id}/external-allocations", perm: "allocation.create",
			path: func(id sweepIDs) string { return orgPath(id) + "/external-allocations" },
			body: func(id sweepIDs) string {
				return fmt.Sprintf(`{"session_id":%q,"tier_id":%q,"quota_qty":3,"status":"active"}`, id.Session1, id.Tier)
			},
			controlStatus: 201},

		// ── H6 complimentary tickets: session/tier come from the body; the get ignores {org_id}.
		{hole: "H6", name: "complimentary issue", route: "POST /v1/organizations/{org_id}/complimentary", perm: "complimentary.issue",
			path: func(id sweepIDs) string { return orgPath(id) + "/complimentary" },
			body: func(id sweepIDs) string {
				return fmt.Sprintf(`{"session_id":%q,"tier_id":%q,"qty":1,"recipients":["sweep-victim@example.test"],"batch_id":%q}`,
					id.Session1, id.Tier, "sweep-"+uuid.NewString())
			},
			controlStatus: 201},
		{hole: "H6", name: "complimentary get", route: "GET /v1/organizations/{org_id}/complimentary/{id}", perm: "complimentary.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/complimentary/" + id.Issuance.String() }},

		// ── H7 session CRUD: {event_id} is not tied to {org_id}.
		{hole: "H7", name: "session list", route: "GET /v1/organizations/{org_id}/events/{event_id}/sessions", perm: "session.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/events/" + id.Event.String() + "/sessions" }},
		{hole: "H7", name: "session get", route: "GET /v1/organizations/{org_id}/events/{event_id}/sessions/{id}", perm: "session.read",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session4) }},
		{hole: "H7", name: "session create", route: "POST /v1/organizations/{org_id}/events/{event_id}/sessions", perm: "session.create",
			path: func(id sweepIDs) string { return orgPath(id) + "/events/" + id.Event.String() + "/sessions" },
			body: func(id sweepIDs) string {
				return fmt.Sprintf(`{"venue_id":%q,"start_at":%q,"end_at":%q,"status":"draft","currency":"EUR","capacity_override":10}`,
					id.OwnVenue, futureTime(24*40), futureTime(24*40+2))
			},
			controlStatus: 201},
		{hole: "H7", name: "session cancel (patch)", route: "PATCH /v1/organizations/{org_id}/events/{event_id}/sessions/{id}", perm: "session.update",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session4) },
			body: func(_ sweepIDs) string { return `{"status":"cancelled"}` }},
		{hole: "H7", name: "session move (patch)", route: "PATCH /v1/organizations/{org_id}/events/{event_id}/sessions/{id}", perm: "session.update",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session4) },
			body: func(_ sweepIDs) string {
				return fmt.Sprintf(`{"start_at":%q,"end_at":%q}`, futureTime(24*50), futureTime(24*50+2))
			}},
		{hole: "H7", name: "session delete", route: "DELETE /v1/organizations/{org_id}/events/{event_id}/sessions/{id}", perm: "session.delete",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session4) }},
		// Control for the pre-existing event scoping of the get: the caller's own event
		// with the victim's session was already a 404 and must stay one.
		{hole: "H7", name: "session get (own event, foreign session)", route: "GET /v1/organizations/{org_id}/events/{event_id}/sessions/{id}", perm: "session.read", attackOnly: true,
			path: func(id sweepIDs) string { return sessionBase(id, id.EventOther, id.Session4) }},

		// -- Session sales state (migration 0183): {session_id} is checked
		// against the path organization (GetSalesStateSessionScope, and the
		// row lock in salesstate.Change). The control PUT asks for "open",
		// which the session already has, so it writes nothing and leaves the
		// session sellable for the rows after it.
		{hole: "SST", name: "session sales state get", route: "GET /v1/organizations/{org_id}/sessions/{session_id}/sales-state", perm: "session.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/sessions/" + id.Session1.String() + "/sales-state" }},
		{hole: "SST", name: "session sales state history", route: "GET /v1/organizations/{org_id}/sessions/{session_id}/sales-state/history", perm: "session.read",
			path: func(id sweepIDs) string {
				return orgPath(id) + "/sessions/" + id.Session1.String() + "/sales-state/history"
			}},
		{hole: "SST", name: "session sales state set", route: "PUT /v1/organizations/{org_id}/sessions/{session_id}/sales-state", perm: "session.update",
			path: func(id sweepIDs) string { return orgPath(id) + "/sessions/" + id.Session1.String() + "/sales-state" },
			body: func(_ sweepIDs) string { return `{"state":"open"}` }},

		// ── Smart price presets (spec 51 §4.2): the handler reads the session's
		// event with loadBundleSource, which compares its organization to
		// {org_id}. The writes are attack-only: a control run would really
		// change the session's prices.
		{hole: "SMP", name: "smart price list", route: "GET /v1/organizations/{org_id}/sessions/{session_id}/smart-price", perm: "tier.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/sessions/" + id.Session1.String() + "/smart-price" }},
		{hole: "SMP", name: "smart price preview", route: "POST /v1/organizations/{org_id}/sessions/{session_id}/smart-price/preview", perm: "tier.update",
			attackOnly: true,
			path: func(id sweepIDs) string {
				return orgPath(id) + "/sessions/" + id.Session1.String() + "/smart-price/preview"
			},
			body: func(id sweepIDs) string {
				return fmt.Sprintf(`{"tier_ids":[%q],"kind":"by_days","step_percent":10,"every":7,"cap_percent":50}`, id.Tier)
			}},
		{hole: "SMP", name: "smart price enable", route: "POST /v1/organizations/{org_id}/sessions/{session_id}/smart-price", perm: "tier.update",
			attackOnly: true,
			path:       func(id sweepIDs) string { return orgPath(id) + "/sessions/" + id.Session1.String() + "/smart-price" },
			body: func(id sweepIDs) string {
				return fmt.Sprintf(`{"tier_ids":[%q],"kind":"by_days","step_percent":10,"every":7,"cap_percent":50}`, id.Tier)
			}},
		{hole: "SMP", name: "smart price stop", route: "POST /v1/organizations/{org_id}/sessions/{session_id}/smart-price/{rule_id}/stop", perm: "tier.update",
			attackOnly: true,
			path: func(id sweepIDs) string {
				return orgPath(id) + "/sessions/" + id.Session1.String() + "/smart-price/" + id.Tier.String() + "/stop"
			}},

		// ── H8 seating bind and seat block/unblock: only the path organization was checked.
		{hole: "H8", name: "seating bind", route: "POST /v1/organizations/{org_id}/events/{event_id}/sessions/{id}/seating", perm: "event_session.assign_seating_plan",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session2) + "/seating" },
			body: func(id sweepIDs) string {
				return fmt.Sprintf(`{"seating_plan_version_id":%q,"admission_mode":"general_admission","category_tier_map":{},"auto_create_tiers":true}`, id.PlanVersion)
			}},
		{hole: "H8", name: "seat block", route: "PATCH /v1/organizations/{org_id}/events/{event_id}/sessions/{id}/seats", perm: "session.seats.manage",
			path: func(id sweepIDs) string { return sessionBase(id, id.Event, id.Session3) + "/seats" },
			body: func(_ sweepIDs) string { return `{"action":"block","seat_keys":["S|A|1","S|A|2"]}` }},
		// Spec 64 §3.4: the templates of a venue the path organization neither
		// owns nor may use (not verified) are not listed.
		{hole: "V64", name: "venue plan templates", route: "GET /v1/organizations/{org_id}/venues/{venue_id}/plan-templates", perm: "seating_plan.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/venues/" + id.PlanVenue.String() + "/plan-templates" }},

		// -- Spec 64 hall plan intakes (hvenueplan): the intake is read by
		// (id, org_id) and its files and drafts by (child, intake), so a foreign
		// intake is 404 before anything else (an API key is refused only after
		// that). The create row names a venue of A that is not verified.
		{hole: "VPI", name: "plan intake create on a foreign venue", route: "POST /v1/organizations/{org_id}/venues/{venue_id}/plan-intakes", perm: "seating_plan.create",
			path:       func(id sweepIDs) string { return orgPath(id) + "/venues/" + id.PlanVenue.String() + "/plan-intakes" },
			body:       func(_ sweepIDs) string { return `{}` },
			attackOnly: true},
		{hole: "VPI", name: "plan intake get", route: "GET /v1/organizations/{org_id}/plan-intakes/{intake_id}", perm: "seating_plan.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/plan-intakes/" + id.Intake.String() }},
		{hole: "VPI", name: "plan intake source", route: "GET /v1/organizations/{org_id}/plan-intakes/{intake_id}/sources/{source_id}", perm: "seating_plan.read",
			path: func(id sweepIDs) string {
				return orgPath(id) + "/plan-intakes/" + id.Intake.String() + "/sources/" + id.IntakeSource.String()
			}},
		{hole: "VPI", name: "plan intake draft svg", route: "GET /v1/organizations/{org_id}/plan-intakes/{intake_id}/drafts/{n}/svg", perm: "seating_plan.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/plan-intakes/" + id.Intake.String() + "/drafts/1/svg" }},
		{hole: "VPI", name: "plan intake answers", route: "POST /v1/organizations/{org_id}/plan-intakes/{intake_id}/answers", perm: "seating_plan.create",
			path: func(id sweepIDs) string { return orgPath(id) + "/plan-intakes/" + id.Intake.String() + "/answers" },
			body: func(id sweepIDs) string {
				return fmt.Sprintf(`{"draft":1,"answers":[{"question_id":%q,"answer":"left_to_right"}]}`, id.IntakeQuestion)
			}},
		{hole: "VPI", name: "plan intake corrections text", route: "POST /v1/organizations/{org_id}/plan-intakes/{intake_id}/corrections-text", perm: "seating_plan.create",
			path: func(id sweepIDs) string {
				return orgPath(id) + "/plan-intakes/" + id.Intake.String() + "/corrections-text"
			},
			body: func(_ sweepIDs) string { return `{"draft":1,"text":"Row 5 has 22 seats"}` }},
		{hole: "VPI", name: "plan intake escalate", route: "POST /v1/organizations/{org_id}/plan-intakes/{intake_id}/escalate", perm: "seating_plan.create",
			path: func(id sweepIDs) string { return orgPath(id) + "/plan-intakes/" + id.Intake.String() + "/escalate" },
			body: func(_ sweepIDs) string { return `{"text":"please help"}` }},
		{hole: "VPI", name: "plan intake cancel", route: "POST /v1/organizations/{org_id}/plan-intakes/{intake_id}/cancel", perm: "seating_plan.create",
			path: func(id sweepIDs) string { return orgPath(id) + "/plan-intakes/" + id.Intake.String() + "/cancel" }},
		{hole: "VPI", name: "plan intake approve", route: "POST /v1/organizations/{org_id}/plan-intakes/{intake_id}/approve", perm: "seating_plan.create",
			path: func(id sweepIDs) string { return orgPath(id) + "/plan-intakes/" + id.Intake.String() + "/approve" },
			body: func(_ sweepIDs) string { return `{"draft":1}` }},

		// -- QL-4 sales links: {id} is a link; every query is scoped by (id, org_id).
		{hole: "QL4", name: "sales link get", route: "GET /v1/organizations/{org_id}/sales-links/{id}", perm: "sales_link.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/sales-links/" + id.SalesLink.String() }},
		{hole: "QL4", name: "sales link stats", route: "GET /v1/organizations/{org_id}/sales-links/{id}/stats", perm: "sales_link.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/sales-links/" + id.SalesLink.String() + "/stats" }},
		{hole: "QL5", name: "sales link qr", route: "GET /v1/organizations/{org_id}/sales-links/{id}/qr", perm: "sales_link.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/sales-links/" + id.SalesLink.String() + "/qr" }},
		{hole: "QL4", name: "sales link archive (patch)", route: "PATCH /v1/organizations/{org_id}/sales-links/{id}", perm: "sales_link.manage",
			path: func(id sweepIDs) string { return orgPath(id) + "/sales-links/" + id.SalesLink.String() },
			body: func(_ sweepIDs) string { return `{"status":"archived"}` }},
		{hole: "QL4", name: "sales link retarget (patch)", route: "PATCH /v1/organizations/{org_id}/sales-links/{id}", perm: "sales_link.manage",
			path: func(id sweepIDs) string { return orgPath(id) + "/sales-links/" + id.SalesLink.String() },
			body: func(_ sweepIDs) string { return `{"label":"hijacked","target":{"kind":"org_page"}}` }},

		// -- S71 the goods an event sells with its tickets: {event_id} is tied to
		// {org_id} by the shop service (EventInOrg / LockEventInOrg). Organization B
		// has the shop module, so the PUT reaches the event check. The world's
		// event offers one product, so the control's empty-list version is stale:
		// its 409 event_shop.changed proves the own event passed the check and
		// nothing was cleared.
		{hole: "S71", name: "event shop offers get", route: "GET /v1/organizations/{org_id}/events/{event_id}/shop-offers",
			perm: "event.update", alsoPerm: "shop.read",
			path: func(id sweepIDs) string { return orgPath(id) + "/events/" + id.Event.String() + "/shop-offers" }},
		{hole: "S71", name: "event shop offers replace", route: "PUT /v1/organizations/{org_id}/events/{event_id}/shop-offers",
			perm: "event.update", alsoPerm: "shop.read",
			path:          func(id sweepIDs) string { return orgPath(id) + "/events/" + id.Event.String() + "/shop-offers" },
			body:          func(_ sweepIDs) string { return `{"offers":[],"version":"0.0"}` },
			controlStatus: 409},
	}
	return rows
}

// sweepRouteSet is the set of "METHOD route" keys of sweepRows.
func sweepRouteSet() map[string]bool {
	out := map[string]bool{}
	for _, r := range sweepRows() {
		out[r.route] = true
	}
	return out
}

// orgIsolationAuditedSafe lists the routes of the class that were READ and found
// to verify the child's organization (audit of master 4fbf2ff, 2026-10-10). Each
// group says which guard does it. A new route does NOT belong here unless its
// handler really loads the child and compares its organization to {org_id}; if
// in doubt add a sweepRows entry instead — a failing row is cheaper than a leak.
var orgIsolationAuditedSafe = map[string]string{
	// Staff invitations (spec 46, INV-02, hinvitations): issue and list load the
	// session with GetInvitationSessionTarget and compare its organization;
	// cancel loads the order with GetInvitationOrder(order_id, org_id).
	// staff_invitations_inv02_integration_test.go drives a foreign org and expects 404.
	"GET /v1/organizations/{org_id}/sessions/{session_id}/invitations": "invitations",
	// The organization-wide list (INV-05) selects orders by org_id in SQL;
	// staff_invitations_inv05_integration_test.go drives a foreign org.
	"GET /v1/organizations/{org_id}/invitations":                        "invitations",
	"POST /v1/organizations/{org_id}/sessions/{session_id}/invitations": "invitations",
	"POST /v1/organizations/{org_id}/invitations/{order_id}/cancel":     "invitations",
	"POST /v1/organizations/{org_id}/invitations/{order_id}/resend":     "invitations",
	"GET /v1/organizations/{org_id}/invitations/{order_id}/tickets.pdf": "invitations",
	// Bulk invitations (INV-06): the upload loads the session and compares its
	// organization; a batch is read by (id, org_id).
	"POST /v1/organizations/{org_id}/sessions/{session_id}/invitation-batches": "invitations",
	"GET /v1/organizations/{org_id}/invitation-batches/{id}":                   "invitations",
	"GET /v1/organizations/{org_id}/invitation-batches/{id}/result.csv":        "invitations",
	// Merchandise shop (spec 47, migration 0172): internal/platform/shop loads
	// every product and order by (id, org_id) and answers the route's own 404;
	// a page is keyed by (org_id, slug), a picture's media must be the
	// organization's own. shop_integration_test.go TestShop_OrganizationIsolation,
	// shop_parity_integration_test.go (the note and the repeat e-mail answer 404 for another organization),
	// shop_third_pass_integration_test.go (resolve answers 404 for another organization's order).
	"DELETE /v1/organizations/{org_id}/shop/pages/{slug}":                                  "shop",
	"DELETE /v1/organizations/{org_id}/shop/products/{product_id}":                         "shop",
	"DELETE /v1/organizations/{org_id}/shop/products/{product_id}/images/{media_id}":       "shop",
	"GET /v1/organizations/{org_id}/shop/orders/{order_id}":                                "shop",
	"GET /v1/organizations/{org_id}/shop/orders/{order_id}/courier-text":                   "shop",
	"GET /v1/organizations/{org_id}/shop/products/{product_id}":                            "shop",
	"PATCH /v1/organizations/{org_id}/shop/orders/{order_id}":                              "shop",
	"PATCH /v1/organizations/{org_id}/shop/products/{product_id}":                          "shop",
	"POST /v1/organizations/{org_id}/shop/orders/{order_id}/cancel":                        "shop",
	"POST /v1/organizations/{org_id}/shop/orders/{order_id}/refund":                        "shop",
	"POST /v1/organizations/{org_id}/shop/orders/{order_id}/resend-email":                  "shop",
	"POST /v1/organizations/{org_id}/shop/orders/{order_id}/resolve":                       "shop",
	"POST /v1/organizations/{org_id}/shop/orders/{order_id}/ship":                          "shop",
	"POST /v1/organizations/{org_id}/shop/orders/{order_id}/fulfillment":                   "shop",
	"POST /v1/organizations/{org_id}/shop/products/{product_id}/images":                    "shop",
	"PUT /v1/organizations/{org_id}/shop/pages/{slug}":                                     "shop",
	"PUT /v1/organizations/{org_id}/shop/products/{product_id}/variants":                   "shop",
	"GET /v1/organizations/{org_id}/shop/promo-batches/{batch_id}/codes.csv":               "shop.PromoBatchCodes: GetPromoBatch and the code query filter on org_id",
	"POST /v1/organizations/{org_id}/shop/promo-batches/{batch_id}/deactivate":             "shop.DeactivatePromoBatch: scoped UPDATE, then GetPromoBatch by (org_id, id)",
	"GET /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}":                "shop.GetCounterPromo: SELECT by (org_id, id)",
	"PATCH /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}":              "shop.PatchCounterPromo: SELECT ... FOR UPDATE by (org_id, id); excluded batches checked against org_id",
	"POST /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}/codes/preview": "shop.PreviewCounterPromoCodes: getCounterPromo by (org_id, id) before any read of codes",
	"POST /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}/codes":         "shop.SaveCounterPromoCodes: SELECT ... FOR UPDATE by (org_id, id) before the insert",
	"GET /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}/codes/issued":   "shop.IssuedCounterPromoCodes: GetCounterPromo by (org_id, id) and the code query filters on org_id",
	"DELETE /v1/organizations/{org_id}/shop/sales/{sale_id}":                               "shop.readSale and scoped DELETE",
	"GET /v1/organizations/{org_id}/shop/sales/{sale_id}":                                  "shop.readSale",
	"GET /v1/organizations/{org_id}/shop/sales/{sale_id}/preview":                          "shop.PreviewSale scopes the sale and products to org_id",
	"PATCH /v1/organizations/{org_id}/shop/sales/{sale_id}":                                "shop.readSale and scoped UPDATE",
	"POST /v1/organizations/{org_id}/shop/sales/{sale_id}/duplicate":                       "shop.readSale scopes the source to org_id",
	"POST /v1/organizations/{org_id}/shop/sales/{sale_id}/publish":                         "shop.readSale and scoped UPDATE",
	"POST /v1/organizations/{org_id}/shop/sales/{sale_id}/stop":                            "shop.readSale and scoped UPDATE",

	// Shop subscription (spec 73 §9, stage S8a): hshop/subscriptions_org*.go
	// load every plan, subscription, cycle and charge by (id, org_id) and
	// answer 404 for another organization's (TestSubscriptionOrg_ForeignOrg404).
	"GET /v1/organizations/{org_id}/shop/subscription-plans/{plan_id}":                                    "shop subscription",
	"PATCH /v1/organizations/{org_id}/shop/subscription-plans/{plan_id}":                                  "shop subscription",
	"GET /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}":                                 "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cancel":                         "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/pause":                          "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/resume":                         "shop subscription",
	"PUT /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/items":                           "shop subscription",
	"PUT /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/address":                         "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/skip":         "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/pay-link":     "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/retry":        "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscriptions/{subscription_id}/cycles/{cycle_id}/replace-item": "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscription-charges/{charge_id}/resolve":                       "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscription-charges/{charge_id}/mark-not-sent":                 "shop subscription",
	"POST /v1/organizations/{org_id}/shop/subscription-charges/{charge_id}/acknowledge-refund":            "shop subscription",

	// HandlePrivacy filters by event ID and organization for both operations.
	// TestScannerEventPrivacy exercises a foreign event for both paths.
	"GET /v1/organizations/{org_id}/scanner/events/{event_id}/privacy": "HandlePrivacy",
	"PUT /v1/organizations/{org_id}/scanner/events/{event_id}/privacy": "HandlePrivacy",

	// hcatalog tiers, price schedules, bulk pricing: requireSessionInOrg
	// (hcatalog/tier_org.go, EC-15) and requireEventInOrg; tier_org_isolation_integration_test.go.
	"DELETE /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}":             "tiers",
	"GET /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers":                     "tiers",
	"GET /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}":                "tiers",
	"GET /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}/price-schedule": "tiers",
	"PATCH /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}":              "tiers",
	"POST /v1/organizations/{org_id}/events/{event_id}/sessions/pricing-bulk":                          "tiers",
	"POST /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers":                    "tiers",
	"PUT /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/tiers/{id}/price-schedule": "tiers",

	// S1e seat-layout allocator (seat_layout_shims.go): requireSessionInPathOrg
	// before the handler; seat_layout_suggest_integration_test.go drives a
	// foreign session and expects 404.
	"GET /v1/organizations/{org_id}/sessions/{session_id}/seat-layout/algorithms": "seat layout",
	"POST /v1/organizations/{org_id}/sessions/{session_id}/seat-layout/suggest":   "seat layout",
	// S1d saved layouts and plan annotations (seating_layout_store_shims.go):
	// the shim checks the membership of the path organization; hseating then
	// loads the plan (the organization's own, or shared) and every layout
	// query is scoped by (id, org_id, plan_id); the apply route also runs
	// requireSessionInPathOrg and reads the layout by (id, org_id).
	// Covered by TestS1d_LayoutRoutesStayInsideTheOrganization.
	"GET /v1/organizations/{org_id}/seating-plans/{plan_id}/layouts":                "seat layouts",
	"POST /v1/organizations/{org_id}/seating-plans/{plan_id}/layouts":               "seat layouts",
	"GET /v1/organizations/{org_id}/seating-plans/{plan_id}/layouts/{layout_id}":    "seat layouts",
	"PATCH /v1/organizations/{org_id}/seating-plans/{plan_id}/layouts/{layout_id}":  "seat layouts",
	"DELETE /v1/organizations/{org_id}/seating-plans/{plan_id}/layouts/{layout_id}": "seat layouts",
	"GET /v1/organizations/{org_id}/seating-plans/{plan_id}/annotations":            "seat layouts",
	"PATCH /v1/organizations/{org_id}/seating-plans/{plan_id}/annotations":          "seat layouts",
	"POST /v1/organizations/{org_id}/sessions/{session_id}/layouts/apply":           "seat layouts",
	// hcatalog test letter of the event's own text (task 7-1,
	// event_email_note.go): requireEventInOrg runs before anything is read or
	// queued. event_email_note_integration_test.go drives a foreign event.
	"POST /v1/organizations/{org_id}/events/{event_id}/email-note/test": "event email note",
	// hbilling.ChargesHandler (task B2-6): eventInOrg compares events.org_id with the
	// path organization (404 billing.event_not_found otherwise) and every charge query
	// filters billable_events.org_id; billing_charges_integration_test.go drives a foreign event.
	"GET /v1/organizations/{org_id}/billing/events/{event_id}/summary":                  "billing charges",
	"GET /v1/organizations/{org_id}/billing/account-invoices/{invoice_id}":              "billing account invoices: loaded and compared with the path org, 404 otherwise",
	"POST /v1/organizations/{org_id}/billing/account-invoices/{invoice_id}/pay-by-card": "billing account invoices: loaded and compared with the path org, 404 otherwise",
	"POST /v1/organizations/{org_id}/billing/packs/{pack_id}/order":                     "a pack is a platform price-list row; the account is the path org's own",

	// hcatalog event gallery and videos (task 1-2a, event_materials.go):
	// materialsPrep runs requireEventInOrg first and every query is scoped by
	// (id, event_id). event_materials_integration_test.go drives a foreign event.
	"DELETE /v1/organizations/{org_id}/events/{event_id}/media-items/{item_id}": "event materials",
	"DELETE /v1/organizations/{org_id}/events/{event_id}/videos/{video_id}":     "event materials",
	"GET /v1/organizations/{org_id}/events/{event_id}/media-items":              "event materials",
	"GET /v1/organizations/{org_id}/events/{event_id}/videos":                   "event materials",
	"PATCH /v1/organizations/{org_id}/events/{event_id}/media-items/{item_id}":  "event materials",
	"POST /v1/organizations/{org_id}/events/{event_id}/media-items":             "event materials",
	"POST /v1/organizations/{org_id}/events/{event_id}/videos":                  "event materials",
	"PUT /v1/organizations/{org_id}/events/{event_id}/media-items/order":        "event materials",
	"PUT /v1/organizations/{org_id}/events/{event_id}/videos/order":             "event materials",

	// hcatalog events, artists, contact, promoter link, status, delete impact:
	// requireEventInOrg or a query scoped by (id, org_id).
	"DELETE /v1/organizations/{org_id}/events/{id}":                  "events",
	"DELETE /v1/organizations/{org_id}/events/{id}/artists/{aid}":    "events",
	"GET /v1/organizations/{org_id}/events/{event_id}/delete-impact": "events",
	// hpagestats and hexport page-stats (task 2-3): GetEventPageStatsHeader is
	// scoped by (event id, org id) and answers pgx.ErrNoRows for a foreign
	// event (404 event.not_found); every counter query is keyed by the event
	// id it returned. TestPageStats_OrganizerReadStaysInsideTheOrganization.
	// hreferral (spec 52, RF-3): every route loads the event with
	// GetEventOrgForMaterials and compares it with the path organization
	// (a foreign or unknown event is 404 event.not_found); every query then
	// filters by that organization. Driven by TestReferralRoutes_* .
	"GET /v1/organizations/{org_id}/events/{event_id}/referral-program":         "hreferral",
	"PUT /v1/organizations/{org_id}/events/{event_id}/referral-program":         "hreferral",
	"POST /v1/organizations/{org_id}/events/{event_id}/referral-program/pause":  "hreferral",
	"POST /v1/organizations/{org_id}/events/{event_id}/referral-program/resume": "hreferral",
	"POST /v1/organizations/{org_id}/events/{event_id}/referral-program/end":    "hreferral",
	"GET /v1/organizations/{org_id}/events/{event_id}/referral-program/summary": "hreferral",
	"GET /v1/organizations/{org_id}/events/{event_id}/referral-rewards":         "hreferral",
	"GET /v1/organizations/{org_id}/events/{event_id}/page-stats":               "hpagestats",
	"GET /v1/organizations/{org_id}/events/{event_id}/page-stats.csv":           "hpagestats",
	// hsalesfunnel (spec 50 A7): GetEventPageStatsHeader is keyed by (event, org)
	// and answers the route's own 404 for an event of another organization.
	"GET /v1/organizations/{org_id}/events/{event_id}/funnel": "hsalesfunnel",
	// hsalesfunnel outbound clicks (spec 63, L-10): the same
	// GetEventPageStatsHeader(event, org) gate, 404 event.not_found for a
	// foreign event; every click query is keyed by (event, org).
	"GET /v1/organizations/{org_id}/events/{event_id}/outbound-clicks": "hsalesfunnel",
	// himports.HandleEventBundleRead (task 3-2): GetEventRaw, then the event's
	// organization must equal the path organization (404 event.not_found).
	// TestEventBundleRead_OrganizationBoundary drives a foreign, unknown and
	// deleted event and a foreign organization.
	"GET /v1/organizations/{org_id}/events/{event_id}/event-bundle": "himports",
	"GET /v1/organizations/{org_id}/events/{id}/artists":            "events",
	"PATCH /v1/organizations/{org_id}/events/{id}":                  "events",
	"PATCH /v1/organizations/{org_id}/events/{id}/artists/{aid}":    "events",
	"POST /v1/organizations/{org_id}/events/{id}/artists":           "events",
	"POST /v1/organizations/{org_id}/events/{id}/status":            "events",
	"PUT /v1/organizations/{org_id}/events/{event_id}/contact":      "events",
	"PUT /v1/organizations/{org_id}/events/{id}/promoter":           "events",
	"PATCH /v1/organizations/{org_id}/promoters/{id}":               "promoters",
	// hcatalog tours (migration 0222, series.go): every query is keyed by
	// (series id, org id); a foreign tour is 404 series.not_found.
	"GET /v1/organizations/{org_id}/series/{series_id}":    "series",
	"PATCH /v1/organizations/{org_id}/series/{series_id}":  "series",
	"DELETE /v1/organizations/{org_id}/series/{series_id}": "series",
	// hcatalog tour photos and videos (migration 0255, series_materials.go):
	// seriesMaterialsPrep loads GetEventSeries(series, path org) first (404
	// series.not_found), and every child query is keyed by the series id.
	// TestSeriesMaterials_GatesAndOrganizationBoundary drives a foreign tour.
	"GET /v1/organizations/{org_id}/series/{series_id}/photos":                   "series materials",
	"POST /v1/organizations/{org_id}/series/{series_id}/photos":                  "series materials",
	"PUT /v1/organizations/{org_id}/series/{series_id}/photos/order":             "series materials",
	"PATCH /v1/organizations/{org_id}/series/{series_id}/photos/{item_id}":       "series materials",
	"DELETE /v1/organizations/{org_id}/series/{series_id}/photos/{item_id}":      "series materials",
	"GET /v1/organizations/{org_id}/series/{series_id}/videos":                   "series materials",
	"POST /v1/organizations/{org_id}/series/{series_id}/videos":                  "series materials",
	"PUT /v1/organizations/{org_id}/series/{series_id}/videos/order":             "series materials",
	"DELETE /v1/organizations/{org_id}/series/{series_id}/videos/{video_id}":     "series materials",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/change-impact":         "events (requireEventInOrg on the session's event)",
	"GET /v1/organizations/{org_id}/events/{event_id}/sessions/{id}/macs-export": "macs_export.go checks the session against event AND organization",

	// TestSessionHandovers exercises the session scope and scoped mutation targets.
	"GET /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/handovers":                              "handoverlist sessionScopeSQL",
	"GET /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/handovers/export.xlsx":                  "handoverlist sessionScopeSQL",
	"POST /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/handovers/search":                      "handoverlist sessionScopeSQL",
	"PUT /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/handovers/{source}/{target_id}":         "handoverlist lockShopOrderSQL and LockHandoverTicket",
	"POST /v1/organizations/{org_id}/events/{event_id}/sessions/{session_id}/handovers/{source}/{target_id}/unmark": "handoverlist lockShopOrderSQL and LockHandoverTicket",

	// hmaterials.ExtrasHandler (task 1-2b): every handler starts with scope(),
	// which loads the event and answers 404 event.not_found unless its
	// organization is the path organization; the child rows (link, photo) are
	// then read and written by (id, event_id), and a photo's media_id must be an
	// event_report object of the path organization. Covered by
	// TestEventMaterialsExtras_StayInsideTheOrganization (all routes, as an org-B owner).
	// htranslations: every handler loads the event with contenttranslate.LoadEventOriginal(org, event)
	// and answers 404 event.not_found; TestTranslations_ForeignEventIs404 covers all five.
	"GET /v1/organizations/{org_id}/events/{event_id}/translations":               "htranslations",
	"PUT /v1/organizations/{org_id}/events/{event_id}/translations/{locale}":      "htranslations",
	"DELETE /v1/organizations/{org_id}/events/{event_id}/translations/{locale}":   "htranslations",
	"POST /v1/organizations/{org_id}/events/{event_id}/translations/machine":      "htranslations",
	"PUT /v1/organizations/{org_id}/events/{event_id}/report-text":                "htranslations",
	"GET /v1/organizations/{org_id}/events/{event_id}/partner-links":              "hmaterials",
	"POST /v1/organizations/{org_id}/events/{event_id}/partner-links":             "hmaterials",
	"PUT /v1/organizations/{org_id}/events/{event_id}/partner-links/order":        "hmaterials",
	"PATCH /v1/organizations/{org_id}/events/{event_id}/partner-links/{link_id}":  "hmaterials",
	"DELETE /v1/organizations/{org_id}/events/{event_id}/partner-links/{link_id}": "hmaterials",
	"GET /v1/organizations/{org_id}/events/{event_id}/map-point":                  "hmaterials",
	"GET /v1/organizations/{org_id}/events/{event_id}/map-point/check":            "hmaterials",
	"PUT /v1/organizations/{org_id}/events/{event_id}/map-point":                  "hmaterials",
	"DELETE /v1/organizations/{org_id}/events/{event_id}/map-point":               "hmaterials",
	"GET /v1/organizations/{org_id}/events/{event_id}/photo-report":               "hmaterials",
	"POST /v1/organizations/{org_id}/events/{event_id}/photo-report":              "hmaterials",
	"PUT /v1/organizations/{org_id}/events/{event_id}/photo-report/order":         "hmaterials",
	"PATCH /v1/organizations/{org_id}/events/{event_id}/photo-report/{photo_id}":  "hmaterials",
	"DELETE /v1/organizations/{org_id}/events/{event_id}/photo-report/{photo_id}": "hmaterials",
	// Task 1-2c: HandleCopyMaterials starts with scope() (the target event of
	// the path organization) and then requires the SOURCE event to be a live
	// event of the same organization (404 event.not_found otherwise); the
	// copy statements filter the source rows by org_id too.
	// TestEventMaterialsCopy_StaysInsideTheOrganization drives both sides.
	"POST /v1/organizations/{org_id}/events/{event_id}/materials/copy-from/{source_event_id}": "hmaterials",

	// hcatalog channels CRUD, gateway credential, WordPress webhook: queries scoped by (id, org_id).
	"DELETE /v1/organizations/{org_id}/channels/{id}":                    "channels",
	"DELETE /v1/organizations/{org_id}/channels/{id}/gateway-credential": "channels",
	"DELETE /v1/organizations/{org_id}/channels/{id}/wp-webhook":         "channels",
	"GET /v1/organizations/{org_id}/channels/{id}":                       "channels",
	"GET /v1/organizations/{org_id}/channels/{id}/gateway-credential":    "channels",
	"GET /v1/organizations/{org_id}/channels/{id}/wp-webhook":            "channels",
	"PATCH /v1/organizations/{org_id}/channels/{id}":                     "channels",
	"PUT /v1/organizations/{org_id}/channels/{id}/gateway-credential":    "channels",
	"PUT /v1/organizations/{org_id}/channels/{id}/wp-webhook":            "channels",
	// Site hosts of a channel (spec 65 E3): GetSalesChannelByID(id, org_id) answers 404 first, then the replace is keyed by (channel_id, org_id).
	"GET /v1/organizations/{org_id}/channels/{id}/site-domains": "channels",
	"PUT /v1/organizations/{org_id}/channels/{id}/site-domains": "channels",
	// hseller: the channel is looked up among the PATH organization's hosted-page
	// channels only (covered by TestSellerProfile_StaysInsideTheOrganization).
	"PATCH /v1/organizations/{org_id}/channels/{channel_id}/seller-display": "hseller",

	// hcatalog venues: update/delete scoped by (id, org_id).
	"DELETE /v1/organizations/{org_id}/venues/{id}": "venues",
	"PATCH /v1/organizations/{org_id}/venues/{id}":  "venues",

	// horders, hcustomers, hexport, hreports: queries scoped by org_id.
	"GET /v1/organizations/{org_id}/customers/{id}":                                   "hcustomers",
	"GET /v1/organizations/{org_id}/events/{event_id}/sales.csv":                      "hexport",
	"GET /v1/organizations/{org_id}/events/{event_id}/summary":                        "horders",
	"GET /v1/organizations/{org_id}/orders/{id}":                                      "horders",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/sales.csv":                  "hexport",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/sales.xlsx":                 "hexport",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/summary":                    "horders",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/summary.csv":                "horders",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/guest-list.csv":             "hexport",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/scan-log.csv":               "hexport",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/guest-list.xlsx":            "hexport",
	"GET /v1/organizations/{org_id}/events/{event_id}/guest-list.xlsx":                "hexport",
	"POST /v1/organizations/{org_id}/orders/{id}/cancel":                              "horders",
	"POST /v1/organizations/{org_id}/orders/{order_id}/resend-tickets":                "horders",
	"GET /v1/organizations/{org_id}/complimentary/{id}/reissue-options":               "ticketreissue.LoadInvitationOptions (issuance loaded WHERE id AND org_id = path org; covered by TestReissue_InvitationWithoutOrder)",
	"POST /v1/organizations/{org_id}/complimentary/{id}/reissue-tickets":              "ticketreissue.Reissue (issuance locked WHERE id AND org_id = path org; covered by TestReissue_InvitationWithoutOrder)",
	"GET /v1/organizations/{org_id}/complimentary/{id}/reissues":                      "htickets.HandleInvitationReissueHistory (LoadInvitationOptions(path org) first, then the journal by (path org, issuance); covered by TestReissue_InvitationWithoutOrder)",
	"POST /v1/organizations/{org_id}/complimentary/{id}/reissues/{reissue_id}/resend": "htickets.HandleInvitationReissueResend (ticketreissue.GetInvitation by (path org, issuance, reissue); covered by TestReissue_InvitationWithoutOrder)",
	"GET /v1/organizations/{org_id}/orders/{order_id}/reissue-options":                "ticketreissue.LoadOptions (order loaded WHERE id AND org_id = path org; covered by TestReissue_StaysInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/orders/{order_id}/reissue-tickets":               "ticketreissue.Reissue (order locked WHERE id AND org_id = path org; covered by TestReissue_StaysInsideTheOrganization)",
	"GET /v1/organizations/{org_id}/orders/{order_id}/reissues":                       "htickets.HandleReissueHistory (GetOrderByID(order, path org), then the journal by (path org, order); covered by TestReissue_StaysInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/orders/{order_id}/reissues/{reissue_id}/resend":  "htickets.HandleReissueResend (ticketreissue.Get by (path org, order, reissue); covered by TestReissue_StaysInsideTheOrganization)",
	"GET /v1/organizations/{org_id}/orders/{order_id}/consents":                       "horders.HandleConsents (GetOrderByID(order, path org), then the consents by (path org, the order's checkout session); covered by TestCheckoutConsent_OrderConsentsStayInsideTheOrganization)",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/tickets":                    "horders.HandleSessionTickets (GetSessionSummaryHeader(session, path org), then the tickets of that session; an API key is refused; covered by TestSessionTickets_ScansTwinSources)",
	"GET /v1/organizations/{org_id}/orders/{order_id}/letter-interactions":            "horders.HandleLetterInteractions (GetOrderByID(order, path org), then the letters by (order, path org); covered by TestBrevoWebhook_LetterInteractionsCarryUserAgentAndStayInsideTheOrganization)",
	"GET /v1/organizations/{org_id}/orders/{order_id}/refund-options":                 "refunds.Engine.Options (order loaded inside the path org; covered by TestRefundOrgRoutes_OptionsCreateReplayAndIsolation)",
	"POST /v1/organizations/{org_id}/orders/{order_id}/refunds":                       "refunds.Engine.CreateBatch (order loaded inside the path org; covered by TestRefundOrgRoutes_OptionsCreateReplayAndIsolation)",
	"POST /v1/organizations/{org_id}/orders/{order_id}/external-refund":               "htickets.ExternalRefundOrder (LockOrderForUpdate(order, path org); covered by TestExternalRefund_FinalAmountPerTicket)",
	"GET /v1/organizations/{org_id}/disputes/{dispute_id}":                            "disputes.Service (dispute loaded with org_id = path org; covered by TestDisputeRoutes_StayInsideTheOrganization)",
	"GET /v1/organizations/{org_id}/disputes/{dispute_id}/files/{file_id}":            "disputes.Service (dispute loaded with org_id = path org; covered by TestDisputeRoutes_StayInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/disputes/{dispute_id}/package":                   "disputes.Service (dispute loaded with org_id = path org; covered by TestDisputeRoutes_StayInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/disputes/{dispute_id}/submit":                    "disputes.Service (dispute loaded with org_id = path org; covered by TestDisputeRoutes_StayInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/disputes/{dispute_id}/accept":                    "disputes.Service (dispute loaded with org_id = path org; covered by TestDisputeRoutes_StayInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/disputes/{dispute_id}/deadline":                  "disputes.Service (dispute loaded with org_id = path org; covered by TestDisputeRoutes_StayInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/disputes/{dispute_id}/sent-by-organizer":         "disputes.Service (dispute loaded with org_id = path org; covered by TestDisputeRoutes_StayInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/disputes/{dispute_id}/outcome":                   "platform superadmin only; disputes.Service.SetOutcome loads the dispute with org_id = path org (covered by TestDisputeRefund_OutcomeRoute)",
	"GET /v1/organizations/{org_id}/refunds/{refund_id}":                              "refunds.Engine.Get (refund loaded inside the path org; covered by TestRefundOrgRoutes_QueueAndDetailStayInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/refunds/{refund_id}/retry":                       "refunds.Engine.Retry (refund loaded inside the path org; covered by TestRefundOrgRoutes_RetryAndResolve)",
	"POST /v1/organizations/{org_id}/refunds/{refund_id}/resolve":                     "refunds.Engine.Resolve (refund loaded inside the path org; covered by TestRefundOrgRoutes_RetryAndResolve)",
	"POST /v1/organizations/{org_id}/tickets/{ticket_id}/scan-refund-exception":       "platform superadmin only; the ticket must belong to the path org, checked inside refunds.Engine.GrantScanException (covered by TestScanException_SuperadminOnlyInsideTheOrganization)",
	"POST /v1/organizations/{org_id}/tickets/{ticket_id}/review-hold/clear":           "platform superadmin only; the ticket's organization (GetTicketOrgID) must be the path org (covered by TestReviewHoldClear_SuperadminOnlyInsideTheOrganization)",
	"PATCH /v1/organizations/{org_id}/tickets/{ticket_id}/vip":                        "the ticket's organization (GetTicketOrgID) must be the path org (covered by TestTicketVIP_StaysInsideTheOrganization)",
	"GET /v1/organizations/{org_id}/tickets/{ticket_id}/scanner-message":              "ticket owner is path org (covered by TestScannerAppMA1C_TicketMessageIsolation)",
	"PUT /v1/organizations/{org_id}/tickets/{ticket_id}/scanner-message":              "ticket owner is path org (covered by TestScannerAppMA1C_TicketMessageIsolation)",
	"GET /v1/organizations/{org_id}/orders/{order_id}/scanner-message":                "order lookup is scoped to path org (covered by TestScannerAppMA1C_OrderFallbackAndConcurrentAssignment)",
	"PUT /v1/organizations/{org_id}/orders/{order_id}/scanner-message":                "order lock is scoped to path org (covered by TestScannerAppMA1C_OrderFallbackAndConcurrentAssignment)",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/sample-ticket":              "hsample",

	// S1c seat batches: seatBatchShim runs requireSessionInPathOrg, and
	// seatlayout / the batch queries are scoped by (session, path org)
	// again (covered by TestSeatBatches_StayInsideTheOrganization).
	"POST /v1/organizations/{org_id}/sessions/{session_id}/seat-batches":                   "hseating",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/seat-batches/{batch_id}":         "hseating",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/seat-batches":                    "hseating",
	"POST /v1/organizations/{org_id}/sessions/{session_id}/seat-batches/{batch_id}/revert": "hseating",
	"GET /v1/organizations/{org_id}/sessions/{session_id}/seats/{seat_key}/history":        "hseating",
	"POST /v1/organizations/{org_id}/media/{media_id}/poster-facts":                        "hmedia.PosterFacts (rowOrgAccess, then the object must carry the path org; covered by TestPosterFacts_RouteReadsOwnPosterAndKeepsOrganizationsApart)",

	// hcheckout promo codes, hpayments payment configs, hbankaccounts, hapikeys,
	// hbot invitations: queries scoped by (id, org_id).
	"DELETE /v1/organizations/{org_id}/api-keys/{id}":        "hapikeys",
	"DELETE /v1/organizations/{org_id}/bank-accounts/{id}":   "hbankaccounts",
	"DELETE /v1/organizations/{org_id}/bot-invitations/{id}": "hbot",
	"DELETE /v1/organizations/{org_id}/payment-configs/{id}": "hpayments",
	// hpromoattempts: codeInOrg loads the code with GetPromoCodeByID(id, org_id) and every
	// journal query is scoped by org_id; promo_attempts_integration_test.go drives a foreign org.
	"GET /v1/organizations/{org_id}/promo-codes/{id}/attempts":                   "promo attempts",
	"GET /v1/organizations/{org_id}/promo-codes/{id}/attempts/summary":           "promo attempts",
	"DELETE /v1/organizations/{org_id}/promo-codes/{id}":                         "promo",
	"GET /v1/organizations/{org_id}/payment-configs/{id}":                        "hpayments",
	"GET /v1/organizations/{org_id}/promo-codes/{id}":                            "promo",
	"GET /v1/organizations/{org_id}/promo-codes/{promo_code_id}/redemptions.csv": "promo",
	"PATCH /v1/organizations/{org_id}/bank-accounts/{id}":                        "hbankaccounts",
	"PATCH /v1/organizations/{org_id}/payment-configs/{id}":                      "hpayments",
	"PATCH /v1/organizations/{org_id}/promo-codes/{id}":                          "promo",
	"POST /v1/organizations/{org_id}/bot-invitations/{id}/resend":                "hbot",
	"POST /v1/organizations/{org_id}/payment-configs/{id}/verify":                "hpayments",
	// Wallet domains of a config (spec 65 E3): GetPaymentProviderConfigByID(id, org_id) answers 404, the list is keyed by (config, org).
	"GET /v1/organizations/{org_id}/payment-configs/{id}/payment-method-domains": "hpayments",

	// hscannerapp (spec 69 MA-11 / MA-12): every device and pass query of
	// scannerapp is keyed by (id, org_id = path org) and a foreign row is the
	// route's own 404 (scanner.device_not_found, scanner_pass.not_found); the
	// dates and categories of a pass are checked against the path org
	// (422 scanner_pass.invalid_session). Covered by
	// TestScannerAppMA11_OtherOrganization.
	"DELETE /v1/organizations/{org_id}/scanner/devices/{device_id}": "hscannerapp",
	"GET /v1/organizations/{org_id}/scanner/passes/{pass_id}":       "hscannerapp",
	"PATCH /v1/organizations/{org_id}/scanner/passes/{pass_id}":     "hscannerapp",
	"DELETE /v1/organizations/{org_id}/scanner/passes/{pass_id}":    "hscannerapp",
	"POST /v1/organizations/{org_id}/scanner/passes/{pass_id}/link": "hscannerapp",
	// Covered by TestScannerAppStanding_SendEmail.
	"POST /v1/organizations/{org_id}/scanner/passes/{pass_id}/send-email": "hscannerapp",

	// hiam membership routes: the {org_id} is ignored by the handlers (H1/H2 of the
	// audit). Owned by SEC-1, covered by its memberships_cross_org_integration_test.go.
	"DELETE /v1/admin/organizations/{org_id}/members/{membership_id}": "SEC-1",
	"DELETE /v1/organizations/{org_id}/members/{user_id}":             "SEC-1",
	"PATCH /v1/admin/organizations/{org_id}/members/{membership_id}":  "SEC-1",
}

var orgIsolationParam = regexp.MustCompile(`\{[a-z_]+\}`)

// TestOrgIsolationCoverage_EveryOrgChildRouteIsSwept fails when a route that has
// {org_id} plus another path parameter is in neither sweepRows nor the audited
// safe list — the next route of the class cannot ship unguarded — and when an
// entry of either list names a route that no longer exists.
func TestOrgIsolationCoverage_EveryOrgChildRouteIsSwept(t *testing.T) {
	s := buildDriftTestServer(t)
	routes := chiRouteSet(t, s.router)

	registered := map[string]bool{}
	var unlisted []string
	swept := sweepRouteSet()
	for path, methods := range routes {
		if !strings.Contains(path, "{org_id}") {
			continue
		}
		child := false
		for _, p := range orgIsolationParam.FindAllString(path, -1) {
			if p != "{org_id}" {
				child = true
			}
		}
		for method := range methods {
			key := strings.ToUpper(method) + " " + path
			registered[key] = true
			if !child {
				continue
			}
			if swept[key] {
				continue
			}
			if _, ok := orgIsolationAuditedSafe[key]; ok {
				continue
			}
			unlisted = append(unlisted, key)
		}
	}
	sort.Strings(unlisted)
	if len(unlisted) > 0 {
		t.Errorf("%d route(s) with {org_id} plus a child id are not covered by the organization isolation sweep.\n"+
			"A route like this is gated by a permission and by membership of {org_id} only: the handler must\n"+
			"load the child (event, session, channel, token, ...) and answer the route's own 404 when it belongs\n"+
			"to another organization. Add a row to sweepRows (org_isolation_sweep_table_test.go) and fix the\n"+
			"handler, or, if you READ the handler and it already checks the child's organization, list the route\n"+
			"in orgIsolationAuditedSafe with the guard's name:\n  %s", len(unlisted), strings.Join(unlisted, "\n  "))
	}

	for key := range swept {
		if !registered[key] {
			t.Errorf("sweepRows names %q, which is not a registered route (renamed or removed?)", key)
		}
	}
	for key := range orgIsolationAuditedSafe {
		if !registered[key] {
			t.Errorf("orgIsolationAuditedSafe names %q, which is not a registered route (renamed or removed?)", key)
		}
	}
}
