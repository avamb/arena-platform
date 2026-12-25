// Package provisioning creates the rows a new organizer needs to start
// selling: the organization, its legal fields, a direct-merchant sales channel
// with a public sales page, the owner account and — when the applicant came
// from Telegram — the bot link.
//
// It runs on a caller-supplied transaction so an approval either leaves a
// complete workspace or nothing (08_architecture/34_onboarding_applications_ru.md §6).
// It never turns on merchant_of_record, never sets kyb_status to anything but
// the default and never stores payment-provider keys: the owner enters those
// after signing in.
package provisioning

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/accountclaim"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/authemail"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventslug"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/geoslug"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sellerinfo"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/users"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worldgeo"
)

// OwnerRole is the membership role of the person who runs the organization.
const OwnerRole = "org_admin"

// passwordSetupTTL is how long the owner's set-your-password link lives.
const passwordSetupTTL = 7 * 24 * time.Hour

// passwordSetupEmailMaxAttempts matches the self-service password-reset job.
const passwordSetupEmailMaxAttempts = worker.LetterMaxAttempts

// ErrDuplicate means an organization with that name (or slug) already exists.
var ErrDuplicate = errors.New("provisioning: an organization with that name already exists")

// maxSlugAttempts bounds the search for a free slug.
const maxSlugAttempts = 50

// WorkspaceInput is everything CreateWorkspace needs.
type WorkspaceInput struct {
	OrgName string
	// LegalName and the fields below are copied onto the organization; empty
	// strings are stored as NULL.
	LegalName          string
	LegalForm          string // migration 0146; longer than 80 runes is dropped
	Country            string
	Locale             string
	TaxID              string
	TaxIDScheme        string // the form's scheme: vat, ico, ein, other
	RegistrationNumber string
	AddressLine1       string
	AddressPostalCode  string
	AddressCity        string
	AddressCountry     string
	Website            string
	// ContactEmail is a deliberately public contact address of the
	// organization. Never pass a person's login e-mail here.
	ContactEmail string
	ContactPhone string

	OwnerEmail     string
	OwnerFirstName string
	OwnerLastName  string

	// PaymentProvider is the form's choice; a provider whose module renders a
	// hosted payment page is taken as is, anything else starts on the default
	// provider (paymodules.ChannelProviderForChoice) and the owner changes it.
	PaymentProvider string
	// FeePercent is the channel's service charge, "0.00" when empty.
	FeePercent string

	// TelegramUserID, when set, links the owner's Telegram account to the bot.
	// Pass it only when that account is known to read OwnerEmail (it entered the
	// e-mailed code in the bot). A live link of the account to another person
	// is left as it is.
	TelegramUserID   *int64
	TelegramUsername *string

	Now time.Time
}

// Workspace is what was created.
type Workspace struct {
	OrgID     uuid.UUID
	Slug      string
	ChannelID uuid.UUID
	OwnerID   uuid.UUID
	// OwnerCreated is true when the owner's set-your-password letter was
	// queued: a new account, or an existing one that accountclaim reset
	// (unconfirmed address, no membership, no Telegram link).
	OwnerCreated bool
	// TelegramLinked is true when TelegramUserID now speaks as the owner.
	TelegramLinked bool
	// CreatedCountry is set when the organization's country was not in the
	// arena reference and CreateWorkspace added it from the world table
	// (worldgeo.Ensure). The caller queues the "new country" notification of
	// the platform administrators on the same transaction.
	CreatedCountry *worldgeo.Reference
}

