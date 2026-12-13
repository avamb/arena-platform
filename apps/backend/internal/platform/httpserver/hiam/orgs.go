// orgs.go implements the organization CRUD API endpoints (feature #119).
//
// Organizations are the primary multi-tenant boundary (ADR-016). Every
// ticketing resource (events, catalog, orders, tickets) is scoped under
// an organization.
//
// Endpoints:
//
//	POST   /v1/organizations            — create a new organization (org.create)
//	GET    /v1/organizations            — list all active organizations (org.read)
//	GET    /v1/organizations/{id}       — get a single organization (org.read)
//	PATCH  /v1/organizations/{id}       — update an organization (org.update)
//	DELETE /v1/organizations/{id}       — soft-delete an organization (org.delete)
//
// All write endpoints are gated by JWT auth + a named permission.
// The list / get endpoints are also gated by org.read so the org registry
// is not publicly enumerable.
//
// Soft-delete policy:
//
//	DELETE does not remove the row; it sets deleted_at = now(). All
//	subsequent reads filter WHERE deleted_at IS NULL. An audit event is
//	written inside the same transaction as the soft-delete UPDATE.
package hiam

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventslug"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/orgread"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/orgmodules"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sellerinfo"
)

// OrgResponse is the exported JSON representation of a single organization,
// for use by the httpserver shim layer (orgs_test.go references orgResponse
// from package httpserver via iam_shims.go).
type OrgResponse struct {
	ID                     string  `json:"id"`
	DisplayNumber          int64   `json:"display_number"`
	Name                   string  `json:"name"`
	Slug                   string  `json:"slug"`
	Country                string  `json:"country"`
	DefaultLocale          string  `json:"default_locale"`
	ReservationTTLSeconds  int32   `json:"reservation_ttl_seconds"`
	LegalName              *string `json:"legal_name"`
	LegalForm              *string `json:"legal_form"`
	TaxID                  *string `json:"tax_id"`
	TaxIDScheme            *string `json:"tax_id_scheme"`
	RegistrationNumber     *string `json:"registration_number"`
	LegalAddressLine1      *string `json:"legal_address_line1"`
	LegalAddressLine2      *string `json:"legal_address_line2"`
	LegalAddressPostalCode *string `json:"legal_address_postal_code"`
	LegalAddressCity       *string `json:"legal_address_city"`
	LegalAddressCountry    *string `json:"legal_address_country"`
	ContactEmail           *string `json:"contact_email"`
	ContactPhone           *string `json:"contact_phone"`
	WebsiteURL             *string `json:"website_url"`
	KybStatus              string  `json:"kyb_status"`
	KybVerifiedAt          *string `json:"kyb_verified_at"`
	LogoMediaID            *string `json:"logo_media_id"`
	// Branding is the organization's theme (migration 0203); omitted when the
	// organization uses the platform palette or the route does not read it.
	Branding  map[string]string `json:"branding,omitempty"`
	CreatedAt string            `json:"created_at"`
	UpdatedAt string            `json:"updated_at"`
}

// orgResponse is a package-level alias for OrgResponse so existing handler code
// continues to compile unchanged.
type orgResponse = OrgResponse

// createOrgRequest is the request body for POST /v1/organizations.
type createOrgRequest struct {
	Name                  string `json:"name"`
	Slug                  string `json:"slug"`
	Country               string `json:"country"`
	DefaultLocale         string `json:"default_locale"`
	ReservationTTLSeconds int32  `json:"reservation_ttl_seconds"`
}

