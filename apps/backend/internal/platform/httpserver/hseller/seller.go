// Package hseller serves the owner's "Organization data" (HP-4a): the legal
// data the hosted sales page prints in its seller block, and the per-channel
// settings of that block (settings.hosted_page.show_seller and
// settings.hosted_page.public_contact), plus the buyer consent at checkout
// (settings.hosted_page.consent_required, P2), which may be switched on only
// while the seller profile is complete.
//
//	GET   /v1/organizations/{org_id}/seller-profile
//	PATCH /v1/organizations/{org_id}/channels/{channel_id}/seller-display
//
// P1a: the seller block is shown on the sales page by default once the
// profile is complete (sellerinfo.Missing is empty); only a platform
// superadmin can hide it, with seller_hidden. show_seller is a legacy flag
// that is still stored and accepted but decides nothing.
//
// Both need org.update in the path organization (the owner; the manager
// does not hold it). The legal fields themselves are written through PATCH
// /v1/organizations/{id}, which owns their formats; this package reads them
// and decides whether a channel may show them. The rules (formats, what is
// required, the personal-mailbox hint) live in platform/sellerinfo.
package hseller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sellerinfo"
)

// Handler serves the seller-profile routes. The caller has already passed
// the permission gate and the membership check of {org_id}.
type Handler struct {
	pool    *pgxpool.Pool
	queries *gen.Queries
	audit   audit.Writer
	logger  *slog.Logger
}

// New builds a Handler. pool may be nil, in which case every route answers 503.
func New(pool *pgxpool.Pool, auditWriter audit.Writer, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{pool: pool, audit: auditWriter, logger: logger}
	if pool != nil {
		h.queries = gen.New(pool)
	}
	return h
}

// Contact is a channel's published contact. Unset keys are omitted.
type Contact struct {
	Email string `json:"email,omitempty"`
	Phone string `json:"phone,omitempty"`
	// PhoneHidden keeps the number stored but never shown to buyers. Written
	// only when true; the default is shown.
	PhoneHidden bool `json:"phone_hidden,omitempty"`
}

// Channel is one hosted-page channel in the profile.
type Channel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// ShowSeller is the legacy flag (settings.hosted_page.show_seller); it no
	// longer decides what the page shows, SellerShown does.
	ShowSeller bool `json:"show_seller"`
	// SellerHidden: a platform superadmin hid the block of this channel.
	SellerHidden bool `json:"seller_hidden"`
	// Complete: nothing required is missing for this channel.
	Complete bool `json:"complete"`
	// SellerShown: the channel's sales page shows the seller block now
	// (Complete and not SellerHidden).
	SellerShown bool `json:"seller_shown"`
	// ConsentRequired is the stored switch: the buyer must tick "I accept the
	// sale terms" before paying (P2).
	ConsentRequired bool `json:"consent_required"`
	// ConsentActive: checkout asks for the consent now (ConsentRequired and
	// Complete - an incomplete profile turns the question off, exactly as the
	// checkout decides it).
	ConsentActive bool `json:"consent_active"`
	// ThankYouPosters: the thank-you page's "You may also like" block shows
	// posters (settings.site.thank_you_posters; true when never set).
	ThankYouPosters    bool     `json:"thank_you_posters"`
	PublicContact      *Contact `json:"public_contact"`
	EmailLooksPersonal bool     `json:"email_looks_personal"`
	// Missing lists what must be filled before ShowSeller may be turned on
	// (sellerinfo.Missing): the organization's fields plus public_email.
	Missing []string `json:"missing"`
}