// CreateWorkspace creates the workspace on tx. The caller commits.
func CreateWorkspace(ctx context.Context, tx pgx.Tx, in WorkspaceInput) (Workspace, error) {
	var ws Workspace
	q := gen.New(tx)
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	if strings.TrimSpace(in.OrgName) == "" {
		return ws, errors.New("provisioning: organization name is required")
	}
	email, err := users.NormalizeEmail(in.OwnerEmail)
	if err != nil {
		return ws, fmt.Errorf("provisioning: owner e-mail: %w", err)
	}
	locale := in.Locale
	if locale == "" {
		locale = "en"
	}

	slug, err := freeSlug(ctx, q, in.OrgName)
	if err != nil {
		return ws, err
	}
	org, err := q.InsertOrganization(ctx, in.OrgName, slug, in.Country, locale, 1200)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ws, ErrDuplicate
		}
		return ws, fmt.Errorf("provisioning: insert organization: %w", err)
	}
	ws.OrgID, ws.Slug = org.ID, org.Slug

	// A country outside the arena reference comes in with its organization
	// (spec 64 section 2.1.1). A code the world table does not know either is
	// left as it is: the application form refuses one, so only an old answer
	// can carry it, and approval must not fail on it.
	if strings.TrimSpace(in.Country) != "" {
		ref, created, err := worldgeo.Ensure(ctx, tx, in.Country)
		switch {
		case errors.Is(err, worldgeo.ErrUnknownCountry):
		case err != nil:
			return ws, fmt.Errorf("provisioning: country: %w", err)
		case created:
			ws.CreatedCountry = &ref
		}
	}

	taxScheme, taxNumber := OrgTax(in.TaxIDScheme, in.Country, in.TaxID)
	if _, err := tx.Exec(ctx, `
UPDATE organizations SET
    legal_name = $2, tax_id = $3, tax_id_scheme = $4, registration_number = $5,
    legal_address_line1 = $6, legal_address_postal_code = $7, legal_address_city = $8,
    legal_address_country = $9, contact_email = $10, contact_phone = $11, website_url = $12,
    legal_form = $13,
    updated_at = now()
WHERE id = $1`,
		org.ID, nullable(in.LegalName), nullable(taxNumber), nullable(taxScheme),
		nullable(in.RegistrationNumber), nullable(in.AddressLine1), nullable(in.AddressPostalCode),
		nullable(in.AddressCity), nullable(in.AddressCountry), nullable(in.ContactEmail),
		nullable(in.ContactPhone), nullable(in.Website), legalForm(in.LegalForm),
	); err != nil {
		return ws, fmt.Errorf("provisioning: set legal fields: %w", err)
	}

	// The form's choice when it names a module with a hosted payment page,
	// otherwise the default provider; the owner changes it later (PAY-02).
	provider, _ := paymodules.ChannelProviderForChoice(in.PaymentProvider)
	fee := in.FeePercent
	if fee == "" {
		fee = "0.00"
	}
	channel, err := q.InsertSalesChannel(ctx, org.ID, "Website", "direct_merchant", provider, nil, fee, nil, []byte(`{}`))
	if err != nil {
		return ws, fmt.Errorf("provisioning: insert sales channel: %w", err)
	}
	ws.ChannelID = channel.ID
	if _, err := q.EnableChannelHostedPage(ctx, channel.ID, org.ID); err != nil {
		return ws, fmt.Errorf("provisioning: enable sales page: %w", err)
	}

	if err := ensureOwner(ctx, tx, q, &ws, email, in, locale, org.Name); err != nil {
		return ws, err
	}
	if in.TelegramUserID != nil {
		if ws.TelegramLinked, err = linkTelegram(ctx, tx, *in.TelegramUserID, ws.OwnerID, in.TelegramUsername, botLocale(locale), org.ID); err != nil {
			return ws, err
		}
	}
	return ws, nil
}