// updateOrgRequest is the request body for PATCH /v1/organizations/{id}.
// All fields are optional; empty/zero values leave the existing value unchanged.
type updateOrgRequest struct {
	Name                   string           `json:"name"`
	Slug                   string           `json:"slug"`
	Country                string           `json:"country"`
	DefaultLocale          string           `json:"default_locale"`
	ReservationTTLSeconds  int32            `json:"reservation_ttl_seconds"`
	LegalName              optionalString   `json:"legal_name"`
	LegalForm              optionalString   `json:"legal_form"`
	TaxID                  optionalString   `json:"tax_id"`
	TaxIDScheme            optionalString   `json:"tax_id_scheme"`
	RegistrationNumber     optionalString   `json:"registration_number"`
	LegalAddressLine1      optionalString   `json:"legal_address_line1"`
	LegalAddressLine2      optionalString   `json:"legal_address_line2"`
	LegalAddressPostalCode optionalString   `json:"legal_address_postal_code"`
	LegalAddressCity       optionalString   `json:"legal_address_city"`
	LegalAddressCountry    optionalString   `json:"legal_address_country"`
	ContactEmail           optionalString   `json:"contact_email"`
	ContactPhone           optionalString   `json:"contact_phone"`
	WebsiteURL             optionalString   `json:"website_url"`
	KybStatus              optionalString   `json:"kyb_status"`
	SenderEmail            optionalString   `json:"sender_email"`
	LogoMediaID            optionalString   `json:"logo_media_id"`
	Branding               optionalBranding `json:"branding"`
}

// optionalString preserves the difference between an omitted PATCH member and
// an explicit JSON null. That distinction prevents a basic org PATCH from
// clearing legal data submitted by a previous save.
type optionalString struct {
	Present bool
	Value   *string
}

func (v *optionalString) UnmarshalJSON(data []byte) error {
	v.Present = true
	if string(data) == "null" {
		v.Value = nil
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	v.Value = &value
	return nil
}

func decodeUpdateOrgRequest(body []byte, req *updateOrgRequest) error {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(req); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request body contains multiple JSON values")
		}
		return err
	}
	return nil
}

func optionalValue(value optionalString, existing *string) *string {
	if !value.Present {
		return existing
	}
	if value.Value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value.Value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

var alpha2Country = regexp.MustCompile(`^[A-Z]{2}$`)

// kybChangeAllowedForOwner reports whether an organization's own members may
// move kyb_status from current to requested: no change, or a request for review.
func kybChangeAllowedForOwner(current, requested string) bool {
	if current == requested {
		return true
	}
	return requested == "pending" && (current == "unverified" || current == "rejected")
}

func validateLegalUpdate(req updateOrgRequest, current gen.OrganizationRow) (legalName, taxID, taxScheme, registrationNumber, line1, line2, postalCode, city, addressCountry, email, phone, website *string, kybStatus string, code string) {
	legalName = optionalValue(req.LegalName, current.LegalName)
	taxID = optionalValue(req.TaxID, current.TaxID)
	taxScheme = optionalValue(req.TaxIDScheme, current.TaxIDScheme)
	registrationNumber = optionalValue(req.RegistrationNumber, current.RegistrationNumber)
	line1 = optionalValue(req.LegalAddressLine1, current.LegalAddressLine1)
	line2 = optionalValue(req.LegalAddressLine2, current.LegalAddressLine2)
	postalCode = optionalValue(req.LegalAddressPostalCode, current.LegalAddressPostalCode)
	city = optionalValue(req.LegalAddressCity, current.LegalAddressCity)
	addressCountry = optionalValue(req.LegalAddressCountry, current.LegalAddressCountry)
	email = optionalValue(req.ContactEmail, current.ContactEmail)
	phone = optionalValue(req.ContactPhone, current.ContactPhone)
	website = optionalValue(req.WebsiteURL, current.WebsiteURL)
	kybStatus = current.KybStatus
	if req.KybStatus.Present {
		if req.KybStatus.Value == nil {
			return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "invalid_kyb_status"
		}
		kybStatus = strings.TrimSpace(*req.KybStatus.Value)
	}
	if kybStatus != "unverified" && kybStatus != "pending" && kybStatus != "verified" && kybStatus != "rejected" {
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "invalid_kyb_status"
	}
	if (kybStatus == "pending" || kybStatus == "verified") && legalName == nil {
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "legal_name_required"
	}
	if addressCountry != nil {
		country := strings.ToUpper(*addressCountry)
		if !alpha2Country.MatchString(country) {
			return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "invalid_legal_address_country"
		}
		addressCountry = &country
	}
	if (taxID == nil) != (taxScheme == nil) {
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "invalid_tax_id_scheme"
	}
	if taxID != nil {
		// One copy of the formats for every surface (sellerinfo).
		if !sellerinfo.KnownScheme(*taxScheme) {
			return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "invalid_tax_id_scheme"
		}
		if !sellerinfo.ValidTaxID(*taxScheme, *taxID) {
			return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "invalid_tax_id"
		}
	}
	if email != nil {
		parsed, err := mail.ParseAddress(*email)
		if err != nil || parsed.Address != *email {
			return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "invalid_contact_email"
		}
	}
	if website != nil {
		parsed, err := url.ParseRequestURI(*website)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "invalid_website_url"
		}
	}
	return legalName, taxID, taxScheme, registrationNumber, line1, line2, postalCode, city, addressCountry, email, phone, website, kybStatus, ""
}