// Profile is the answer of GET .../seller-profile.
type Profile struct {
	OrgID                  string   `json:"org_id"`
	OrgName                string   `json:"org_name"`
	Country                string   `json:"country"`
	LegalName              *string  `json:"legal_name"`
	LegalForm              *string  `json:"legal_form"`
	RegistrationNumber     *string  `json:"registration_number"`
	TaxIDScheme            *string  `json:"tax_id_scheme"`
	TaxID                  *string  `json:"tax_id"`
	LegalAddressLine1      *string  `json:"legal_address_line1"`
	LegalAddressLine2      *string  `json:"legal_address_line2"`
	LegalAddressPostalCode *string  `json:"legal_address_postal_code"`
	LegalAddressCity       *string  `json:"legal_address_city"`
	LegalAddressCountry    *string  `json:"legal_address_country"`
	Missing                []string `json:"missing"`
	// Complete: no required organization field is missing (Missing is empty).
	Complete bool `json:"complete"`
	// SellerShown: at least one channel's page shows the seller block now.
	SellerShown bool      `json:"seller_shown"`
	Channels    []Channel `json:"channels"`
	// ContactFormToTelegram: buyers' messages from the sales page's contact
	// form also go to the organization's sales Telegram chat (migration 0148).
	ContactFormToTelegram bool `json:"contact_form_to_telegram"`
	// ProviderReceipt is whether the payment provider e-mails its own receipt
	// to the buyer (spec 51, decision R-6, migration 0185).
	ProviderReceipt ProviderReceipt `json:"provider_receipt"`
}

// ProviderReceipt is the organization's provider-receipt setting. Enabled is
// the owner's choice, Forced the platform operator's "always send" (only a
// platform superadmin changes it), Effective what checkout does: the provider
// is asked to e-mail its receipt when either is on. Off cannot promise that no
// receipt is sent: the organizer's own provider account may send one itself.
type ProviderReceipt struct {
	Enabled   bool `json:"enabled"`
	Forced    bool `json:"forced"`
	Effective bool `json:"effective"`
}

// personOnly refuses an organization API key: the seller's legal identity
// and the address buyers' messages go to are set by a person (the owner, or
// a platform operator), never by an integration. A key holding org.update
// could otherwise point the public contact at any mailbox.
func personOnly(w http.ResponseWriter, r *http.Request) bool {
	if actor, ok := auth.ActorFromContext(r.Context()); ok && actor.IsService() {
		httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope(
			"seller.api_key_forbidden",
			"an API key cannot read or change the seller data; the organization owner sets it in the Telegram bot",
			r,
		))
		return false
	}
	return true
}

func (h *Handler) ready(w http.ResponseWriter, r *http.Request) bool {
	if h.queries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return false
	}
	return true
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

// parseContact reads settings.hosted_page.public_contact the way the public
// page does: anything that is not an object is no contact, and neither is one
// with no e-mail, no phone and no phone_hidden flag.
func parseContact(raw []byte) *Contact {
	if len(raw) == 0 {
		return nil
	}
	var in struct {
		Email       any `json:"email"`
		Phone       any `json:"phone"`
		PhoneHidden any `json:"phone_hidden"`
	}
	if json.Unmarshal(raw, &in) != nil {
		return nil
	}
	s := func(v any) string {
		x, _ := v.(string)
		return strings.TrimSpace(x)
	}
	hidden, _ := in.PhoneHidden.(bool)
	c := Contact{Email: s(in.Email), Phone: s(in.Phone), PhoneHidden: hidden}
	if c == (Contact{}) {
		return nil
	}
	return &c
}

// orgFacts is what the required-field check reads from the organization.
func orgFacts(o gen.OrganizationRow) sellerinfo.Profile {
	return sellerinfo.Profile{
		LegalName:   str(o.LegalName),
		TaxID:       str(o.TaxID),
		AddressLine: str(o.LegalAddressLine1),
		City:        str(o.LegalAddressCity),
		PostalCode:  str(o.LegalAddressPostalCode),
	}
}

