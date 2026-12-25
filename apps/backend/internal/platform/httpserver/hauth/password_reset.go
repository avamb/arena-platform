// password_reset.go implements the password-reset flow (feature #116, hardened
// in feature #359 / PR2-03).
//
// Endpoints:
//
//	POST /v1/auth/password-reset/request
//	  1. Parse and validate the request body (email).
//	  2. Look up the user by normalised email (silently succeed if not found
//	     to prevent user enumeration).
//	  3. Generate a 64-char hex reset token with a 1-hour TTL.
//	  4. INSERT SHA-256(token) into password_reset_tokens + write audit event (same tx).
//	     The raw token is included in the email payload for the URL only.
//	  5. INSERT into worker_jobs (auth.password_reset_email) — atomically
//	     with the token so enqueue and token are always committed together.
//	  6. Return 202 Accepted regardless of whether the email was found.
//	     Logs contain user_id and job_id; never the token or URL.
//
//	POST /v1/auth/password-reset/confirm
//	  1. Parse and validate the request body (token, new_password).
//	  2. Validate password length (8–72 chars).
//	  3. Read the token by SHA-256(token): 404 when unknown, 410 Gone when
//	     already used or expired (no bcrypt is spent on such a token).
//	  4. Hash the new password with bcrypt (cost 12), outside the transaction.
//	  5. In the transaction, consume the token in one conditional UPDATE
//	     (unused and unexpired only), so it is used at most once; when
//	     nothing was consumed, answer as in step 3.
//	  6. UPDATE users SET password_hash = … WHERE id = token.user_id, and set
//	     email_verified_at = now() when it is still NULL.
//	  7. PR2-03: Revoke ALL active refresh tokens for the user (same tx)
//	     so that old sessions cannot persist after account recovery.
//	  8. Write audit event (same tx).
//	  9. COMMIT.
//	 10. PR2-03: Clear Redis session tracking set for the user (best-effort).
//	 11. Return 200 OK with user_id and message.
//
// Both endpoints are intentionally PUBLIC — no Authorization header required.
package hauth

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

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/authemail"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/users"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// passwordResetTokenTTL is the lifetime of a password-reset token (1 hour per security policy).
const passwordResetTokenTTL = time.Hour