func responseFromOrganization(o gen.OrganizationRow) orgResponse {
	var verifiedAt *string
	if o.KybVerifiedAt != nil {
		value := o.KybVerifiedAt.UTC().Format(time.RFC3339)
		verifiedAt = &value
	}
	var logoMediaID *string
	if o.LogoMediaID != nil {
		s := o.LogoMediaID.String()
		logoMediaID = &s
	}
	return orgResponse{ID: o.ID.String(), DisplayNumber: o.DisplayNumber, Name: o.Name, Slug: o.Slug, Country: o.Country, DefaultLocale: o.DefaultLocale, ReservationTTLSeconds: o.ReservationTTLSeconds,
		LegalName: o.LegalName, TaxID: o.TaxID, TaxIDScheme: o.TaxIDScheme, RegistrationNumber: o.RegistrationNumber, LegalAddressLine1: o.LegalAddressLine1, LegalAddressLine2: o.LegalAddressLine2, LegalAddressPostalCode: o.LegalAddressPostalCode, LegalAddressCity: o.LegalAddressCity, LegalAddressCountry: o.LegalAddressCountry, ContactEmail: o.ContactEmail, ContactPhone: o.ContactPhone, WebsiteURL: o.WebsiteURL, KybStatus: o.KybStatus, KybVerifiedAt: verifiedAt,
		LogoMediaID: logoMediaID, CreatedAt: o.CreatedAt.UTC().Format(time.RFC3339), UpdatedAt: o.UpdatedAt.UTC().Format(time.RFC3339)}
}

// HandleCreateOrg serves POST /v1/organizations.
// Requires JWT + "org.create" permission (enforced by middleware in mountV1Routes).
func (h *Handler) HandleCreateOrg(w http.ResponseWriter, r *http.Request) {
	if h.orgQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("org.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("org.empty_body", "request body is required", r))
		return
	}

	var req createOrgRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("org.invalid_json", "request body is not valid JSON", r))
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	req.Slug = strings.TrimSpace(strings.ToLower(req.Slug))

	if req.Name == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"org.invalid_name", "name is required", r,
			map[string]any{"field": "name"},
		))
		return
	}
	if req.Slug == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"org.invalid_slug", "slug is required", r,
			map[string]any{"field": "slug"},
		))
		return
	}
	if eventslug.ReservedPageSlug(req.Slug) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"org.invalid_slug", "this slug is reserved by the tickets site", r,
			map[string]any{"field": "slug"},
		))
		return
	}

	if req.DefaultLocale == "" {
		req.DefaultLocale = "en"
	}
	if req.ReservationTTLSeconds <= 0 {
		req.ReservationTTLSeconds = 1200
	}

	org, err := h.orgQueries.InsertOrganization(ctx,
		req.Name, req.Slug, req.Country, req.DefaultLocale, req.ReservationTTLSeconds,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
				"org.duplicate",
				"an organization with that name or slug already exists",
				r,
			))
			return
		}
		h.logger.Error("org: insert failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"org.insert_failed", "failed to create organization", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{
		"organization": responseFromOrganization(org),
	})
}

