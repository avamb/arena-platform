// verify_test.go — unit coverage of the seating plan verification rules
// (spec 08_architecture/64 section 3.4): the pure decisions and the gate
// branches that answer before any query.
package hseating

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
)

func TestSeatingPlanVerify_DecideVisibilityChange(t *testing.T) {
	cases := []struct {
		current, asked string
		want           VisibilityChange
	}{
		{"", "private", VisibilityChangeAllowed},
		{"", "public_template", VisibilityChangeAllowed},
		{"", "operator_verified", VisibilityChangeVerifyRequired},
		{"private", "operator_verified", VisibilityChangeVerifyRequired},
		{"public_template", "operator_verified", VisibilityChangeVerifyRequired},
		{"private", "shared_read", VisibilityChangeAllowed},
		{"operator_verified", "operator_verified", VisibilityChangeAllowed},
		{"operator_verified", "private", VisibilityChangeLeavesTemplate},
		{"operator_verified", "public_template", VisibilityChangeTemplateLocked},
		{"operator_verified", "shared_read", VisibilityChangeTemplateLocked},
	}
	for _, c := range cases {
		if got := DecideVisibilityChange(c.current, c.asked); got != c.want {
			t.Errorf("DecideVisibilityChange(%q, %q) = %d, want %d", c.current, c.asked, got, c.want)
		}
	}
}

func TestSeatingPlanVerify_StoredGeometryWithKeywordColorStillValid(t *testing.T) {
	raw := `{"schema_version":1,"canvas":{"width":10,"height":10},` +
		`"categories":[{"index":1,"name":"A","color":"red"}],` +
		`"sections":[{"key":"a","name":"A","rows":[{"key":"r","name":"1","seats":` +
		`[{"key":"a|r|1","number":"1","category_index":1}]}]}]}`
	for _, e := range validateStoredGeometry([]byte(raw), "assigned_seats") {
		if e.Code == "category_color_invalid" {
			t.Fatalf("old plan refused for its colour: %v", e)
		}
	}
}

func TestSeatingPlanVerify_ForkableByOtherOrganization(t *testing.T) {
	verified, unverified, needsFix := "verified", "unverified", "needs_fix"
	cases := []struct {
		status, visibility string
		state              *string
		want               bool
	}{
		{"active", "operator_verified", &verified, true},
		{"active", "operator_verified", nil, false},
		{"active", "operator_verified", &unverified, false},
		{"active", "operator_verified", &needsFix, false},
		{"active", "public_template", nil, true},
		{"active", "shared_read", &verified, false},
		{"active", "private", &verified, false},
		{"draft", "operator_verified", &verified, false},
		{"archived", "public_template", nil, false},
	}
	for _, c := range cases {
		if got := ForkableByOtherOrganization(c.status, c.visibility, c.state); got != c.want {
			t.Errorf("ForkableByOtherOrganization(%q, %q, %v) = %v, want %v", c.status, c.visibility, c.state, got, c.want)
		}
	}
	if IsVerifiedTemplate("operator_verified", nil) {
		t.Error("an operator_verified plan without a verification state is not a template")
	}
}

func TestSeatingPlanVerify_FilterAndNote(t *testing.T) {
	if s, ok := ParseVerificationStateFilter(""); !ok || s != "" {
		t.Errorf("empty filter = %q %v, want every state", s, ok)
	}
	for _, s := range []string{"none", "unverified", "verified", "needs_fix"} {
		if got, ok := ParseVerificationStateFilter(s); !ok || got != s {
			t.Errorf("filter %q = %q %v", s, got, ok)
		}
	}
	if _, ok := ParseVerificationStateFilter("approved"); ok {
		t.Error("filter approved accepted")
	}
	if n, ok := NormalizeNeedsFixNote("  Row 7 has 18 seats  "); !ok || n != "Row 7 has 18 seats" {
		t.Errorf("note = %q %v", n, ok)
	}
	if _, ok := NormalizeNeedsFixNote("   "); ok {
		t.Error("blank note accepted")
	}
	if _, ok := NormalizeNeedsFixNote(strings.Repeat("я", 1000)); !ok {
		t.Error("1000-character note refused")
	}
	if _, ok := NormalizeNeedsFixNote(strings.Repeat("я", 1001)); ok {
		t.Error("1001-character note accepted")
	}
}

