// public_page_seller.go builds the SELLER and PROMOTER blocks of the hosted
// sales page. A buyer is entitled to know who sells the ticket, so the block
// is shown by default as soon as the seller's profile is complete
// (sellerinfo.Missing is empty: legal name, tax number, street, city, postal
// code and the channel's public e-mail). Only a platform superadmin can keep
// it off, with settings.hosted_page.seller_hidden (P1a, owner decision
// 2026-10-14). The older settings.hosted_page.show_seller is still stored but
// no longer decides anything on this page.
//
// Every value comes from the page's OWN organization. A contact is published
// only from settings.hosted_page.public_contact of the channel; the
// organization's contact_email / contact_phone are never read, because they
// may hold a person's private login address. Since the contact form (HP
// contact form, 2026-10-13) not even the channel's public e-mail is
// published: buyers write through the form (contact_form), the address only
// receives the messages. The public phone is still printed, unless the
// organizer hid it (public_contact.phone_hidden): the number stays stored,
// buyers get neither it nor the flag.
package hfeed

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sellerinfo"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/whitelabel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/withdrawal"
)

// hostedPageSellerAddress is the seller's registered address. Empty parts
// are omitted.
type hostedPageSellerAddress struct {
	Line1      string `json:"line1,omitempty"`
	Line2      string `json:"line2,omitempty"`
	City       string `json:"city,omitempty"`
	PostalCode string `json:"postal_code,omitempty"`
	Country    string `json:"country,omitempty"`
}

// hostedPageSellerContact is the contact the operator chose to publish for a
// channel. Unset keys are omitted.
type hostedPageSellerContact struct {
	Email string `json:"email,omitempty"`
	Phone string `json:"phone,omitempty"`
	// PhoneHidden is read from the settings and never sent to buyers.
	PhoneHidden bool `json:"-"`
}

// hostedPageSellerResponse is the legal identity of the seller of record.
type hostedPageSellerResponse struct {
	LegalName          string                   `json:"legal_name"`
	LegalForm          string                   `json:"legal_form,omitempty"`
	TaxID              string                   `json:"tax_id,omitempty"`
	TaxScheme          string                   `json:"tax_scheme,omitempty"`
	RegistrationNumber string                   `json:"registration_number,omitempty"`
	Address            *hostedPageSellerAddress `json:"address,omitempty"`
	Country            string                   `json:"country,omitempty"`
	PublicContact      *hostedPageSellerContact `json:"public_contact,omitempty"`
}

