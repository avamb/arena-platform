// Package authemail implements durable worker job handlers for auth-related
// transactional email: account email verification (registration),
// password-reset links, and the password-setup links issued when an
// administrator creates an account or invites a new member to an organization.
//
// # Design
//
// Handlers consume jobs from the worker_jobs queue. Job payloads contain the
// user identifier, email address, one-time token, locale, and expiry time.
// The handlers build the clickable link from the validated AppPublicURL
// configuration value — never from untrusted forwarded HTTP headers.
//
// Logs contain job/user identifiers and locale; they never contain the raw
// token or the complete signed URL.
//
// # Locales
//
// The verification email is rendered in the requested locale (currently "en"
// "ru" and "uk"); all other locales fall back to English. The password emails of
// a platform user are rendered in English or Ukrainian (payload Locale). An organizer's password email lands
// on the web event center and is rendered in the user's preferred_locale
// (en, ru, es; organizer_password.go).
//
// # Failure behaviour
//
// A non-nil error from either handler causes the worker to retry the job
// (up to max_attempts). On exhaustion the job is moved to worker_dead_letter.
// The token is NOT consumed by the email delivery step — it remains valid in
// the database until the user clicks the link or it expires.
package authemail

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	emailadapter "github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
)

// ─── job-type constants ────────────────────────────────────────────────────────

// JobTypeEmailVerification is the worker job_type for account-verification emails.
const JobTypeEmailVerification = "auth.email_verification"

// JobTypePasswordResetEmail is the worker job_type for password-reset emails.
const JobTypePasswordResetEmail = "auth.password_reset_email"

// ─── payload types ────────────────────────────────────────────────────────────

// VerificationEmailPayload is the JSON payload stored in worker_jobs.payload
// for auth.email_verification jobs.
//
// The payload is committed inside the same database transaction that creates the
// email_verification_tokens row, so a failed commit rolls back both atomically.
type VerificationEmailPayload struct {
	// UserID is the UUID string of the newly registered user. Included in logs
	// to correlate job execution with the registration event.
	UserID string `json:"user_id"`
	// Email is the recipient address.
	Email string `json:"email"`
	// Token is the 64-character hex verification token stored in the DB. The
	// worker appends it to AppPublicURL to build the clickable link. It is NOT
	// logged by the handler.
	Token string `json:"token"`
	// Locale is the user's requested locale (e.g. "en", "ru"). Determines which
	// template variant is rendered.
	Locale string `json:"locale"`
	// ExpiresAt is the token expiry time; rendered as human-readable text in the
	// email so the user knows how long the link is valid.
	ExpiresAt time.Time `json:"expires_at"`
}

// Purposes of an auth.password_reset_email job. Every purpose is backed by the
// same password_reset_tokens row and redeemed through the same
// POST /v1/auth/password-reset/confirm endpoint; the purpose only selects the
// email copy and the SPA page the link lands on.
const (
	// PurposePasswordReset is the self-service "forgot password" email. It is
	// the default when Purpose is empty, which keeps jobs enqueued before the
	// field existed rendering exactly as before.
	PurposePasswordReset = "password_reset"
	// PurposeAccountSetup is sent when an administrator creates an account
	// (POST /v1/admin/users): the recipient has no usable password yet.
	PurposeAccountSetup = "account_setup"
	// PurposeOrgInvitation is sent when an administrator adds a member to an
	// organization by an email that had no account yet
	// (POST /v1/admin/organizations/{org_id}/members).
	PurposeOrgInvitation = "org_invitation"
)