// HandleListOrgs serves GET /v1/organizations.
// Requires JWT + "org.read" permission (enforced by middleware in mountV1Routes).
func (h *Handler) HandleListOrgs(w http.ResponseWriter, r *http.Request) {
	if h.orgQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	rows, err := h.orgQueries.ListOrganizations(ctx)
	if err != nil {
		h.logger.Error("org: list failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"org.list_failed", "failed to list organizations", r,
		))
		return
	}

	// Only the organizations the caller may read (package orgread): a
	// platform superadmin sees all, an API key its own, a user the ones they
	// belong to.
	reader := orgread.New(ctx, h.membershipQueries)
	result := make([]orgListItem, 0, len(rows))
	ids := make([]uuid.UUID, 0, len(rows))
	for _, o := range rows {
		can, readErr := reader.Can(o.ID)
		if readErr != nil {
			h.logger.Error("org: list access check failed", slog.String("error", readErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"org.list_failed", "failed to list organizations", r,
			))
			return
		}
		if can {
			result = append(result, orgListItem{OrgResponse: responseFromOrganization(o), Modules: []string{}})
			ids = append(ids, o.ID)
		}
	}
	// The modules of every listed organization, in one query (spec 61 4.3).
	index := make(map[uuid.UUID]int, len(ids))
	for i, id := range ids {
		index[id] = i
	}
	if err := h.attachModules(ctx, ids, func(id uuid.UUID, st orgmodules.State) {
		if i, ok := index[id]; ok {
			result[i].Modules, result[i].ShopMode = moduleFields(st)
		}
	}); err != nil {
		h.logger.Error("org: list modules failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"org.list_failed", "failed to list organizations", r,
		))
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"organizations": result})
}

// HandleGetOrg serves GET /v1/organizations/{id}.
// Requires JWT + "org.read" permission.
func (h *Handler) HandleGetOrg(w http.ResponseWriter, r *http.Request) {
	if h.orgQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	if !h.requireOrgMembership(w, r, orgID) {
		return
	}

	o, err := h.orgQueries.GetOrganizationByID(ctx, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("org.not_found", "organization not found", r))
			return
		}
		h.logger.Error("org: get failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"org.get_failed", "failed to get organization", r,
		))
		return
	}

	resp := responseFromOrganization(o)
	resp.LegalForm = h.orgLegalForm(ctx, orgID)
	resp.Branding = h.orgBranding(ctx, orgID)
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"organization": resp,
	})
}

// orgLegalForm reads organizations.legal_form (migration 0146), which the
// shared OrganizationRow does not carry. Only GET /v1/organizations/{id} and
// PATCH answer it; a failed read answers nil and is logged.
func (h *Handler) orgLegalForm(ctx context.Context, orgID uuid.UUID) *string {
	v, err := h.orgQueries.GetOrganizationLegalForm(ctx, orgID)
	if err != nil {
		h.logger.Warn("org: legal form read failed", slog.String("org_id", orgID.String()), slog.String("error", err.Error()))
		return nil
	}
	return v
}

// legalFormValue checks a PATCH legal_form: absent keeps, null or "" clears,
// otherwise 1-80 characters on one line. ok is false for a value the column
// would refuse.
func legalFormValue(v optionalString) (value *string, ok bool) {
	if !v.Present || v.Value == nil {
		return nil, true
	}
	s := strings.Join(strings.Fields(*v.Value), " ")
	if s == "" {
		return nil, true
	}
	if utf8.RuneCountInString(s) > sellerinfo.MaxLegalFormRunes {
		return nil, false
	}
	return &s, true
}