// hostedPagePromoterResponse names the promoter an event is shown under.
type hostedPagePromoterResponse struct {
	Name string `json:"name"`
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

// sellerComplete reports whether the row carries everything the block needs
// (sellerinfo.Missing is empty). The channel's public e-mail is part of it,
// though the page never prints it.
func sellerComplete(row gen.HostedPageSellerRow) bool {
	p := sellerinfo.Profile{
		LegalName:   deref(row.LegalName),
		TaxID:       deref(row.TaxID),
		AddressLine: deref(row.AddressLine1),
		City:        deref(row.AddressCity),
		PostalCode:  deref(row.AddressPostalCode),
	}
	if c := parsePublicContact(row.PublicContact); c != nil {
		p.PublicEmail = c.Email
	}
	return len(sellerinfo.Missing(p)) == 0
}

// buildSeller turns the stored row into the public block. It returns nil when
// the profile is incomplete or a platform superadmin hid the block.
func buildSeller(row gen.HostedPageSellerRow) *hostedPageSellerResponse {
	if row.SellerHidden || !sellerComplete(row) {
		return nil
	}
	s := &hostedPageSellerResponse{
		LegalName:          deref(row.LegalName),
		LegalForm:          deref(row.LegalForm),
		TaxID:              deref(row.TaxID),
		TaxScheme:          deref(row.TaxIDScheme),
		RegistrationNumber: deref(row.RegistrationNumber),
	}
	if s.LegalName == "" {
		s.LegalName = strings.TrimSpace(row.OrgName)
	}
	country := strings.ToUpper(deref(row.AddressCountry))
	if country == "" {
		country = strings.ToUpper(strings.TrimSpace(row.OrgCountry))
	}
	s.Country = country
	addr := hostedPageSellerAddress{
		Line1:      deref(row.AddressLine1),
		Line2:      deref(row.AddressLine2),
		City:       deref(row.AddressCity),
		PostalCode: deref(row.AddressPostalCode),
	}
	if addr.Line1 != "" || addr.Line2 != "" || addr.City != "" || addr.PostalCode != "" {
		addr.Country = country
		s.Address = &addr
	}
	s.PublicContact = publishedContact(row.PublicContact)
	return s
}

// publishedContact is the part of public_contact the page may print: the
// phone, when the organizer did not hide it. The e-mail is never published;
// it only receives the contact form's messages.
func publishedContact(raw []byte) *hostedPageSellerContact {
	c := parsePublicContact(raw)
	if c == nil || c.Phone == "" || c.PhoneHidden {
		return nil
	}
	return &hostedPageSellerContact{Phone: c.Phone}
}

// hostedPageContactForm tells the page whether to offer the "Write to the
// organizer" form, with which Turnstile site key and which privacy policy the
// consent links to. It never carries the address the messages go to.
type hostedPageContactForm struct {
	Available        bool   `json:"available"`
	TurnstileSiteKey string `json:"turnstile_site_key,omitempty"`
	PrivacyURL       string `json:"privacy_url,omitempty"`
}

// contactForm decides the form from the channel row: offered when a message
// has somewhere to go - the channel's public e-mail, else the organization's
// own address, else its owner's account e-mail, neither of which is ever
// answered (owner rule 2026-10-13: letters of a
// hosted page without a public e-mail link this form) - and this deployment
// can check the captcha. orgReachable is asked only when the channel has no
// public e-mail; it answers a boolean from its own query, so the page's
// seller query never touches the organization's address.
//
// toOwner (owner decision 2026-10-14): the page is a promoter's, or the
// event belongs to a promoter (gen.EventPromotedSQL). Its messages go to the
// organization's owner only, so the public e-mail does not count and
// orgReachable must answer whether that owner exists.
func (h *Handler) contactForm(row gen.HostedPageSellerRow, toOwner bool, orgReachable func() bool) *hostedPageContactForm {
	if !h.contactFormReady {
		return nil
	}
	c := parsePublicContact(row.PublicContact)
	if (toOwner || c == nil || c.Email == "") && (orgReachable == nil || !orgReachable()) {
		return nil
	}
	return &hostedPageContactForm{Available: true, TurnstileSiteKey: h.contactFormSiteKey, PrivacyURL: h.contactFormPrivacyURL}
}

// parsePublicContact reads settings.hosted_page.public_contact. Anything that
// is not an object of two optional strings yields nil.
func parsePublicContact(raw []byte) *hostedPageSellerContact {
	if len(raw) == 0 {
		return nil
	}
	var in struct {
		Email       any `json:"email"`
		Phone       any `json:"phone"`
		PhoneHidden any `json:"phone_hidden"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil
	}
	str := func(v any) string {
		s, _ := v.(string)
		return strings.TrimSpace(s)
	}
	hidden, _ := in.PhoneHidden.(bool)
	c := hostedPageSellerContact{Email: str(in.Email), Phone: str(in.Phone), PhoneHidden: hidden}
	if c.Email == "" && c.Phone == "" {
		return nil
	}
	return &c
}

// sellerBlocks resolves the seller block of orgID through the channel that
// owns feedToken (empty = the organization's newest eligible channel) and,
// when eventID is set, the promoter the event is linked to. Both are nil when
// the channel keeps the block off. A lookup failure is logged and answers
// nil: the block is informational and must not turn a resolved page into a
// 500. toOwner: the form's messages go to the organization's owner only
// (contactForm).
func (h *Handler) sellerBlocks(ctx context.Context, orgID uuid.UUID, feedToken string, eventID *uuid.UUID, toOwner bool) (*hostedPageSellerResponse, *hostedPagePromoterResponse, *hostedPageContactForm) {
	row, err := h.publicFeedQueries.GetHostedPageSeller(ctx, orgID, feedToken)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			h.logger.Warn("public_page: seller lookup failed",
				slog.String("org_id", orgID.String()),
				slog.String("error", err.Error()),
			)
		}
		return nil, nil, nil
	}
	form := h.contactForm(row, toOwner, func() bool {
		recipient := h.publicFeedQueries.OrgHasPrivateRecipient
		if toOwner {
			recipient = h.publicFeedQueries.OrgOwnerReachable
		}
		ok, err := recipient(ctx, orgID)
		if err != nil {
			h.logger.Warn("public_page: contact form recipient lookup failed",
				slog.String("org_id", orgID.String()),
				slog.String("error", err.Error()),
			)
			return false
		}
		return ok
	})
	seller := buildSeller(row)
	if seller == nil {
		return nil, nil, form
	}
	if eventID == nil {
		return seller, nil, form
	}
	name, err := h.publicFeedQueries.GetHostedPageEventPromoterName(ctx, *eventID, orgID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			h.logger.Warn("public_page: promoter lookup failed",
				slog.String("event_id", eventID.String()),
				slog.String("error", err.Error()),
			)
		}
		return seller, nil, form
	}
	if name = strings.TrimSpace(name); name == "" {
		return seller, nil, form
	}
	return seller, &hostedPagePromoterResponse{Name: name}, form
}

// eventToOwner reports whether the buyers' messages about the event with
// this slug go to the organization's owner only: it belongs to a promoter
// (gen.EventPromotedSQL, the rule the send route applies too). A failed
// lookup answers true and is logged: the form then needs the owner, which
// never sends a message to an address the rule would not pick.
func (h *Handler) eventToOwner(ctx context.Context, orgID uuid.UUID, eventSlug string) bool {
	ok, err := h.publicFeedQueries.GetContactEventPromoted(ctx, orgID, eventSlug)
	if err != nil {
		h.logger.Warn("public_page: event promoter lookup failed",
			slog.String("org_id", orgID.String()),
			slog.String("error", err.Error()),
		)
		return true
	}
	return ok
}

// showWithdrawalNotice reports whether the widget must tell the buyer that
// tickets for an event on a specific date carry no right of withdrawal: the
// seller organization is in the EU/EEA. A failed lookup answers false and is
// logged; an unknown country is false by the rule itself.
func (h *Handler) showWithdrawalNotice(ctx context.Context, orgID uuid.UUID) bool {
	c, err := h.publicFeedQueries.GetSellerCountries(ctx, orgID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			h.logger.Warn("public_feed: seller country lookup failed",
				slog.String("org_id", orgID.String()),
				slog.String("error", err.Error()),
			)
		}
		return false
	}
	return withdrawal.ForSeller(c.LegalAddressCountry, c.Country)
}

// whiteLabelForEvent reports whether the event's brand has white label today
// (spec 08_architecture/53). A failed lookup answers false (the badge stays)
// and is logged: it never fails the page.
func (h *Handler) whiteLabelForEvent(ctx context.Context, eventID uuid.UUID) bool {
	if h.publicFeedQueries == nil {
		return false
	}
	on, err := whitelabel.New(h.publicFeedQueries).Event(ctx, eventID)
	if err != nil {
		h.logger.Warn("public_feed: white label lookup failed",
			slog.String("event_id", eventID.String()),
			slog.String("error", err.Error()),
		)
		return false
	}
	return on
}