// linkTelegram is gen.UpsertBotTelegramLink with the rule of "Connect
// Telegram" in the same statement: a live link of the Telegram account to
// another person is kept, and linked is false. A revoked link is free.
func linkTelegram(ctx context.Context, tx pgx.Tx, telegramUserID int64, ownerID uuid.UUID, username *string, locale string, orgID uuid.UUID) (linked bool, err error) {
	tag, err := tx.Exec(ctx, `
INSERT INTO bot_telegram_links AS l (telegram_user_id, user_id, telegram_username, locale, current_org_id)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (telegram_user_id) DO UPDATE
SET    user_id           = EXCLUDED.user_id,
       telegram_username = EXCLUDED.telegram_username,
       locale            = EXCLUDED.locale,
       current_org_id    = EXCLUDED.current_org_id,
       revoked_at        = NULL,
       updated_at        = now()
WHERE  l.user_id = EXCLUDED.user_id OR l.revoked_at IS NOT NULL`, telegramUserID, ownerID, username, locale, orgID)
	if err != nil {
		return false, fmt.Errorf("provisioning: link bot: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ensureOwner finds or creates the owner, gives them the owner membership and,
// for a brand-new account or an existing one that accountclaim resets
// (unconfirmed address, no membership, no Telegram link), queues the
// set-your-password e-mail.
func ensureOwner(ctx context.Context, tx pgx.Tx, q *gen.Queries, ws *Workspace, email string, in WorkspaceInput, locale, orgName string) error {
	existing, err := q.GetUserByEmail(ctx, email)
	switch {
	case err == nil:
		if existing.DeactivatedAt != nil {
			return errors.New("provisioning: the owner's account is deactivated")
		}
		ws.OwnerID = existing.ID
		// An account that accountclaim selects gets a fresh secret and the
		// set-your-password letter, like a new account. It runs before the
		// owner membership below is written.
		claimed, _, claimErr := accountclaim.Claim(ctx, tx, existing.EmailVerifiedAt, accountclaim.SetupLetter{
			UserID:      existing.ID,
			Email:       email,
			OrgName:     orgName,
			ExpiresAt:   in.Now.Add(passwordSetupTTL),
			MaxAttempts: passwordSetupEmailMaxAttempts,
		})
		if claimErr != nil {
			return fmt.Errorf("provisioning: reset unconfirmed owner: %w", claimErr)
		}
		ws.OwnerCreated = claimed
	case errors.Is(err, pgx.ErrNoRows):
		secret, tokenErr := users.GenerateVerificationToken()
		if tokenErr != nil {
			return fmt.Errorf("provisioning: account secret: %w", tokenErr)
		}
		hash, hashErr := users.HashPassword(secret)
		if hashErr != nil {
			return fmt.Errorf("provisioning: hash account secret: %w", hashErr)
		}
		created, insErr := q.InsertUser(ctx, email, hash, botLocale(locale))
		if insErr != nil {
			return fmt.Errorf("provisioning: insert owner: %w", insErr)
		}
		ws.OwnerID, ws.OwnerCreated = created.ID, true
		first, last := nullable(in.OwnerFirstName), nullable(in.OwnerLastName)
		if first != nil || last != nil {
			if err := q.SetUserName(ctx, created.ID, first, last); err != nil {
				return fmt.Errorf("provisioning: set owner name: %w", err)
			}
		}
		setupToken, tokErr := users.GenerateVerificationToken()
		if tokErr != nil {
			return fmt.Errorf("provisioning: setup token: %w", tokErr)
		}
		expires := in.Now.Add(passwordSetupTTL)
		if err := q.InsertPasswordResetToken(ctx, users.TokenHash(setupToken), created.ID, expires); err != nil {
			return fmt.Errorf("provisioning: store setup token: %w", err)
		}
		if _, err := worker.EnqueueInTx(ctx, tx, authemail.JobTypePasswordResetEmail, authemail.PasswordResetEmailPayload{
			UserID:    created.ID.String(),
			Email:     email,
			Token:     setupToken,
			ExpiresAt: expires,
			Purpose:   authemail.PurposeOrgInvitation,
			OrgName:   orgName,
		}, passwordSetupEmailMaxAttempts); err != nil {
			return fmt.Errorf("provisioning: queue setup e-mail: %w", err)
		}
	default:
		return fmt.Errorf("provisioning: look up owner: %w", err)
	}
	if _, err := q.InsertMembership(ctx, ws.OwnerID, ws.OrgID, OwnerRole); err != nil {
		return fmt.Errorf("provisioning: grant owner membership: %w", err)
	}
	return nil
}

// freeSlug derives a slug from the name and appends -2, -3, … until it is free
// in the namespace organizations and promoters share.
func freeSlug(ctx context.Context, q *gen.Queries, name string) (string, error) {
	base := geoslug.Slugify(name)
	if base == "" {
		base = "organizer"
	}
	for i := 1; i <= maxSlugAttempts; i++ {
		slug := base
		if i > 1 {
			slug = fmt.Sprintf("%s-%d", base, i)
		}
		if eventslug.ReservedPageSlug(slug) {
			continue
		}
		taken, err := q.PromoterSlugTaken(ctx, slug)
		if err != nil {
			return "", fmt.Errorf("provisioning: check slug: %w", err)
		}
		if !taken {
			return slug, nil
		}
	}
	return "", errors.New("provisioning: no free slug")
}

// The per-scheme formats are sellerinfo's, the same ones PATCH
// /v1/organizations/{id} enforces. An organization saved with a number its
// own scheme rejects could never be edited again: every later save of the legal
// block answered 400 invalid_tax_id (an Italian codice fiscale filed as an EU
// VAT number, 2026-10-08).

// OrgTax maps the form's tax-number type onto the values the organizations
// table accepts (eu_vat, gb_vat, il_vat, us_ein, other) and returns the number
// to store with it. A number that does not fit the scheme it was filed under
// (a personal tax code under "VAT") is kept as typed under "other", which the
// operator reads as free text, instead of a scheme the save endpoint rejects.
func OrgTax(formScheme, country, taxID string) (scheme, number string) {
	taxID = strings.TrimSpace(taxID)
	if formScheme == "" || taxID == "" {
		return "", taxID
	}
	switch formScheme {
	case "vat":
		switch strings.ToUpper(country) {
		case "GB":
			scheme = sellerinfo.SchemeGBVAT
		case "IL":
			scheme = sellerinfo.SchemeILVAT
		default:
			scheme = sellerinfo.SchemeEUVAT
		}
	case "ein":
		scheme = sellerinfo.SchemeUSEIN
	default:
		return sellerinfo.SchemeOther, taxID
	}
	// The save endpoint upper-cases a VAT number but does not strip spaces,
	// so a "ES B-123 4567" typed into the form is stored without the noise.
	candidate := taxID
	if scheme != sellerinfo.SchemeUSEIN && scheme != sellerinfo.SchemeILVAT {
		candidate = sellerinfo.NormalizeTaxID(scheme, taxID)
	}
	if sellerinfo.ValidTaxID(scheme, candidate) {
		return scheme, candidate
	}
	return "other", taxID
}

// legalForm is the application's legal form as the organizations column
// accepts it (1-80 characters, migration 0146). The form allows 80 too, so a
// longer value only comes from an edited row: it is dropped, never truncated
// into something the applicant did not write.
func legalForm(s string) *string {
	v := nullable(s)
	if v != nil && utf8.RuneCountInString(*v) > sellerinfo.MaxLegalFormRunes {
		return nil
	}
	return v
}

func botLocale(l string) string {
	switch l {
	case "ru", "es":
		return l
	}
	return "en"
}

func nullable(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}