// HandleUpdateOrg serves PATCH /v1/organizations/{id}.
// Requires JWT + "org.update" permission.
func (h *Handler) HandleUpdateOrg(w http.ResponseWriter, r *http.Request) {
	if h.orgQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	if !h.requireOrgMembership(w, r, orgID) {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("org.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("org.empty_body", "request body is required", r))
		return
	}

	var req updateOrgRequest
	if err := decodeUpdateOrgRequest(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("org.invalid_json", "request body is not valid JSON", r))
		return
	}

	if fields := identityFieldsSent(req); len(fields) > 0 {
		if actor, ok := auth.ActorFromContext(ctx); ok && actor.IsService() {
			httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelopeWithDetails(
				"org.identity_fields_api_key_forbidden",
				"an API key cannot change the organization's legal identity or contact; the organization owner sets them in the Telegram bot",
				r,
				map[string]any{"fields": fields},
			))
			return
		}
	}

	req.Name = strings.TrimSpace(req.Name)
	req.Slug = strings.TrimSpace(strings.ToLower(req.Slug))
	req.Country = strings.TrimSpace(req.Country)
	req.DefaultLocale = strings.TrimSpace(req.DefaultLocale)
	current, err := h.orgQueries.GetOrganizationByID(ctx, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("org.not_found", "organization not found", r))
			return
		}
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("org.get_failed", "failed to get organization", r))
		return
	}
	// A reserved slug cannot be newly taken; an organization that already
	// carries it may still save its other fields.
	if eventslug.ReservedPageSlug(req.Slug) && !strings.EqualFold(req.Slug, current.Slug) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"org.invalid_slug", "this slug is reserved by the tickets site", r,
			map[string]any{"field": "slug"},
		))
		return
	}
	legalName, taxID, taxScheme, registrationNumber, line1, line2, postalCode, city, addressCountry, email, phone, website, kybStatus, validationCode := validateLegalUpdate(req, current)
	legalForm, legalFormOK := legalFormValue(req.LegalForm)
	if validationCode == "" && !legalFormOK {
		validationCode = "invalid_legal_form"
	}
	if validationCode != "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("org."+validationCode, strings.ReplaceAll(validationCode, "_", " "), r, map[string]any{"field": strings.TrimPrefix(validationCode, "invalid_")}))
		return
	}

	var branding map[string]string
	if req.Branding.Present {
		if req.Branding.Invalid {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("org.invalid_branding",
				"branding must be an object of string tokens", r, map[string]any{"field": "branding"}))
			return
		}
		normalized, bad := ValidateBranding(req.Branding.Value)
		if bad != "" {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("org.invalid_branding",
				"branding keys are primary, on_primary, on_primary_muted, ink, accent, bg (#rrggbb or rgba(...)) and font (Assistant, Onest, Golos Text)",
				r, map[string]any{"field": "branding", "key": bad}))
			return
		}
		branding = normalized
	}

	// kyb_status gates live payments, so an organization cannot grade itself:
	// only a platform superadmin writes it (the admin route does). The one move
	// an owner may make is to ask for a review, unverified or rejected ->
	// pending; repeating the stored value is harmless.
	if !kybChangeAllowedForOwner(current.KybStatus, kybStatus) && !auth.HasSuperadminOrgAccess(ctx) {
		httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelopeWithDetails(
			"org.kyb_status_superadmin_only",
			"only a platform superadmin can change kyb_status; an owner can only request a review (pending)",
			r,
			map[string]any{"field": "kyb_status"},
		))
		return
	}

	updated, hidden, err := h.updateOrgTx(ctx, orgID, req, legalForm, branding,
		legalName, taxID, taxScheme, registrationNumber, line1, line2, postalCode, city, addressCountry, email, phone, website, kybStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("org.not_found", "organization not found", r))
			return
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
				"org.duplicate",
				"an organization with that name or slug already exists",
				r,
			))
			return
		}
		h.logger.Error("org: update failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"org.update_failed", "failed to update organization", r,
		))
		return
	}

	// AB-45b / AB-45c: logo_media_id write path — validate ownership + set or clear.
	// Uses tri-state optionalString: absent=skip, null=clear, non-empty string=set.
	if req.LogoMediaID.Present {
		if req.LogoMediaID.Value == nil {
			// JSON null → clear the logo.
			cleared, clearErr := h.orgQueries.PatchOrgLogoMediaID(ctx, orgID, nil)
			if clearErr != nil {
				h.logger.Error("org: clear logo_media_id failed", slog.String("error", clearErr.Error()))
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
					"org.logo_clear_failed", "failed to clear organization logo", r,
				))
				return
			}
			updated = cleared
		} else {
			mediaID, parseErr := uuid.Parse(strings.TrimSpace(*req.LogoMediaID.Value))
			if parseErr != nil {
				httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
					"org.invalid_logo_media_id", "logo_media_id must be a valid UUID", r,
					map[string]any{"field": "logo_media_id"},
				))
				return
			}
			// Verify media object belongs to this org with owner_type='org_logo'.
			ownerType, mediaOrgID, ownerErr := h.orgQueries.GetMediaObjectOwnerType(ctx, mediaID)
			if ownerErr != nil || ownerType != "org_logo" || mediaOrgID == nil || *mediaOrgID != orgID {
				httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
					"org.invalid_logo_media_id",
					"media object does not exist, is not an org_logo, or belongs to a different organization",
					r,
					map[string]any{"field": "logo_media_id"},
				))
				return
			}
			patched, patchErr := h.orgQueries.PatchOrgLogoMediaID(ctx, orgID, &mediaID)
			if patchErr != nil {
				h.logger.Error("org: patch logo_media_id failed", slog.String("error", patchErr.Error()))
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
					"org.logo_update_failed", "failed to update organization logo", r,
				))
				return
			}
			updated = patched
		}
	}

	resp := responseFromOrganization(updated)
	resp.LegalForm = h.orgLegalForm(ctx, orgID)
	resp.Branding = h.orgBranding(ctx, orgID)
	out := map[string]any{"organization": resp}
	if len(hidden) > 0 {
		ids := make([]string, len(hidden))
		for i, id := range hidden {
			ids[i] = id.String()
		}
		out["seller_display_hidden"] = ids
	}
	httputil.WriteJSON(w, http.StatusOK, out)
}