// PasswordResetEmailPayload is the JSON payload stored in worker_jobs.payload
// for auth.password_reset_email jobs.
type PasswordResetEmailPayload struct {
	// UserID is included in logs only; the actual reset is keyed by Token.
	UserID string `json:"user_id"`
	// Email is the recipient address.
	Email string `json:"email"`
	// Token is the 64-character hex reset token. NOT logged.
	Token string `json:"token"`
	// ExpiresAt is rendered in the email body.
	ExpiresAt time.Time `json:"expires_at"`
	// Purpose selects the email variant: PurposePasswordReset (default when
	// empty), PurposeAccountSetup or PurposeOrgInvitation.
	Purpose string `json:"purpose,omitempty"`
	// OrgName names the inviting organization in a PurposeOrgInvitation email.
	// Optional; the email reads generically when it is empty.
	OrgName string `json:"org_name,omitempty"`
	// Locale is the recipient's language for a platform user's letter (en
	// default, uk). An organizer's letter ignores it and uses preferred_locale
	// from the recipient lookup. Optional: jobs queued before it existed read
	// as English.
	Locale string `json:"locale,omitempty"`
}

// ─── handler ──────────────────────────────────────────────────────────────────

// HandlerOptions configures a Handler.
type HandlerOptions struct {
	// Sender delivers email messages. Required. Use email.SMTPSender in
	// production and email.LogSender in development / CI.
	Sender emailadapter.Sender
	// AppPublicURL is the canonical SPA origin (e.g. "https://app.example.com").
	// Links land on a SPA route, which calls its separately configured API base
	// URL. Never derive this value from request headers. It defaults to
	// "http://localhost:8080" when empty for local development.
	AppPublicURL string
	// FromAddress is the envelope sender. Passed to the Sender when non-empty;
	// Sender implementations may use their own configured from-address otherwise.
	FromAddress string
	// Logger receives structured log output. Defaults to slog.Default().
	Logger *slog.Logger
	// BotUsername is the Telegram username of the event-center bot
	// (EVENTS_TELEGRAM_BOT_USERNAME, with or without "@"). Only the
	// bot.invitation_email job needs it; when empty that job fails and
	// retries instead of mailing a dead link.
	BotUsername string
	// OnboardingSiteURL is the origin of the website that hosts the application
	// form (ONBOARDING_SITE_URL). Only onboarding.email links use it.
	OnboardingSiteURL string
	// EventCenterURL is the origin of the organizers' web event center
	// (EVENT_CENTER_PUBLIC_URL). Password links of an organizer land there
	// when it is set and Recipients is wired; otherwise on AppPublicURL.
	EventCenterURL string
	// APIPublicURL is the public origin of the HTTP API (API_PUBLIC_URL), the
	// host of the scanner pairing link. Only scanner.pass_email needs it; when
	// empty that job fails and retries instead of mailing a dead link.
	APIPublicURL string
	// Recipients tells an organizer from a platform user. Optional.
	Recipients RecipientLookup
	// PassCodes tells whether the code of a scanner.pass_email letter still
	// opens its pass. Optional: without it the letter goes unchecked.
	PassCodes PassCodeChecker
	// Now is the clock of the letters. Defaults to time.Now; tests set it.
	Now func() time.Time
}

// Handler provides worker.HandlerFunc implementations for auth email jobs.
// Construct one with NewHandler and register each method with the worker
// registry under the corresponding JobType constant.
type Handler struct {
	sender       emailadapter.Sender
	appPublicURL string // pre-trimmed base URL
	fromAddress  string
	logger       *slog.Logger
	botUsername  string
	siteURL      string
	eventCenter  string // pre-trimmed; empty = console links only
	apiPublicURL string // pre-trimmed; empty = no scanner pass letters
	recipients   RecipientLookup
	passCodes    PassCodeChecker
	now          func() time.Time
}

// NewHandler constructs a Handler from the given options.
func NewHandler(opts HandlerOptions) *Handler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	base := strings.TrimRight(opts.AppPublicURL, "/")
	if base == "" {
		base = "http://localhost:8080"
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Handler{
		sender:       opts.Sender,
		appPublicURL: base,
		fromAddress:  opts.FromAddress,
		logger:       logger,
		botUsername:  strings.TrimPrefix(strings.TrimSpace(opts.BotUsername), "@"),
		siteURL:      strings.TrimRight(strings.TrimSpace(opts.OnboardingSiteURL), "/"),
		eventCenter:  strings.TrimRight(strings.TrimSpace(opts.EventCenterURL), "/"),
		apiPublicURL: strings.TrimRight(strings.TrimSpace(opts.APIPublicURL), "/"),
		recipients:   opts.Recipients,
		passCodes:    opts.PassCodes,
		now:          now,
	}
}