func newVerifyHandler(t *testing.T) *Handler {
	t.Helper()
	return &Handler{
		queries: gen.New(unusedDBTX{t: t}),
		pool:    unusedTxStarter{t: t},
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func verifyRequest(method, path, planID, body string, superadmin bool) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("plan_id", planID)
	ctx := context.WithValue(r.Context(), chi.RouteCtxKey, rctx)
	if superadmin {
		ctx = auth.WithSuperadminOrgAccess(ctx)
	}
	return r.WithContext(ctx)
}

// Holding seating_plan.verify is not enough: the routes need a platform
// superadmin, and the writes need X-Admin-Reason.
func TestSeatingPlanVerify_GateAnswersBeforeTheDatabase(t *testing.T) {
	h := newVerifyHandler(t)
	plan := uuid.NewString()
	for _, c := range []struct {
		name    string
		handler func(http.ResponseWriter, *http.Request)
		method  string
		body    string
	}{
		{"list", h.HandleAdminListSeatingPlans, http.MethodGet, ""},
		{"verify", h.HandleVerifySeatingPlan, http.MethodPost, ""},
		{"needs-fix", h.HandleNeedsFixSeatingPlan, http.MethodPost, `{"note":"x"}`},
	} {
		rec := httptest.NewRecorder()
		c.handler(rec, verifyRequest(c.method, "/v1/admin/seating-plans", plan, c.body, false))
		if rec.Code != http.StatusForbidden || decodeCode(t, rec.Body) != "seating_plan.verify_superadmin_only" {
			t.Errorf("%s without superadmin: %d", c.name, rec.Code)
		}
	}
	for _, c := range []struct {
		name    string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{"verify", h.HandleVerifySeatingPlan},
		{"needs-fix", h.HandleNeedsFixSeatingPlan},
	} {
		rec := httptest.NewRecorder()
		c.handler(rec, verifyRequest(http.MethodPost, "/v1/admin/seating-plans", plan, `{"note":"x"}`, true))
		if rec.Code != http.StatusBadRequest || decodeCode(t, rec.Body) != "superadmin.missing_reason" {
			t.Errorf("%s without X-Admin-Reason: %d", c.name, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	r := verifyRequest(http.MethodPost, "/v1/admin/seating-plans", plan, `{"note":"  "}`, true)
	r.Header.Set("X-Admin-Reason", "check")
	h.HandleNeedsFixSeatingPlan(rec, r)
	if rec.Code != http.StatusBadRequest || decodeCode(t, rec.Body) != "seating_plan.invalid_note" {
		t.Errorf("needs-fix with a blank note: %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	r = verifyRequest(http.MethodGet, "/v1/admin/seating-plans?verification_state=approved", plan, "", true)
	h.HandleAdminListSeatingPlans(rec, r)
	if rec.Code != http.StatusBadRequest || decodeCode(t, rec.Body) != "seating_plan.invalid_verification_state" {
		t.Errorf("list with an unknown state: %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	r = verifyRequest(http.MethodGet, "/v1/admin/seating-plans?q="+strings.Repeat("a", 101), plan, "", true)
	h.HandleAdminListSeatingPlans(rec, r)
	if rec.Code != http.StatusBadRequest || decodeCode(t, rec.Body) != "seating_plan.invalid_query" {
		t.Errorf("list with a long q: %d", rec.Code)
	}
}

func TestSeatingPlanVerify_ParseAdminPlansQuery(t *testing.T) {
	org, city := uuid.New(), uuid.New()
	got, perr := ParseAdminPlansQuery(url.Values{})
	if perr != nil || got.State != "" || got.Limit != 50 || got.Offset != 0 ||
		got.Filter.OwnerOrgID != nil || got.Filter.CityID != nil || got.Filter.Country != "" || got.Filter.VenueNamePart != "" {
		t.Fatalf("defaults = %+v %v", got, perr)
	}
	got, perr = ParseAdminPlansQuery(url.Values{
		"verification_state": {"none"}, "org_id": {org.String()}, "country": {" es "},
		"city_id": {city.String()}, "q": {"  Big   50%_hall\\ "}, "limit": {"200"}, "offset": {"400"},
	})
	if perr != nil {
		t.Fatalf("full query refused: %+v", perr)
	}
	if got.State != "none" || *got.Filter.OwnerOrgID != org || got.Filter.Country != "ES" || *got.Filter.CityID != city ||
		got.Filter.VenueNamePart != `Big 50\%\_hall\\` || got.Limit != 200 || got.Offset != 400 {
		t.Fatalf("full query = %+v", got)
	}
	if got, perr := ParseAdminPlansQuery(url.Values{"q": {strings.Repeat("я", 100)}}); perr != nil || got.Filter.VenueNamePart == "" {
		t.Fatalf("100-character q refused: %+v", perr)
	}
	for _, c := range []struct {
		name string
		q    url.Values
		code string
	}{
		{"state", url.Values{"verification_state": {"approved"}}, "seating_plan.invalid_verification_state"},
		{"org", url.Values{"org_id": {"not-a-uuid"}}, "seating_plan.invalid_org_id"},
		{"country 3 letters", url.Values{"country": {"ESP"}}, "seating_plan.invalid_country"},
		{"country digits", url.Values{"country": {"1A"}}, "seating_plan.invalid_country"},
		{"city", url.Values{"city_id": {"x"}}, "seating_plan.invalid_city_id"},
		{"q", url.Values{"q": {strings.Repeat("я", 101)}}, "seating_plan.invalid_query"},
		{"limit 0", url.Values{"limit": {"0"}}, "seating_plan.invalid_limit"},
		{"limit 201", url.Values{"limit": {"201"}}, "seating_plan.invalid_limit"},
		{"limit text", url.Values{"limit": {"ten"}}, "seating_plan.invalid_limit"},
		{"offset negative", url.Values{"offset": {"-1"}}, "seating_plan.invalid_offset"},
		{"offset huge", url.Values{"offset": {"1000001"}}, "seating_plan.invalid_offset"},
	} {
		if _, perr := ParseAdminPlansQuery(c.q); perr == nil || perr.Code != c.code {
			t.Errorf("%s: %+v, want %s", c.name, perr, c.code)
		}
	}
}

func TestSeatingPlanVerify_CountsTotal(t *testing.T) {
	c := AdminSeatingPlanCounts{None: 1, Unverified: 2, NeedsFix: 3, Verified: 4}
	for state, want := range map[string]int64{"": 10, "none": 1, "unverified": 2, "needs_fix": 3, "verified": 4} {
		if got := c.Total(state); got != want {
			t.Errorf("Total(%q) = %d, want %d", state, got, want)
		}
	}
}