// channelMissing is sellerinfo.Missing for the organization plus one
// channel's public e-mail.
func channelMissing(o gen.OrganizationRow, c *Contact) []string {
	p := orgFacts(o)
	if c != nil {
		p.PublicEmail = c.Email
	}
	return nonNil(sellerinfo.Missing(p))
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// loadProfile reads the organization, its legal form and its hosted-page
// channels.
func (h *Handler) loadProfile(ctx context.Context, orgID uuid.UUID) (Profile, gen.OrganizationRow, error) {
	o, err := h.queries.GetOrganizationByID(ctx, orgID)
	if err != nil {
		return Profile{}, o, err
	}
	form, err := h.queries.GetOrganizationLegalForm(ctx, orgID)
	if err != nil {
		return Profile{}, o, err
	}
	rows, err := h.queries.ListSellerChannels(ctx, orgID)
	if err != nil {
		return Profile{}, o, err
	}
	toTelegram, err := h.queries.GetContactFormToTelegram(ctx, orgID)
	if err != nil {
		return Profile{}, o, err
	}
	receipt, err := h.queries.GetOrgProviderReceiptSettings(ctx, orgID)
	if err != nil {
		return Profile{}, o, err
	}
	p := Profile{
		OrgID: o.ID.String(), OrgName: o.Name, Country: o.Country,
		LegalName: o.LegalName, LegalForm: form, RegistrationNumber: o.RegistrationNumber,
		TaxIDScheme: o.TaxIDScheme, TaxID: o.TaxID,
		LegalAddressLine1: o.LegalAddressLine1, LegalAddressLine2: o.LegalAddressLine2,
		LegalAddressPostalCode: o.LegalAddressPostalCode, LegalAddressCity: o.LegalAddressCity,
		LegalAddressCountry:   o.LegalAddressCountry,
		Missing:               nonNil(sellerinfo.Missing(withEmailPlaceholder(orgFacts(o)))),
		Channels:              []Channel{},
		ContactFormToTelegram: toTelegram,
		ProviderReceipt:       ProviderReceipt{Enabled: receipt.Enabled, Forced: receipt.Forced, Effective: receipt.Effective()},
	}
	p.Complete = len(p.Missing) == 0
	for _, row := range rows {
		c := parseContact(row.PublicContact)
		ch := Channel{
			ID: row.ID.String(), Name: row.Name, ShowSeller: row.ShowSeller, PublicContact: c,
			SellerHidden: row.SellerHidden,
			Missing:      channelMissing(o, c),
		}
		ch.Complete = len(ch.Missing) == 0
		ch.SellerShown = ch.Complete && !ch.SellerHidden
		ch.ConsentRequired = row.ConsentRequired
		ch.ThankYouPosters = row.ThankYouPosters
		ch.ConsentActive = ch.ConsentRequired && ch.Complete
		p.SellerShown = p.SellerShown || ch.SellerShown
		if c != nil && c.Email != "" {
			ch.EmailLooksPersonal = sellerinfo.LooksPersonalEmail(c.Email)
		}
		p.Channels = append(p.Channels, ch)
	}
	return p, o, nil
}

// DataComplete reports whether the organization's seller data is done: the
// organization-level profile is Complete and no channel lacks data of its own
// (every channel is either shown or hidden by the operator). This is the rule
// the bot's organization card applies to the same profile.
func (p Profile) DataComplete() bool {
	if !p.Complete {
		return false
	}
	for _, ch := range p.Channels {
		if !ch.SellerHidden && !ch.SellerShown {
			return false
		}
	}
	return true
}

// SellerDataComplete loads the organization's seller profile the way
// GET .../seller-profile does and answers Profile.DataComplete. It writes
// nothing and needs no caller in the context. An unknown organization is
// pgx.ErrNoRows.
func (h *Handler) SellerDataComplete(ctx context.Context, orgID uuid.UUID) (bool, error) {
	if h.queries == nil {
		return false, errors.New("hseller: database is not available")
	}
	p, _, err := h.loadProfile(ctx, orgID)
	if err != nil {
		return false, err
	}
	return p.DataComplete(), nil
}

// withEmailPlaceholder makes the organization-level list ignore the public
// e-mail, which belongs to a channel.
func withEmailPlaceholder(p sellerinfo.Profile) sellerinfo.Profile {
	p.PublicEmail = "-"
	return p
}

// HandleGetProfile serves GET /v1/organizations/{org_id}/seller-profile.
func (h *Handler) HandleGetProfile(w http.ResponseWriter, r *http.Request) {
	if !personOnly(w, r) || !h.ready(w, r) {
		return
	}
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	p, _, err := h.loadProfile(r.Context(), orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("org.not_found", "organization not found", r))
			return
		}
		h.logger.Error("seller: profile read failed", slog.String("org_id", orgID.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("seller.read_failed", "could not read the organization data, please try again", r))
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"seller_profile": p})
}