// HandleEmailVerification is the worker.HandlerFunc for auth.email_verification.
//
// It decodes the payload, builds the verification URL from AppPublicURL,
// renders a locale-aware email template, and delivers via the configured Sender.
// The token and complete URL are never written to structured logs.
func (h *Handler) HandleEmailVerification(ctx context.Context, payload []byte) error {
	var p VerificationEmailPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("authemail: decode verification payload: %w", err)
	}
	if p.Email == "" || p.Token == "" {
		return fmt.Errorf("authemail: verification payload missing email or token")
	}

	// Send recipients to the SPA, not an API path. The SPA checks the token
	// with GET /v1/auth/verify, asks for a password and confirms the address
	// with POST /v1/auth/verify at its configured API URL.
	verifyURL := h.appPublicURL + "/verify-email?token=" + p.Token

	h.logger.Info("authemail: sending email verification",
		slog.String("user_id", p.UserID),
		slog.String("locale", p.Locale),
		// token and verifyURL intentionally omitted
	)

	subject, htmlBody, textBody := renderVerificationEmail(p.Locale, verifyURL, p.ExpiresAt)

	if err := h.sender.Send(ctx, emailadapter.Message{
		To:       p.Email,
		Subject:  subject,
		HTMLBody: htmlBody,
		TextBody: textBody,
	}); err != nil {
		return fmt.Errorf("authemail: send verification email to user %s: %w", p.UserID, err)
	}

	h.logger.Info("authemail: verification email delivered",
		slog.String("user_id", p.UserID),
	)
	return nil
}

// HandlePasswordResetEmail is the worker.HandlerFunc for auth.password_reset_email.
//
// It decodes the payload, builds the link from AppPublicURL, renders the
// template for the payload's Purpose, and delivers via the configured Sender.
// The token and complete URL are never written to structured logs.
//
// Links always land on an SPA page that POSTs the token to
// /v1/auth/password-reset/confirm with the separately configured API URL:
//
//	password_reset                  {base}/reset-password?token=<token>
//	account_setup, org_invitation   {base}/accept-invite?token=<token>&email=<email>
//
// base is EventCenterURL for an organizer (see recipient.go) and AppPublicURL
// for everyone else. An organizer's letter is also written in their language
// and explains every step (organizer_password.go).
func (h *Handler) HandlePasswordResetEmail(ctx context.Context, payload []byte) error {
	var p PasswordResetEmailPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("authemail: decode password reset payload: %w", err)
	}
	if p.Email == "" || p.Token == "" {
		return fmt.Errorf("authemail: password reset payload missing email or token")
	}

	purpose := p.Purpose
	switch purpose {
	case PurposePasswordReset, PurposeAccountSetup, PurposeOrgInvitation:
	case "":
		purpose = PurposePasswordReset
	default:
		// A purpose this worker does not know (e.g. written by a newer API
		// during a rolling deploy) still gets a working link: the reset page
		// redeems the same token.
		h.logger.Warn("authemail: unknown password email purpose, sending reset variant",
			slog.String("user_id", p.UserID),
			slog.String("purpose", p.Purpose),
		)
		purpose = PurposePasswordReset
	}

	organizer, locale, err := h.organizerRecipient(ctx, p.UserID)
	if err != nil {
		// Retry rather than send a link to the wrong application.
		return fmt.Errorf("authemail: look up recipient of user %s: %w", p.UserID, err)
	}

	var subject, htmlBody, textBody string
	switch {
	case organizer:
		var link string
		if purpose == PurposePasswordReset {
			link = h.eventCenter + "/reset-password?token=" + url.QueryEscape(p.Token)
		} else {
			link = h.eventCenter + "/accept-invite?token=" + url.QueryEscape(p.Token) +
				"&email=" + url.QueryEscape(p.Email)
		}
		subject, htmlBody, textBody = renderOrganizerPasswordEmail(
			locale, purpose, p.OrgName, p.Email, h.eventCenter, link, p.ExpiresAt, h.now())
	case purpose == PurposeAccountSetup || purpose == PurposeOrgInvitation:
		// Onboarding lands on the SPA's welcome / choose-a-password page.
		setupURL := h.appPublicURL + "/accept-invite?token=" + url.QueryEscape(p.Token) +
			"&email=" + url.QueryEscape(p.Email)
		subject, htmlBody, textBody = renderAccountSetupEmail(p.Locale, purpose, p.OrgName, setupURL, p.ExpiresAt)
	default:
		// Build the reset URL from canonical AppPublicURL — not from request headers.
		// Send recipients to the SPA password form, which POSTs to the separately
		// configured API URL.
		resetURL := h.appPublicURL + "/reset-password?token=" + p.Token
		subject, htmlBody, textBody = renderPasswordResetEmail(p.Locale, resetURL, p.ExpiresAt)
	}

	h.logger.Info("authemail: sending password email",
		slog.String("user_id", p.UserID),
		slog.String("purpose", purpose),
		slog.Bool("event_center", organizer),
		// token and URL intentionally omitted
	)

	if err := h.sender.Send(ctx, emailadapter.Message{
		To:       p.Email,
		Subject:  subject,
		HTMLBody: htmlBody,
		TextBody: textBody,
	}); err != nil {
		return fmt.Errorf("authemail: send %s email to user %s: %w", purpose, p.UserID, err)
	}

	h.logger.Info("authemail: password email delivered",
		slog.String("user_id", p.UserID),
		slog.String("purpose", purpose),
	)
	return nil
}