// PasswordResetRequest serves POST /v1/auth/password-reset/request.
// Returns 202 Accepted in ALL cases to prevent user enumeration.
func (h *Handler) PasswordResetRequest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logging.FromContext(ctx)

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.empty_body", "request body is required", r))
		return
	}

	var req struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.invalid_json", "request body is not valid JSON", r))
		return
	}

	email, err := users.NormalizeEmail(req.Email)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"validation.email_required", "email is required", r,
			map[string]any{"field": "email"},
		))
		return
	}

	if !h.allowAccountRequest(w, r, h.accountLimits.resetRequestIP, h.accountLimits.resetRequestEmail, email) {
		return
	}

	if h.db == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}

	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		logger.Error("auth.password_reset.request: begin tx failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	q := gen.New(tx)

	userRow, err := q.GetUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusAccepted, map[string]any{
				"message": "If that email address is registered, you will receive a password reset link.",
			})
			return
		}
		logger.Error("auth.password_reset.request: get user failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}

	token, err := users.GenerateVerificationToken()
	if err != nil {
		logger.Error("auth.password_reset.request: generate token failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_generation_failed", "failed to generate reset token", r))
		return
	}

	// PR2-03: store SHA-256(rawToken) in DB; send raw token in the email URL only.
	tokenHash := users.TokenHash(token)
	expiresAt := time.Now().UTC().Add(passwordResetTokenTTL)
	if err := q.InsertPasswordResetToken(ctx, tokenHash, userRow.ID, expiresAt); err != nil {
		logger.Error("auth.password_reset.request: insert token failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_insert_failed", "failed to save reset token", r))
		return
	}

	if h.audit != nil {
		auditEv := audit.Event{
			OccurredAt:   time.Now().UTC(),
			ActorType:    "anonymous",
			ActorID:      "",
			Action:       "auth.password_reset_request",
			ResourceType: "user",
			ResourceID:   userRow.ID.String(),
			RequestID:    logging.RequestID(ctx),
			TraceID:      logging.TraceID(ctx),
			IP:           httputil.ExtractClientIP(r),
			Metadata: map[string]any{
				"email_prefix": email[:min(len(email), 5)],
			},
		}
		if err := h.audit.WriteTx(ctx, tx, auditEv); err != nil {
			logger.Error("auth.password_reset.request: audit write failed", "error", err)
			// Audit failure is non-fatal — still issue the token.
		}
	}

	// Enqueue the password-reset email job WITHIN the same transaction so that
	// the job row and the token row are committed atomically.
	// Logs contain user_id and job_id only — never the raw token or URL.
	jobPayload := authemail.PasswordResetEmailPayload{
		UserID:    userRow.ID.String(),
		Email:     email,
		Token:     token,
		ExpiresAt: expiresAt,
		Locale:    userRow.PreferredLocale,
	}
	jobID, enqErr := worker.EnqueueInTx(ctx, tx, authemail.JobTypePasswordResetEmail, jobPayload, 5)
	if enqErr != nil {
		// Enqueue failure is treated as a transaction error: roll back so no
		// orphaned token exists without a delivery job, then return 202 to
		// preserve enumeration safety.
		logger.Error("auth.password_reset.request: failed to enqueue reset email job",
			slog.String("user_id", userRow.ID.String()),
			slog.String("request_id", logging.RequestID(ctx)),
			slog.String("error", enqErr.Error()),
		)
		// Rollback is handled by the deferred tx.Rollback above.
		// Return 202 to preserve enumeration safety — don't reveal the failure.
		httputil.WriteJSON(w, http.StatusAccepted, map[string]any{
			"message": "If that email address is registered, you will receive a password reset link.",
		})
		return
	}

	if err := tx.Commit(ctx); err != nil {
		logger.Error("auth.password_reset.request: commit failed", "error", err)
		// Preserve enumeration safety even on commit failure.
		httputil.WriteJSON(w, http.StatusAccepted, map[string]any{
			"message": "If that email address is registered, you will receive a password reset link.",
		})
		return
	}

	// Log identifiers only — no token, no URL.
	logger.Info("auth.password_reset.request: reset email job enqueued",
		slog.String("user_id", userRow.ID.String()),
		slog.String("job_id", jobID),
		slog.String("request_id", logging.RequestID(ctx)),
	)

	httputil.WriteJSON(w, http.StatusAccepted, map[string]any{
		"message": "If that email address is registered, you will receive a password reset link.",
	})
}

// passwordToken describes one kind of e-mailed one-time token that lets its
// owner set a password: the password-reset token and the e-mail verification
// token. Both kinds go through setPasswordWithToken.
type passwordToken struct {
	name        string // log prefix, e.g. "auth.password_reset.confirm"
	noun        string // names the token in an answer, e.g. "reset token"
	auditAction string
	// get reads the token row without changing it.
	get func(ctx context.Context, q *gen.Queries, tokenHash string) (gen.GetPasswordResetTokenRow, error)
	// consume marks an unused, unexpired token as used and returns its owner.
	consume func(ctx context.Context, q *gen.Queries, tokenHash string) (uuid.UUID, error)
	// closeOthers, when set, ends the other unused tokens of the user.
	closeOthers func(ctx context.Context, q *gen.Queries, userID uuid.UUID) error
}

var resetPasswordToken = passwordToken{
	name:        "auth.password_reset.confirm",
	noun:        "reset token",
	auditAction: "auth.password_reset_confirm",
	get: func(ctx context.Context, q *gen.Queries, tokenHash string) (gen.GetPasswordResetTokenRow, error) {
		return q.GetPasswordResetToken(ctx, tokenHash)
	},
	consume: func(ctx context.Context, q *gen.Queries, tokenHash string) (uuid.UUID, error) {
		return q.ConsumePasswordResetToken(ctx, tokenHash)
	},
	// A verification token sets a password too, so it ends with the reset.
	closeOthers: func(ctx context.Context, q *gen.Queries, userID uuid.UUID) error {
		return q.InvalidateUserVerificationTokens(ctx, userID)
	},
}