// identityFieldsSent lists the members of a PATCH that change the
// organization's legal identity or its contact (what buyers see on the sales
// page, in letters and on tickets). An organization API key may not send them.
func identityFieldsSent(req updateOrgRequest) []string {
	var out []string
	for _, f := range []struct {
		name string
		v    optionalString
	}{
		{"legal_name", req.LegalName}, {"legal_form", req.LegalForm}, {"tax_id", req.TaxID},
		{"tax_id_scheme", req.TaxIDScheme}, {"registration_number", req.RegistrationNumber},
		{"legal_address_line1", req.LegalAddressLine1}, {"legal_address_line2", req.LegalAddressLine2},
		{"legal_address_postal_code", req.LegalAddressPostalCode}, {"legal_address_city", req.LegalAddressCity},
		{"legal_address_country", req.LegalAddressCountry}, {"contact_email", req.ContactEmail},
		{"contact_phone", req.ContactPhone},
	} {
		if f.v.Present {
			out = append(out, f.name)
		}
	}
	return out
}

// updateOrgTx writes the organization row, its legal form and — when a field
// the seller block needs is now empty — turns the block off on every channel
// that shows it, all in one transaction, so a sales page never shows an
// incomplete seller block (HP-4a). It answers the ids of the channels whose
// block was turned off.
func (h *Handler) updateOrgTx(ctx context.Context, orgID uuid.UUID, req updateOrgRequest, legalForm *string, branding map[string]string,
	legalName, taxID, taxScheme, registrationNumber, line1, line2, postalCode, city, addressCountry, email, phone, website *string, kybStatus string,
) (gen.OrganizationRow, []uuid.UUID, error) {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return gen.OrganizationRow{}, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := h.orgQueries.WithTx(tx)
	updated, err := q.UpdateOrganization(ctx,
		orgID, req.Name, req.Slug, req.Country, req.DefaultLocale, req.ReservationTTLSeconds,
		legalName, taxID, taxScheme, registrationNumber, line1, line2, postalCode, city, addressCountry, email, phone, website, kybStatus,
		nil,
	)
	if err != nil {
		return gen.OrganizationRow{}, nil, err
	}
	if req.LegalForm.Present {
		if _, err := q.SetOrganizationLegalForm(ctx, orgID, legalForm); err != nil {
			return gen.OrganizationRow{}, nil, err
		}
	}
	if req.Branding.Present {
		if _, err := q.SetOrganizationBranding(ctx, orgID, branding); err != nil {
			return gen.OrganizationRow{}, nil, err
		}
	}
	var hidden []uuid.UUID
	if orgSellerFieldMissing(updated) {
		if hidden, err = q.HideSellerDisplayForOrg(ctx, orgID); err != nil {
			return gen.OrganizationRow{}, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return gen.OrganizationRow{}, nil, err
	}
	return updated, hidden, nil
}

// orgSellerFieldMissing reports whether an organization-level field the seller
// block requires is empty (the channel's public e-mail is checked by hseller).
func orgSellerFieldMissing(o gen.OrganizationRow) bool {
	s := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	missing := sellerinfo.Missing(sellerinfo.Profile{
		LegalName: s(o.LegalName), TaxID: s(o.TaxID), AddressLine: s(o.LegalAddressLine1),
		City: s(o.LegalAddressCity), PostalCode: s(o.LegalAddressPostalCode), PublicEmail: "-",
	})
	return len(missing) > 0
}

// HandleDeleteOrg serves DELETE /v1/organizations/{id}.
// Performs a soft-delete (sets deleted_at = now()) and writes an audit event
// inside the same transaction. Requires JWT + "org.delete" permission.
func (h *Handler) HandleDeleteOrg(w http.ResponseWriter, r *http.Request) {
	if h.orgQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	if !h.requireOrgMembership(w, r, orgID) {
		return
	}

	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "failed to begin transaction", r,
		))
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := h.orgQueries.WithTx(tx)

	deleted, err := qtx.SoftDeleteOrganization(ctx, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("org.not_found", "organization not found", r))
			return
		}
		h.logger.Error("org: soft-delete failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"org.delete_failed", "failed to delete organization", r,
		))
		return
	}

	if h.audit != nil {
		actor, _ := auth.ActorFromContext(ctx)
		auditEv := audit.Event{
			OccurredAt:   time.Now().UTC(),
			ActorType:    "user",
			ActorID:      actor.ID,
			Action:       "v1.org.delete",
			ResourceType: "organization",
			ResourceID:   orgID.String(),
			RequestID:    logging.RequestID(ctx),
			TraceID:      logging.TraceID(ctx),
			IP:           httputil.ExtractClientIP(r),
			Metadata: map[string]any{
				"org_name": deleted.Name,
				"org_slug": deleted.Slug,
			},
		}
		if err := h.audit.WriteTx(ctx, tx, auditEv); err != nil {
			h.logger.Error("org: audit write failed", slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"org.audit_failed", "failed to write audit event", r,
			))
			return
		}
	}

	if err := tx.Commit(ctx); err != nil {
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"org.commit_failed", "failed to commit transaction", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"organization": orgResponse{
			ID:                    deleted.ID.String(),
			Name:                  deleted.Name,
			Slug:                  deleted.Slug,
			Country:               deleted.Country,
			DefaultLocale:         deleted.DefaultLocale,
			ReservationTTLSeconds: deleted.ReservationTTLSeconds,
			CreatedAt:             deleted.CreatedAt.UTC().Format(time.RFC3339),
			UpdatedAt:             deleted.UpdatedAt.UTC().Format(time.RFC3339),
		},
		"deleted": true,
	})
}