// ─── locale-aware template rendering ──────────────────────────────────────────

// renderVerificationEmail returns the subject, HTML body, and plain-text body
// for a verification email in the requested locale.
//
// Supported locales: "en" (default), "ru". All other values fall back to "en".
// Templates include the token expiry time and the clickable link.
// All user-supplied strings are HTML-escaped before embedding in the HTML body.
func renderVerificationEmail(locale, verifyURL string, expiresAt time.Time) (subject, htmlBody, textBody string) {
	// html.EscapeString encodes <, >, &, ', " — safe to embed in HTML attributes.
	safeURL := html.EscapeString(verifyURL)
	expiry := expiresAt.UTC().Format(time.RFC3339)

	switch normalizeLocale(locale) {
	case "ru":
		subject = "Подтвердите e-mail и выберите пароль на ArenaSoldOut.com"
		htmlBody = fmt.Sprintf(verifyHTMLRu, expiry, safeURL, safeURL)
		textBody = renderVerifyTextRu(verifyURL, expiry)
	case "uk":
		subject = "Підтвердіть пошту й оберіть пароль на ArenaSoldOut.com"
		htmlBody = fmt.Sprintf(verifyHTMLUk, expiry, safeURL, safeURL)
		textBody = renderVerifyTextUk(verifyURL, expiry)
	default: // "en" and all unsupported locales
		subject = "Confirm your e-mail and choose a password on ArenaSoldOut.com"
		htmlBody = fmt.Sprintf(verifyHTMLEn, expiry, safeURL, safeURL)
		textBody = renderVerifyTextEn(verifyURL, expiry)
	}
	return
}

// renderPasswordResetEmail returns subject, HTML body, and text body for a
// password-reset email. Always rendered in English.
func renderPasswordResetEmail(locale, resetURL string, expiresAt time.Time) (subject, htmlBody, textBody string) {
	safeURL := html.EscapeString(resetURL)
	expiry := expiresAt.UTC().Format(time.RFC3339)
	if normalizeLocale(locale) == "uk" {
		subject = "Скидання пароля ArenaSoldOut.com"
		htmlBody = fmt.Sprintf(resetHTMLUk, expiry, safeURL, safeURL)
		textBody = renderResetTextUk(resetURL, expiry)
		return
	}
	subject = "Reset your ArenaSoldOut.com password"
	htmlBody = fmt.Sprintf(resetHTMLEn, expiry, safeURL, safeURL)
	textBody = renderResetTextEn(resetURL, expiry)
	return
}