// optional is a tri-state JSON member: absent, null, or a value.
type optional[T any] struct {
	Present bool
	Null    bool
	Value   T
}

func (o *optional[T]) UnmarshalJSON(b []byte) error {
	o.Present = true
	if string(b) == "null" {
		o.Null = true
		return nil
	}
	return json.Unmarshal(b, &o.Value)
}

type contactPatch struct {
	Email       optional[string] `json:"email"`
	Phone       optional[string] `json:"phone"`
	PhoneHidden optional[bool]   `json:"phone_hidden"`
}

type displayPatch struct {
	ShowSeller      optional[bool]         `json:"show_seller"`
	SellerHidden    optional[bool]         `json:"seller_hidden"`
	PublicContact   optional[contactPatch] `json:"public_contact"`
	ConsentRequired optional[bool]         `json:"consent_required"`
	ThankYouPosters optional[bool]         `json:"thank_you_posters"`
}

// HandlePatchDisplay serves PATCH
// /v1/organizations/{org_id}/channels/{channel_id}/seller-display.
//
// Body members are tri-state: an absent member keeps the stored value,
// public_contact null removes the whole contact, an inner email/phone null or
// "" clears that one. public_contact.phone_hidden (true or false, never null)
// keeps the number but hides it from buyers; it survives clearing or retyping
// the phone and the e-mail. seller_hidden is changed by a platform superadmin only
// (403 seller.hide_superadmin_only). show_seller true is refused with 422 seller.incomplete
// (details.missing) while a required field is empty, and so is clearing the
// e-mail of a channel that keeps the block on. consent_required true (P2) is
// refused the same way, and so is clearing the e-mail of a channel that keeps
// the consent on.
func (h *Handler) HandlePatchDisplay(w http.ResponseWriter, r *http.Request) {
	if !personOnly(w, r) || !h.ready(w, r) || h.pool == nil {
		return
	}
	ctx := r.Context()
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	channelID, ok := httputil.UUIDPathParam(w, r, "channel_id")
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if err != nil || len(strings.TrimSpace(string(body))) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("seller.invalid_body", "the request body is empty; send show_seller or public_contact", r))
		return
	}
	var req displayPatch
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("seller.invalid_body", "the request body is not valid JSON for this route", r))
		return
	}
	if req.ShowSeller.Present && req.ShowSeller.Null {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("seller.invalid_body", "show_seller must be true or false", r, map[string]any{"field": "show_seller"}))
		return
	}
	if req.ConsentRequired.Present && req.ConsentRequired.Null {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("seller.invalid_body", "consent_required must be true or false", r, map[string]any{"field": "consent_required"}))
		return
	}
	if req.ThankYouPosters.Present && req.ThankYouPosters.Null {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("seller.invalid_body", "thank_you_posters must be true or false", r, map[string]any{"field": "thank_you_posters"}))
		return
	}
	if req.SellerHidden.Present && req.SellerHidden.Null {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("seller.invalid_body", "seller_hidden must be true or false", r, map[string]any{"field": "seller_hidden"}))
		return
	}

	// A null public_contact leaves Value empty, so its flag is never Present.
	if flag := req.PublicContact.Value.PhoneHidden; flag.Present && flag.Null {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("seller.invalid_body", "public_contact.phone_hidden must be true or false", r, map[string]any{"field": "public_contact.phone_hidden"}))
		return
	}

	profile, org, err := h.loadProfile(ctx, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("org.not_found", "organization not found", r))
			return
		}
		h.logger.Error("seller: profile read failed", slog.String("org_id", orgID.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("seller.read_failed", "could not read the organization data, please try again", r))
		return
	}
	var cur *Channel
	for i := range profile.Channels {
		if profile.Channels[i].ID == channelID.String() {
			cur = &profile.Channels[i]
			break
		}
	}
	if cur == nil {
		// Another organization's channel, an unknown one, or one without a
		// hosted page: the route's own 404, never a hint which.
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("seller.channel_not_found", "this organization has no sales page channel with that id", r))
		return
	}

	// Hiding the block (or showing it again) is the operator's decision. A
	// request that repeats the stored value changes nothing and is allowed.
	hiddenChanged := req.SellerHidden.Present && req.SellerHidden.Value != cur.SellerHidden
	if hiddenChanged && !auth.HasSuperadminOrgAccess(ctx) {
		httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope(
			"seller.hide_superadmin_only",
			"only the platform operator can hide or show the seller block; it is shown on the sales page as soon as the organization data is complete",
			r,
		))
		return
	}

	next := Contact{}
	if cur.PublicContact != nil {
		next = *cur.PublicContact
	}
	contactChanged := false
	if req.PublicContact.Present {
		contactChanged = true
		if req.PublicContact.Null {
			next = Contact{}
		} else {
			cp := req.PublicContact.Value
			if cp.Email.Present {
				next.Email = ""
				if !cp.Email.Null && strings.TrimSpace(cp.Email.Value) != "" {
					email, ok := sellerinfo.NormalizeEmail(cp.Email.Value)
					if !ok {
						httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("seller.invalid_email", "this does not look like an e-mail address; please check it, for example tickets@example.com", r, map[string]any{"field": "public_contact.email"}))
						return
					}
					next.Email = email
				}
			}
			if cp.Phone.Present {
				next.Phone = ""
				if !cp.Phone.Null && strings.TrimSpace(cp.Phone.Value) != "" {
					phone, ok := sellerinfo.NormalizePhone(cp.Phone.Value)
					if !ok {
						httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails("seller.invalid_phone", "this does not look like a phone number; please use digits with the country code, for example +34 600 000 000", r, map[string]any{"field": "public_contact.phone"}))
						return
					}
					next.Phone = phone
				}
			}
			if cp.PhoneHidden.Present {
				next.PhoneHidden = cp.PhoneHidden.Value
			}
		}
	}
	show := cur.ShowSeller
	if req.ShowSeller.Present {
		show = req.ShowSeller.Value
	}
	missing := channelMissing(org, &next)
	// Refuse a request that asks for the block while data is missing, or that
	// takes the e-mail away from a channel that keeps the block on. An edit
	// of the phone alone on an older, incomplete channel is not blocked.
	askedOn := req.ShowSeller.Present && req.ShowSeller.Value
	losingEmail := show && contactChanged && next.Email == "" && cur.PublicContact != nil && cur.PublicContact.Email != ""
	// The buyer consent (P2) names the seller's legal name and needs the same
	// complete profile: asking for it, or taking the e-mail away from a
	// channel that keeps it on, is refused while data is missing.
	consent := cur.ConsentRequired
	if req.ConsentRequired.Present {
		consent = req.ConsentRequired.Value
	}
	if consentRefused(consent, req.ConsentRequired.Present && req.ConsentRequired.Value, contactChanged, cur.PublicContact, next, missing) {
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
			"seller.incomplete",
			"the buyer consent cannot be switched on yet: please fill in the fields listed in details.missing first",
			r, map[string]any{"missing": missing},
		))
		return
	}
	if show && len(missing) > 0 && (askedOn || losingEmail) {
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
			"seller.incomplete",
			"the seller data cannot be shown yet: please fill in the fields listed in details.missing first",
			r, map[string]any{"missing": missing},
		))
		return
	}

	var contactJSON []byte
	if next != (Contact{}) {
		contactJSON, _ = json.Marshal(next)
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.writeFailed(w, r, orgID, err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	updated, err := h.queries.WithTx(tx).SetChannelSellerDisplay(ctx, channelID, orgID, show, contactJSON)
	if err != nil {
		h.writeFailed(w, r, orgID, err)
		return
	}
	if !updated {
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("seller.channel_not_found", "this organization has no sales page channel with that id", r))
		return
	}
	if consent != cur.ConsentRequired {
		if _, err := h.queries.WithTx(tx).SetChannelConsentRequired(ctx, channelID, orgID, consent); err != nil {
			h.writeFailed(w, r, orgID, err)
			return
		}
	}
	posters := cur.ThankYouPosters
	if req.ThankYouPosters.Present {
		posters = req.ThankYouPosters.Value
		if posters != cur.ThankYouPosters {
			if _, err := h.queries.WithTx(tx).SetChannelThankYouPosters(ctx, channelID, orgID, posters); err != nil {
				h.writeFailed(w, r, orgID, err)
				return
			}
		}
	}
	hidden := cur.SellerHidden
	if hiddenChanged {
		hidden = req.SellerHidden.Value
		if _, err := h.queries.WithTx(tx).SetChannelSellerHidden(ctx, channelID, orgID, hidden); err != nil {
			h.writeFailed(w, r, orgID, err)
			return
		}
	}
	if h.audit != nil {
		actor, _ := auth.ActorFromContext(ctx)
		// No address in the audit row: only what changed.
		if err := h.audit.WriteTx(ctx, tx, audit.Event{
			OccurredAt:   time.Now().UTC(),
			ActorType:    "user", // rewritten to api_key by audit.WithServiceActor
			ActorID:      actor.ID,
			Action:       "v1.channel.seller_display_update",
			ResourceType: "sales_channel",
			ResourceID:   channelID.String(),
			RequestID:    logging.RequestID(ctx),
			TraceID:      logging.TraceID(ctx),
			IP:           httputil.ExtractClientIP(r),
			Metadata: map[string]any{
				"org_id":            orgID.String(),
				"show_seller":       show,
				"seller_hidden":     hidden,
				"consent_required":  consent,
				"thank_you_posters": posters,
				"contact_changed":   contactChanged,
				"has_email":         next.Email != "",
				"has_phone":         next.Phone != "",
				"phone_hidden":      next.PhoneHidden,
			},
		}); err != nil {
			h.writeFailed(w, r, orgID, err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		h.writeFailed(w, r, orgID, err)
		return
	}
	after, _, err := h.loadProfile(ctx, orgID)
	if err != nil {
		h.writeFailed(w, r, orgID, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"seller_profile": after})
}

// consentRefused is the P2 rule of the seller-display route: with the consent
// switch ending at consent, a request is refused while a required field is
// missing when it asks for the consent (askedOn) or when it takes the public
// e-mail away from a channel that keeps the consent on. A request that only
// switches the consent off, or touches nothing the consent needs, passes.
func consentRefused(consent, askedOn, contactChanged bool, cur *Contact, next Contact, missing []string) bool {
	if !consent || len(missing) == 0 {
		return false
	}
	losingEmail := contactChanged && next.Email == "" && cur != nil && cur.Email != ""
	return askedOn || losingEmail
}

func (h *Handler) writeFailed(w http.ResponseWriter, r *http.Request, orgID uuid.UUID, err error) {
	h.logger.Error("seller: display update failed", slog.String("org_id", orgID.String()), slog.String("error", err.Error()))
	httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("seller.update_failed", "could not save the change, please try again", r))
}

// HandlePatchProfile serves PATCH /v1/organizations/{org_id}/seller-profile:
// the organization-wide switches. Every key is optional, at least one is
// required:
//
//   - contact_form_to_telegram: the contact form's Telegram leg;
//   - provider_receipt_enabled: the owner's choice, the payment provider
//     e-mails its own receipt to the buyer (spec 51, decision R-6);
//   - provider_receipt_forced: "always send", which overrides the owner. Only
//     a platform superadmin changes it (403
//     seller.provider_receipt_forced_superadmin_only otherwise); repeating the
//     stored value is allowed to anyone.
func (h *Handler) HandlePatchProfile(w http.ResponseWriter, r *http.Request) {
	if !personOnly(w, r) || !h.ready(w, r) || h.pool == nil {
		return
	}
	ctx := r.Context()
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("seller.invalid_body", "the request body is not valid JSON for this route", r))
		return
	}
	var req struct {
		ContactFormToTelegram  *bool `json:"contact_form_to_telegram"`
		ProviderReceiptEnabled *bool `json:"provider_receipt_enabled"`
		ProviderReceiptForced  *bool `json:"provider_receipt_forced"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() ||
		(req.ContactFormToTelegram == nil && req.ProviderReceiptEnabled == nil && req.ProviderReceiptForced == nil) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("seller.invalid_body",
			"send contact_form_to_telegram, provider_receipt_enabled or provider_receipt_forced as true or false", r))
		return
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.writeFailed(w, r, orgID, err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := h.queries.WithTx(tx)
	metadata := map[string]any{"org_id": orgID.String()}
	action := "v1.organization.contact_form_update"
	if req.ProviderReceiptForced != nil {
		stored, err := q.GetOrgProviderReceiptSettings(ctx, orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("org.not_found", "organization not found", r))
			return
		}
		if err != nil {
			h.writeFailed(w, r, orgID, err)
			return
		}
		if stored.Forced != *req.ProviderReceiptForced && !auth.HasSuperadminOrgAccess(ctx) {
			httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope(
				"seller.provider_receipt_forced_superadmin_only",
				"only the platform operator can change \"always send the provider receipt\"", r))
			return
		}
		if _, err := q.SetOrgProviderReceiptForced(ctx, orgID, *req.ProviderReceiptForced); err != nil {
			h.writeOrgUpdateFailed(w, r, orgID, err)
			return
		}
		metadata["provider_receipt_forced"] = *req.ProviderReceiptForced
		action = "v1.organization.provider_receipt_update"
	}
	if req.ProviderReceiptEnabled != nil {
		if _, err := q.SetOrgProviderReceiptEnabled(ctx, orgID, *req.ProviderReceiptEnabled); err != nil {
			h.writeOrgUpdateFailed(w, r, orgID, err)
			return
		}
		metadata["provider_receipt_enabled"] = *req.ProviderReceiptEnabled
		action = "v1.organization.provider_receipt_update"
	}
	if req.ContactFormToTelegram != nil {
		updated, err := q.SetContactFormToTelegram(ctx, orgID, *req.ContactFormToTelegram)
		if err != nil {
			h.writeFailed(w, r, orgID, err)
			return
		}
		if !updated {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("org.not_found", "organization not found", r))
			return
		}
		metadata["contact_form_to_telegram"] = *req.ContactFormToTelegram
		if action != "v1.organization.contact_form_update" {
			action = "v1.organization.settings_update"
		}
	}
	if h.audit != nil {
		actor, _ := auth.ActorFromContext(ctx)
		if err := h.audit.WriteTx(ctx, tx, audit.Event{
			OccurredAt:   time.Now().UTC(),
			ActorType:    "user", // rewritten to api_key by audit.WithServiceActor
			ActorID:      actor.ID,
			Action:       action,
			ResourceType: "organization",
			ResourceID:   orgID.String(),
			RequestID:    logging.RequestID(ctx),
			TraceID:      logging.TraceID(ctx),
			IP:           httputil.ExtractClientIP(r),
			Metadata:     metadata,
		}); err != nil {
			h.writeFailed(w, r, orgID, err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		h.writeFailed(w, r, orgID, err)
		return
	}
	after, _, err := h.loadProfile(ctx, orgID)
	if err != nil {
		h.writeFailed(w, r, orgID, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"seller_profile": after})
}

// writeOrgUpdateFailed answers a failed organization-row update: 404 when the
// organization is gone, else the generic failure.
func (h *Handler) writeOrgUpdateFailed(w http.ResponseWriter, r *http.Request, orgID uuid.UUID, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("org.not_found", "organization not found", r))
		return
	}
	h.writeFailed(w, r, orgID, err)
}