// PasswordResetConfirm serves POST /v1/auth/password-reset/confirm.
func (h *Handler) PasswordResetConfirm(w http.ResponseWriter, r *http.Request) {
	if !h.allowAccountRequest(w, r, h.accountLimits.resetConfirmIP, nil, "") {
		return
	}
	user, ok := h.setPasswordWithToken(w, r, resetPasswordToken)
	if !ok {
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"user_id": user.ID.String(),
		"message": "Password has been reset successfully. Please log in with your new password.",
	})
}

// setPasswordWithToken reads {token, new_password}, consumes the token and
// sets the password (steps 1-10 of the confirm flow in the file comment). It
// returns the user as saved; on any failure it has answered and ok is false.
func (h *Handler) setPasswordWithToken(w http.ResponseWriter, r *http.Request, kind passwordToken) (user gen.GetUserByEmailRow, ok bool) {
	ctx := r.Context()
	logger := logging.FromContext(ctx)

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.invalid_body", "cannot read request body: "+err.Error(), r))
		return user, false
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.empty_body", "request body is required", r))
		return user, false
	}

	var req struct {
		Token       string `json:"token"`
		NewPassword string `json:"new_password"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.invalid_json", "request body is not valid JSON", r))
		return user, false
	}

	if strings.TrimSpace(req.Token) == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"validation.token_required", "token is required", r,
			map[string]any{"field": "token"},
		))
		return user, false
	}

	if req.NewPassword == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"validation.password_required", "new_password is required", r,
			map[string]any{"field": "new_password"},
		))
		return user, false
	}
	if len(req.NewPassword) < users.MinPasswordLength {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"validation.password_too_short", "new_password must be at least 8 characters", r,
			map[string]any{"field": "new_password", "min_length": users.MinPasswordLength},
		))
		return user, false
	}
	if len(req.NewPassword) > 72 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"validation.password_too_long", "new_password must not exceed 72 characters", r,
			map[string]any{"field": "new_password", "max_length": 72},
		))
		return user, false
	}

	if h.db == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return user, false
	}

	// PR2-03: look up token by SHA-256 hash; client sent raw token.
	tokenHash := users.TokenHash(req.Token)

	// A cheap read first, so a token that cannot be used is answered without
	// spending bcrypt on it.
	pre, err := h.db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		logger.Error(kind.name+": begin read tx failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return user, false
	}
	row, refused := refuseUnusableToken(ctx, kind, gen.New(pre), tokenHash, w, r)
	_ = pre.Rollback(ctx)
	if refused {
		return user, false
	}

	// Hash before the transaction so bcrypt does not run while the token row is locked.
	pwHash, err := users.HashPassword(req.NewPassword)
	if err != nil {
		logger.Error(kind.name+": bcrypt failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.password_hash_failed", "failed to hash password", r))
		return user, false
	}

	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		logger.Error(kind.name+": begin tx failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return user, false
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	q := gen.New(tx)

	// The user row is locked before the token, so two links of one user that
	// are confirmed at the same moment wait for each other in one order.
	if _, err := q.LockUserEmailState(ctx, row.UserID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		logger.Error(kind.name+": lock user failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database error", r))
		return user, false
	}

	// Consume the token: one conditional UPDATE, so a token is used at most
	// once. When nothing is consumed, read the row only to pick the answer.
	userID, err := kind.consume(ctx, q, tokenHash)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			logger.Error(kind.name+": consume token failed", "error", err)
			httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database error", r))
			return user, false
		}
		if _, refused := refuseUnusableToken(ctx, kind, q, tokenHash, w, r); !refused {
			// Usable at the first read, gone now: another request took it.
			httputil.WriteJSON(w, http.StatusGone, httputil.ErrorEnvelope("auth.token_already_used", "this "+kind.noun+" has already been used", r))
		}
		return user, false
	}

	if err := q.UpdateUserPassword(ctx, userID, pwHash); err != nil {
		logger.Error(kind.name+": update password failed", "error", err, "user_id", userID)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.update_failed", "failed to update password", r))
		return user, false
	}

	// The link reached the account's mailbox, so the address is
	// confirmed now; an earlier confirmation keeps its time.
	if err := q.MarkEmailVerifiedIfUnset(ctx, userID); err != nil {
		logger.Error(kind.name+": confirm email failed", "error", err, "user_id", userID)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.update_failed", "failed to update password", r))
		return user, false
	}

	if kind.closeOthers != nil {
		if err := kind.closeOthers(ctx, q, userID); err != nil {
			logger.Error(kind.name+": close other tokens failed", "error", err, "user_id", userID)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.update_failed", "failed to update password", r))
			return user, false
		}
	}

	// PR2-03: revoke ALL active refresh tokens for this user so that old
	// sessions cannot survive account recovery. This is atomic with the
	// password update — both succeed or both roll back.
	if err := q.RevokeAllUserRefreshTokens(ctx, userID); err != nil {
		logger.Error(kind.name+": revoke all refresh tokens failed", "error", err, "user_id", userID)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.revoke_failed", "failed to revoke existing sessions", r))
		return user, false
	}

	user, err = q.GetUserByID(ctx, userID)
	if err != nil {
		logger.Error(kind.name+": read user failed", "error", err, "user_id", userID)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.update_failed", "failed to update password", r))
		return user, false
	}

	if h.audit != nil {
		auditEv := audit.Event{
			OccurredAt:   time.Now().UTC(),
			ActorType:    "user",
			ActorID:      userID.String(),
			Action:       kind.auditAction,
			ResourceType: "user",
			ResourceID:   userID.String(),
			RequestID:    logging.RequestID(ctx),
			TraceID:      logging.TraceID(ctx),
			IP:           httputil.ExtractClientIP(r),
			Metadata:     map[string]any{},
		}
		if err := h.audit.WriteTx(ctx, tx, auditEv); err != nil {
			logger.Error(kind.name+": audit write failed", "error", err)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"auth.audit_failed", "failed to write audit event", r,
			))
			return user, false
		}
	}

	if err := tx.Commit(ctx); err != nil {
		logger.Error(kind.name+": commit failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "failed to save password update", r))
		return user, false
	}

	// PR2-03: clear Redis session tracking for the user (best-effort, non-fatal).
	// The DB already has revoked_at set for all tokens, so the Redis clear is
	// an optimistic cleanup — clients will be rejected on next DB check regardless.
	if h.sessionStore != nil {
		if sErr := h.sessionStore.ClearUserSessions(ctx, userID.String()); sErr != nil {
			logger.Warn(kind.name+": clear redis sessions failed (DB revocation succeeded)",
				"error", sErr, "user_id", userID.String())
		}
	}

	slog.Info(kind.name+": password set; all sessions revoked",
		"user_id", userID.String(),
	)

	return user, true
}

// refuseUnusableToken reads the token row and answers when the token cannot
// be used: 404 auth.token_not_found when it is unknown, 410
// auth.token_already_used or auth.token_expired. When the token is still
// usable it writes nothing and returns the row with refused=false.
func refuseUnusableToken(ctx context.Context, kind passwordToken, q *gen.Queries, tokenHash string, w http.ResponseWriter, r *http.Request) (row gen.GetPasswordResetTokenRow, refused bool) {
	row, err := kind.get(ctx, q, tokenHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("auth.token_not_found", kind.noun+" not found or already expired", r))
			return row, true
		}
		logging.FromContext(ctx).Error(kind.name+": fetch token failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database error", r))
		return row, true
	}
	if row.UsedAt != nil {
		httputil.WriteJSON(w, http.StatusGone, httputil.ErrorEnvelope("auth.token_already_used", "this "+kind.noun+" has already been used", r))
		return row, true
	}
	if !time.Now().Before(row.ExpiresAt) {
		httputil.WriteJSON(w, http.StatusGone, httputil.ErrorEnvelope("auth.token_expired", "this "+kind.noun+" has expired; please request a new one", r))
		return row, true
	}
	return row, false
}