// renderAccountSetupEmail returns subject, HTML body, and text body for the
// password-setup email of an administrator-created account or an organization
// invitation. Always rendered in English, like the reset email.
func renderAccountSetupEmail(locale, purpose, orgName, setupURL string, expiresAt time.Time) (subject, htmlBody, textBody string) {
	safeURL := html.EscapeString(setupURL)
	expiry := expiresAt.UTC().Format(time.RFC3339)
	if normalizeLocale(locale) == "uk" {
		subject, intro := setupCopyUk(purpose, orgName)
		htmlBody = fmt.Sprintf(setupHTMLUk, html.EscapeString(intro), expiry, safeURL, safeURL)
		textBody = renderSetupTextUk(subject, intro, setupURL, expiry)
		return subject, htmlBody, textBody
	}
	// Collapse all whitespace (incl. CR/LF) so a stored name can never break
	// the Subject header or the plain-text layout.
	orgName = strings.Join(strings.Fields(orgName), " ")

	var intro string
	switch {
	case purpose == PurposeOrgInvitation && orgName != "":
		subject = "You are invited to join " + orgName + " on ArenaSoldOut.com"
		intro = "You have been invited to join " + orgName + " on ArenaSoldOut.com."
	case purpose == PurposeOrgInvitation:
		subject = "You are invited to ArenaSoldOut.com"
		intro = "You have been invited to join an organization on ArenaSoldOut.com."
	default:
		subject = "Set up your ArenaSoldOut.com account"
		intro = "An administrator has created an ArenaSoldOut.com account for you."
	}
	htmlBody = fmt.Sprintf(setupHTMLEn, html.EscapeString(intro), expiry, safeURL, safeURL)
	textBody = renderSetupTextEn(subject, intro, setupURL, expiry)
	return
}

// normalizeLocale returns a canonical locale tag, falling back to "en" for
// anything not explicitly supported.
func normalizeLocale(locale string) string {
	switch strings.ToLower(strings.TrimSpace(locale)) {
	case "ru":
		return "ru"
	case "es":
		// Only the bot invitation e-mail is translated so far; the other
		// e-mails fall through to their English default.
		return "es"
	case "uk":
		// Translated for the team letters (bot invitation, organizer
		// password, org-added, onboarding); the rest fall through to English.
		return "uk"
	default:
		return "en"
	}
}

// ─── HTML + text template strings ─────────────────────────────────────────────
// Templates use fmt.Sprintf with pre-escaped URL and formatted expiry string.
// Positional arguments: [1]=expiry, [2]=safeURL (href), [3]=safeURL (display).

const verifyHTMLEn = `<!DOCTYPE html>
<html lang="en">
<head><meta charset="UTF-8"><title>Confirm your e-mail</title></head>
<body style="font-family:sans-serif;max-width:600px;margin:0 auto;padding:20px;color:#1a1a2e">
  <h1 style="color:#1a1a2e">Confirm your e-mail address and choose a password</h1>
  <p>Thank you for registering with ArenaSoldOut.com.</p>
  <p>Click the button below. On the page that opens, choose a password for your account.
     This confirms your e-mail address. The new password replaces the one from the registration.
     This link is valid until <strong>%s</strong>.</p>
  <p style="margin:24px 0">
    <a href="%s"
       style="background:#1a73e8;color:#fff;padding:12px 24px;border-radius:4px;text-decoration:none;font-weight:bold;display:inline-block">
      Confirm and choose a password
    </a>
  </p>
  <p style="font-size:12px;color:#666">
    If the button does not work, copy and paste this URL into your browser:<br>
    <span style="word-break:break-all">%s</span>
  </p>
  <p style="font-size:11px;color:#999">
    If you did not register on ArenaSoldOut.com, ignore this e-mail.
  </p>
  <hr>
  <p style="font-size:11px;color:#999">ArenaSoldOut.com &mdash; automated message</p>
</body>
</html>`

