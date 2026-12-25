// verify.go implements the e-mail confirmation of a registered account.
//
// Endpoints:
//
//	GET /v1/auth/verify?token=<tok>
//	  Tells whether the token of the letter can be used: 200 with
//	  password_required and expires_at, 404 when it is unknown, 410 Gone when
//	  it is already used or expired. It changes nothing.
//
//	POST /v1/auth/verify {token, new_password}
//	  Confirms the address together with a password chosen by the person who
//	  opened the letter. It is the password-reset confirm flow
//	  (password_reset.go, setPasswordWithToken) with the verification token;
//	  the other unused verification and password-reset tokens of the user are
//	  closed in the same transaction.
//
// An address is confirmed only together with a password chosen from the letter.
//
// Both endpoints are PUBLIC and share one request limit per client address.
package hauth

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/users"
)

var verificationToken = passwordToken{
	name:        "auth.verify",
	noun:        "verification token",
	auditAction: "auth.email_verify_confirm",
	get: func(ctx context.Context, q *gen.Queries, tokenHash string) (gen.GetPasswordResetTokenRow, error) {
		row, err := q.GetEmailVerificationToken(ctx, tokenHash)
		return gen.GetPasswordResetTokenRow(row), err
	},
	consume: func(ctx context.Context, q *gen.Queries, tokenHash string) (uuid.UUID, error) {
		return q.ConsumeEmailVerificationToken(ctx, tokenHash)
	},
	closeOthers: func(ctx context.Context, q *gen.Queries, userID uuid.UUID) error {
		if err := q.InvalidateUserVerificationTokens(ctx, userID); err != nil {
			return err
		}
		return q.InvalidateUserPasswordResetTokens(ctx, userID)
	},
}

// VerifyEmail serves GET /v1/auth/verify?token=<tok>. It changes nothing.
func (h *Handler) VerifyEmail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logging.FromContext(ctx)

	if !h.allowAccountRequest(w, r, h.accountLimits.verifyIP, nil, "") {
		return
	}

	token := r.URL.Query().Get("token")
	if token == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"validation.token_required", "query parameter 'token' is required", r,
			map[string]any{"param": "token"},
		))
		return
	}

	if h.db == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}

	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		logger.Error("auth.verify: begin tx failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// PR2-03: look up by SHA-256 hash; client sent raw token in the URL query param.
	row, refused := refuseUnusableToken(ctx, verificationToken, gen.New(tx), users.TokenHash(token), w, r)
	if refused {
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"password_required": true,
		"expires_at":        row.ExpiresAt.UTC().Format(time.RFC3339Nano),
	})
}

// VerifyEmailConfirm serves POST /v1/auth/verify.
func (h *Handler) VerifyEmailConfirm(w http.ResponseWriter, r *http.Request) {
	if !h.allowAccountRequest(w, r, h.accountLimits.verifyIP, nil, "") {
		return
	}
	user, ok := h.setPasswordWithToken(w, r, verificationToken)
	if !ok {
		return
	}
	verifiedAt := time.Now().UTC()
	if user.EmailVerifiedAt != nil {
		verifiedAt = user.EmailVerifiedAt.UTC()
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"user_id":           user.ID.String(),
		"email":             user.Email,
		"email_verified_at": verifiedAt.Format(time.RFC3339Nano),
		"message":           "Email address verified and password saved. Please log in with your new password.",
	})
}