const verifyHTMLRu = `<!DOCTYPE html>
<html lang="ru">
<head><meta charset="UTF-8"><title>Подтвердите e-mail</title></head>
<body style="font-family:sans-serif;max-width:600px;margin:0 auto;padding:20px;color:#1a1a2e">
  <h1 style="color:#1a1a2e">Подтвердите e-mail и выберите пароль</h1>
  <p>Спасибо за регистрацию на платформе ArenaSoldOut.com.</p>
  <p>Нажмите кнопку ниже. На открывшейся странице выберите пароль для входа.
     Так вы подтвердите e-mail. Новый пароль заменит тот, что был указан при регистрации.
     Ссылка действительна до <strong>%s</strong>.</p>
  <p style="margin:24px 0">
    <a href="%s"
       style="background:#1a73e8;color:#fff;padding:12px 24px;border-radius:4px;text-decoration:none;font-weight:bold;display:inline-block">
      Подтвердить и выбрать пароль
    </a>
  </p>
  <p style="font-size:12px;color:#666">
    Если кнопка не работает, скопируйте и вставьте эту ссылку в браузер:<br>
    <span style="word-break:break-all">%s</span>
  </p>
  <p style="font-size:11px;color:#999">
    Если вы не регистрировались на ArenaSoldOut.com, не обращайте внимания на это письмо.
  </p>
  <hr>
  <p style="font-size:11px;color:#999">ArenaSoldOut.com &mdash; автоматическое сообщение</p>
</body>
</html>`

const resetHTMLEn = `<!DOCTYPE html>
<html lang="en">
<head><meta charset="UTF-8"><title>Reset your password</title></head>
<body style="font-family:sans-serif;max-width:600px;margin:0 auto;padding:20px;color:#1a1a2e">
  <h1 style="color:#1a1a2e">Reset your password</h1>
  <p>We received a request to reset your ArenaSoldOut.com password.</p>
  <p>Click the button below to choose a new password.
     This link is valid until <strong>%s</strong>.</p>
  <p style="margin:24px 0">
    <a href="%s"
       style="background:#1a73e8;color:#fff;padding:12px 24px;border-radius:4px;text-decoration:none;font-weight:bold;display:inline-block">
      Reset password
    </a>
  </p>
  <p style="font-size:12px;color:#666">
    If the button does not work, copy and paste this URL into your browser:<br>
    <span style="word-break:break-all">%s</span>
  </p>
  <p style="font-size:11px;color:#999">
    If you did not request a password reset, you can safely ignore this email.
    Your password will not change.
  </p>
  <hr>
  <p style="font-size:11px;color:#999">ArenaSoldOut.com &mdash; automated message</p>
</body>
</html>`

// setupHTMLEn positional arguments: [1]=escaped intro sentence, [2]=expiry,
// [3]=safeURL (href), [4]=safeURL (display).
const setupHTMLEn = `<!DOCTYPE html>
<html lang="en">
<head><meta charset="UTF-8"><title>Set up your account</title></head>
<body style="font-family:sans-serif;max-width:600px;margin:0 auto;padding:20px;color:#1a1a2e">
  <h1 style="color:#1a1a2e">Set up your account</h1>
  <p>%s</p>
  <p>Click the button below to choose your password and activate the account.
     This link is valid until <strong>%s</strong>.</p>
  <p style="margin:24px 0">
    <a href="%s"
       style="background:#1a73e8;color:#fff;padding:12px 24px;border-radius:4px;text-decoration:none;font-weight:bold;display:inline-block">
      Choose password
    </a>
  </p>
  <p style="font-size:12px;color:#666">
    If the button does not work, copy and paste this URL into your browser:<br>
    <span style="word-break:break-all">%s</span>
  </p>
  <p style="font-size:11px;color:#999">
    If the link has expired, use "Forgot password" on the sign-in page to get a new one.
    If you were not expecting this email, you can safely ignore it.
  </p>
  <hr>
  <p style="font-size:11px;color:#999">ArenaSoldOut.com &mdash; automated message</p>
</body>
</html>`

func renderSetupTextEn(subject, intro, rawURL, expiry string) string {
	var b bytes.Buffer
	b.WriteString(subject + "\n\n")
	b.WriteString(intro + "\n\n")
	fmt.Fprintf(&b, "Open the link below to choose your password and activate the account.\nThis link is valid until %s.\n\n", expiry)
	fmt.Fprintf(&b, "%s\n\n", rawURL)
	b.WriteString("If the link has expired, use \"Forgot password\" on the sign-in page to get a new one.\n")
	b.WriteString("If you were not expecting this email, you can safely ignore it.\n")
	b.WriteString("\n--\nArena Platform -- automated message\n")
	return b.String()
}

func renderVerifyTextEn(rawURL, expiry string) string {
	var b bytes.Buffer
	b.WriteString("Confirm your e-mail address and choose a password on ArenaSoldOut.com\n\n")
	b.WriteString("Thank you for registering with ArenaSoldOut.com.\n\n")
	fmt.Fprintf(&b, "Open the link below. On the page that opens, choose a password for your account.\nThis confirms your e-mail address. The new password replaces the one from the registration.\nThis link is valid until %s.\n\n", expiry)
	fmt.Fprintf(&b, "%s\n\n", rawURL)
	b.WriteString("If you did not register on ArenaSoldOut.com, ignore this e-mail.\n")
	b.WriteString("\n--\nArena Platform -- automated message\n")
	return b.String()
}

func renderVerifyTextRu(rawURL, expiry string) string {
	var b bytes.Buffer
	b.WriteString("Подтвердите e-mail и выберите пароль на ArenaSoldOut.com\n\n")
	b.WriteString("Спасибо за регистрацию на платформе ArenaSoldOut.com.\n\n")
	fmt.Fprintf(&b, "Перейдите по ссылке ниже. На открывшейся странице выберите пароль для входа.\nТак вы подтвердите e-mail. Новый пароль заменит тот, что был указан при регистрации.\nСсылка действительна до %s.\n\n", expiry)
	fmt.Fprintf(&b, "%s\n\n", rawURL)
	b.WriteString("Если вы не регистрировались на ArenaSoldOut.com, не обращайте внимания на это письмо.\n")
	b.WriteString("\n--\nArena Platform -- автоматическое сообщение\n")
	return b.String()
}

func renderResetTextEn(rawURL, expiry string) string {
	var b bytes.Buffer
	b.WriteString("Reset your ArenaSoldOut.com password\n\n")
	b.WriteString("We received a request to reset your ArenaSoldOut.com password.\n\n")
	fmt.Fprintf(&b, "Open the link below to choose a new password.\nThis link is valid until %s.\n\n", expiry)
	fmt.Fprintf(&b, "%s\n\n", rawURL)
	b.WriteString("If you did not request a password reset, you can safely ignore this email.\n")
	b.WriteString("Your password will not change.\n")
	b.WriteString("\n--\nArena Platform -- automated message\n")
	return b.String()
}

// organizerRecipient reports whether userID's password link goes to the event
// center, and in which language. It is false, with no lookup, while the event
// center address or the lookup is not configured, or the payload carries no
// valid user id (jobs queued before the field existed).
func (h *Handler) organizerRecipient(ctx context.Context, userID string) (bool, string, error) {
	if h.eventCenter == "" || h.recipients == nil {
		return false, "", nil
	}
	id, err := uuid.Parse(userID)
	if err != nil {
		return false, "", nil
	}
	rec, err := h.recipients.PasswordRecipient(ctx, id)
	if err != nil {
		return false, "", err
	}
	return rec.Organizer, rec.Locale, nil
}
