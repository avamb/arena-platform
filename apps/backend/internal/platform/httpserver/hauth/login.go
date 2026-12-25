// login.go implements POST /v1/auth/login and POST /v1/auth/refresh
// (feature #115, hardened in feature #359 / PR2-03).
//
// Login flow:
//  1. Parse and validate the request body (email, password).
//  2. Check the per-client-address limit of failed attempts (60 / 15 min), then
//     the per-IP+email rate limit (sliding window, 5 attempts / 15 min).
//  3. Look up the user by normalised email.
//  4. Verify the bcrypt password hash.
//  5. Issue an HS256 JWT access token (15-minute TTL) via auth.IssueJWT.
//  6. Generate a 64-char hex refresh token; store SHA-256(token) in DB (30-day TTL).
//     The raw token is returned to the client and tracked in Redis by raw value.
//  7. If a session store is wired (feature #118): evict excess sessions and
//     track the new session in Redis.
//  8. Return 200 with {access_token, refresh_token, token_type, expires_at}.
//
// Refresh flow (PR2-03 hardened):
//  1. Parse the refresh token from the request body.
//  2. Hash the token: tokenHash = SHA-256(rawToken).
//  3. Open a read-write DB transaction (rotation requires writes).
//  4. Fetch the token row by tokenHash; return 401 when not found.
//  5. If revoked_at IS NOT NULL, the revoke reason (migration 0214) decides:
//     a token replaced by rotation ('rotated', or NULL on a row revoked before
//     the reason was recorded) is reuse of an old token: revoke all user
//     sessions, clear the Redis session set, return 401
//     "auth.session_compromised". A token revoked by a sign-out, a session
//     eviction or a revoke-all sweep returns 401 "auth.invalid_refresh_token"
//     and changes nothing.
//  6. Verify the token has not expired → 401.
//  7. Fetch the owning user to populate the new JWT claims.
//  8. Issue a new JWT access token (15-minute TTL).
//  9. Generate a new refresh token; mark the old token rotated in DB, insert new hash.
//
// 10. Commit transaction.
// 11. Update Redis: revoke old raw token, track new raw token.
// 12. Return 200 with {access_token, refresh_token, token_type, expires_at}.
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
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/users"
)

const (
	accessTokenTTL  = 15 * time.Minute
	refreshTokenTTL = 30 * 24 * time.Hour
)

// setRateLimitRetryAfter puts the wait of an auth.rate_limited answer into
// the Retry-After header too; the body carries it as retry_after_seconds.
func setRateLimitRetryAfter(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(int(loginRateLimitWindow.Seconds())))
}

// writeLoginRateLimited answers 429 auth.rate_limited for both sign-in limits.
func writeLoginRateLimited(w http.ResponseWriter, r *http.Request) {
	setRateLimitRetryAfter(w)
	httputil.WriteJSON(w, http.StatusTooManyRequests, httputil.ErrorEnvelopeWithDetails(
		"auth.rate_limited", "too many login attempts; please wait before trying again", r,
		map[string]any{"retry_after_seconds": int(loginRateLimitWindow.Seconds())},
	))
}

// writeEmailError answers 400 for an email users.NormalizeEmail refused. The
// answer depends on the text alone, never on whether an account exists.
func writeEmailError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, users.ErrEmailTooLong) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"validation.email_too_long", "email must not exceed 254 bytes", r,
			map[string]any{"field": "email", "max_length": users.MaxEmailLength},
		))
		return
	}
	httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
		"validation.email_required", "email is required", r,
		map[string]any{"field": "email"},
	))
}

// loginAddressKey is the key of the per-client-address limit of failed
// sign-ins. httputil.ClientKey groups IPv6 clients by their /64 prefix.
func (h *Handler) loginAddressKey(r *http.Request) string {
	return "login-ip:" + httputil.ClientKey(httputil.TrustedClientIP(r, h.trustedProxyCount))
}

// loginRateLimiterKey builds the per-key string used by the sliding-window
// rate limiter. The IP component is derived via httputil.TrustedClientIP so
// that a client cannot bypass the lockout by rotating the X-Forwarded-For
// header — when trustedProxyCount is 0 (the default) XFF is ignored entirely
// and the TCP RemoteAddr is used instead.
func (h *Handler) loginRateLimiterKey(r *http.Request, email string) string {
	return httputil.TrustedClientIP(r, h.trustedProxyCount) + ":" + email
}

// LoginRateLimiterKey is the exported form of loginRateLimiterKey, for use by
// the httpserver shim layer (auth_login_test.go calls loginRateLimiterKey directly
// from package httpserver via the shim forwarder in auth_shims.go).
func (h *Handler) LoginRateLimiterKey(r *http.Request, email string) string {
	return h.loginRateLimiterKey(r, email)
}

// Login serves POST /v1/auth/login.
func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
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
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.invalid_json", "request body is not valid JSON", r))
		return
	}

	email, err := users.NormalizeEmail(req.Email)
	if err != nil {
		writeEmailError(w, r, err)
		return
	}

	if strings.TrimSpace(req.Password) == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"validation.password_required", "password is required", r,
			map[string]any{"field": "password"},
		))
		return
	}

	// The address limit counts failed attempts only. A slot is taken before the
	// password is checked, so parallel requests cannot pass the limit together,
	// and given back unless the credentials turn out wrong. A refusal here
	// leaves the address+email limiter untouched.
	credentialsWrong := false
	if h.loginFailures != nil {
		addressKey := h.loginAddressKey(r)
		if !h.loginFailures.Take(addressKey) {
			logger.Warn("auth.login: per-address limit of failed attempts exceeded")
			writeLoginRateLimited(w, r)
			return
		}
		defer func() {
			if !credentialsWrong {
				h.loginFailures.Release(addressKey)
			}
		}()
	}

	rlKey := h.loginRateLimiterKey(r, email)
	if !h.rateLimiter.Allow(rlKey) {
		logger.Warn("auth.login: rate limit exceeded", "email_prefix", email[:min(len(email), 5)])
		writeLoginRateLimited(w, r)
		return
	}

	if h.db == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}

	if strings.TrimSpace(h.jwtSecret) == "" {
		logger.Error("auth.login: JWT_SIGNING_SECRET is not configured")
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("auth.not_configured", "authentication is not configured", r))
		return
	}

	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		logger.Error("auth.login: begin tx failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	q := gen.New(tx)

	userRow, err := q.GetUserByEmail(ctx, email)
	if err != nil {
		if err == pgx.ErrNoRows {
			credentialsWrong = true
			httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope(
				"auth.invalid_credentials", "email or password is incorrect", r,
			))
			return
		}
		logger.Error("auth.login: get user failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}

	if err := users.CheckPassword(userRow.PasswordHash, req.Password); err != nil {
		credentialsWrong = true
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope(
			"auth.invalid_credentials", "email or password is incorrect", r,
		))
		return
	}
	if userRow.DeactivatedAt != nil {
		httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope(
			"auth.user_deactivated", "this account has been deactivated", r,
		))
		return
	}
	if h.refuseConsoleSignIn(ctx, q, userRow.ID, w, r) {
		return
	}

	h.rateLimiter.Reset(rlKey) // clear on successful login

	actorID := userRow.ID
	// The sign-in's facts come first: the access token carries its id and,
	// for the web event center, its channel (spec 08_architecture/37 4.5).
	session, refreshExp := h.newSession(ctx, time.Now().UTC())
	accessToken, exp, err := auth.IssueSessionJWT(
		h.jwtSecret,
		actorID,
		h.jwtIssuer,
		h.jwtAudience,
		accessTokenTTL,
		sessionClaims(session),
	)
	if err != nil {
		logger.Error("auth.login: issue JWT failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_mint_failed", "failed to issue access token", r))
		return
	}

	refreshToken, err := users.GenerateVerificationToken()
	if err != nil {
		logger.Error("auth.login: generate refresh token failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_generation_failed", "failed to generate refresh token", r))
		return
	}

	// PR2-03: store SHA-256(rawToken) in DB; return raw token to client only.
	refreshTokenHash := users.TokenHash(refreshToken)
	if err := q.InsertRefreshTokenSession(ctx, refreshTokenHash, actorID, refreshExp, session); err != nil {
		logger.Error("auth.login: insert refresh token failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_insert_failed", "failed to save refresh token", r))
		return
	}

	if err := tx.Commit(ctx); err != nil {
		logger.Error("auth.login: commit failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.transaction_failed", "failed to commit transaction", r))
		return
	}

	// Feature #118: session tracking + concurrent-session enforcement (post-commit, best-effort).
	h.trackNewSession(ctx, actorID, refreshToken, refreshExp, session)

	slog.Info("auth.login: successful login",
		"user_id", actorID.String(),
		"email_prefix", email[:min(len(email), 5)],
	)

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessToken,
		"refresh_token": refreshToken,
		"token_type":    "Bearer",
		"expires_at":    exp.UTC().Format(time.RFC3339),
		"user_id":       actorID.String(),
	})
}

// refuseConsoleSignIn answers 403 auth.console_staff_only and reports true
// when the request comes from the admin console (X-Client-Channel: admin_web)
// and userID is not platform staff (gen.PlatformRoleRowSQL). The console is for
// Arena staff only, who get access through an individual superadmin invitation;
// an organizer works in the web event center. The check runs on the server so a
// hand-made request to the console's sign-in cannot mint a console session,
// whatever the SPA shows. A lookup error answers 503 and also reports true.
func (h *Handler) refuseConsoleSignIn(ctx context.Context, q *gen.Queries, userID uuid.UUID, w http.ResponseWriter, r *http.Request) bool {
	if channel, _ := audit.ClientChannelFromContext(ctx); channel != audit.ChannelAdminWeb {
		return false
	}
	staff, err := q.IsPlatformStaff(ctx, userID)
	if err != nil {
		logging.FromContext(ctx).Error("auth: platform staff lookup failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return true
	}
	if staff {
		return false
	}
	httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope(
		"auth.console_staff_only", "this console is for Arena staff; organizers work in the event center", r,
	))
	return true
}

// Refresh serves POST /v1/auth/refresh.
// PR2-03: rotates the refresh token on every call and detects session compromise.
func (h *Handler) Refresh(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := logging.FromContext(ctx)

	body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.empty_body", "request body is required", r))
		return
	}

	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("http.invalid_json", "request body is not valid JSON", r))
		return
	}
	if strings.TrimSpace(req.RefreshToken) == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"validation.refresh_token_required", "refresh_token is required", r,
			map[string]any{"field": "refresh_token"},
		))
		return
	}

	if h.db == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}
	if strings.TrimSpace(h.jwtSecret) == "" {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("auth.not_configured", "authentication is not configured", r))
		return
	}

	// PR2-03: hash the incoming raw token for all DB lookups.
	// The DB stores SHA-256(rawToken); the raw token is only held by the client.
	tokenHash := users.TokenHash(req.RefreshToken)

	// PR2-03: always open a read-write transaction — rotation requires INSERTs.
	// The Redis fast-path (feature #118) is intentionally removed here because
	// revoked-token reuse must trigger a DB lookup for compromise detection.
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		logger.Error("auth.refresh: begin tx failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	q := gen.New(tx)

	row, err := q.GetRefreshToken(ctx, tokenHash)
	if err != nil {
		if err == pgx.ErrNoRows {
			httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope("auth.invalid_refresh_token", "refresh token is invalid or does not exist", r))
			return
		}
		logger.Error("auth.refresh: get token failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}

	// A token revoked by a sign-out, a session eviction or a revoke-all sweep
	// is not a sign of theft: the client gets a plain 401 and nothing else
	// changes.
	if row.RevokedAt != nil && row.RevokeReason != nil && *row.RevokeReason != gen.RefreshTokenRevokeReasonRotated {
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope("auth.invalid_refresh_token", "refresh token has been revoked", r))
		return
	}

	// PR2-03: reuse of a token replaced by rotation (or revoked for an unknown
	// reason, before migration 0214) is treated as full-session compromise.
	// Revoke all remaining sessions for the account and abort immediately.
	if row.RevokedAt != nil {
		logger.Warn("auth.refresh: revoked token reuse — session compromise detected",
			"user_id", row.UserID.String(),
		)
		// Revoke all active refresh tokens for this user in the same transaction.
		if rErr := q.RevokeAllUserRefreshTokens(ctx, row.UserID); rErr != nil {
			logger.Error("auth.refresh: revoke all sessions failed during compromise", "error", rErr)
		}
		if cErr := tx.Commit(ctx); cErr != nil {
			logger.Error("auth.refresh: commit failed during compromise handling", "error", cErr)
		}
		// Clear the Redis session set for the user.
		if h.sessionStore != nil {
			if sErr := h.sessionStore.ClearUserSessions(ctx, row.UserID.String()); sErr != nil {
				logger.Warn("auth.refresh: clear redis sessions failed during compromise", "error", sErr)
			}
		}
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope(
			"auth.session_compromised",
			"this refresh token was previously revoked — all sessions have been terminated for security",
			r,
		))
		return
	}

	if time.Now().UTC().After(row.ExpiresAt.UTC()) {
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope("auth.refresh_token_expired", "refresh token has expired", r))
		return
	}

	userRow, err := q.GetUserByID(ctx, row.UserID)
	if err != nil {
		if err == pgx.ErrNoRows {
			httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope("auth.invalid_refresh_token", "associated user does not exist", r))
			return
		}
		logger.Error("auth.refresh: get user failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}
	if userRow.DeactivatedAt != nil {
		if err := q.RevokeAllUserRefreshTokens(ctx, row.UserID); err != nil {
			logger.Error("auth.refresh: revoke deactivated user sessions failed", "error", err)
		}
		if err := tx.Commit(ctx); err != nil {
			logger.Error("auth.refresh: commit deactivated user rejection failed", "error", err)
		}
		if h.sessionStore != nil {
			_ = h.sessionStore.ClearUserSessions(ctx, row.UserID.String())
		}
		httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope("auth.user_deactivated", "this account has been deactivated", r))
		return
	}
	if h.refuseConsoleSignIn(ctx, q, userRow.ID, w, r) {
		return
	}

	actorID := userRow.ID
	// The new token keeps the session facts of the old one (migration 0150):
	// a web session slides its idle window, never past 30 days from sign-in.
	// The access token takes its "chn" from the STORED session, never from
	// this request's header, so leaving X-Client-Channel out of a refresh
	// does not turn a web session into one the money routes do not ask.
	session, err := q.GetRefreshTokenSession(ctx, tokenHash)
	if err != nil {
		logger.Error("auth.refresh: read session facts failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}
	if session.SessionID == nil {
		// A token issued before the sign-in got an id: the chain gets one now.
		id := uuid.New()
		session.SessionID = &id
	}
	// The new end comes first: the access token never outlives the session
	// (a mini app session ends 30 minutes after the exchange, so a refresh
	// at minute 29 must not hand out an access token valid until minute 44).
	now := time.Now().UTC()
	newRefreshExp := sessionEnd(session, now)
	ttl := accessTTL(newRefreshExp, now)
	if ttl <= 0 {
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope("auth.refresh_token_expired", "refresh token has expired", r))
		return
	}
	accessToken, exp, err := auth.IssueSessionJWT(
		h.jwtSecret,
		actorID,
		h.jwtIssuer,
		h.jwtAudience,
		ttl,
		sessionClaims(session),
	)
	if err != nil {
		logger.Error("auth.refresh: issue JWT failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_mint_failed", "failed to issue access token", r))
		return
	}

	// PR2-03: rotate the refresh token — mark the old one rotated and issue a new one.
	newRawToken, err := users.GenerateVerificationToken()
	if err != nil {
		logger.Error("auth.refresh: generate new refresh token failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_generation_failed", "failed to generate new refresh token", r))
		return
	}
	newTokenHash := users.TokenHash(newRawToken)

	rotated, err := q.RotateRefreshToken(ctx, tokenHash)
	if err != nil {
		logger.Error("auth.refresh: revoke old token failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.revoke_failed", "failed to revoke old refresh token", r))
		return
	}
	if rotated == 0 {
		// Another refresh, a sign-out or a sweep revoked the token after it was
		// read above. That request owns the outcome: this one issues nothing
		// and revokes nothing else.
		_ = tx.Rollback(ctx)
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope("auth.invalid_refresh_token", "refresh token has been revoked", r))
		return
	}
	if err := q.InsertRefreshTokenSession(ctx, newTokenHash, actorID, newRefreshExp, session); err != nil {
		logger.Error("auth.refresh: insert new refresh token failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.token_insert_failed", "failed to save new refresh token", r))
		return
	}

	if err := tx.Commit(ctx); err != nil {
		logger.Error("auth.refresh: commit failed", "error", err)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("internal.transaction_failed", "failed to commit token rotation", r))
		return
	}

	// Feature #118: update Redis session tracking after successful rotation.
	// A mini app session stays out of it, see trackNewSession.
	if h.sessionStore != nil && !isMiniappSession(session) {
		userIDStr := actorID.String()
		// Revoke the old raw token in Redis.
		if rErr := h.sessionStore.RevokeSession(ctx, userIDStr, req.RefreshToken, row.ExpiresAt); rErr != nil {
			logger.Warn("auth.refresh: redis revoke old session failed (DB revocation succeeded)", "error", rErr)
		}
		// Track the new raw token in Redis.
		if tErr := h.sessionStore.TrackSession(ctx, userIDStr, newRawToken, newRefreshExp); tErr != nil {
			logger.Warn("auth.refresh: redis track new session failed", "error", tErr, "user_id", userIDStr)
		}
	}

	slog.Info("auth.refresh: token rotated",
		"user_id", actorID.String(),
	)

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessToken,
		"refresh_token": newRawToken,
		"token_type":    "Bearer",
		"expires_at":    exp.UTC().Format(time.RFC3339),
		"user_id":       actorID.String(),
	})
}

// trackNewSession records a new sign-in in the session store and evicts the
// oldest sessions above MaxConcurrentSessions (feature #118). It runs after
// the sign-in committed and never fails it.
//
// A Telegram mini app session is not tracked: it lasts 30 minutes and the
// organizer may open the editor several times in that time, so counting it
// would push the person's main web or admin session out of the limit. It is
// still a refresh_tokens row, so "sign out everywhere" and a deactivated
// account end it like any other.
func (h *Handler) trackNewSession(ctx context.Context, actorID uuid.UUID, refreshToken string, refreshExp time.Time, session gen.RefreshTokenSession) {
	logger := logging.FromContext(ctx)
	if h.sessionStore != nil && !isMiniappSession(session) {
		userIDStr := actorID.String()
		now := time.Now().UTC()

		if h.maxConcurrentSessions > 0 {
			tokensToEvict, evictErr := h.sessionStore.PruneAndEvict(ctx, userIDStr, h.maxConcurrentSessions-1, now)
			if evictErr != nil {
				logger.Warn("auth.login: session prune failed (continuing)", "error", evictErr)
			} else if len(tokensToEvict) > 0 {
				evictTx, txErr := h.db.BeginTx(ctx, pgx.TxOptions{})
				if txErr != nil {
					logger.Warn("auth.login: cannot begin evict tx", "error", txErr)
				} else {
					eq := gen.New(evictTx)
					for _, tok := range tokensToEvict {
						// The session store holds the raw token, the database its
						// hash; the store itself is revoked by the raw value.
						if rErr := eq.RevokeRefreshToken(ctx, users.TokenHash(tok)); rErr != nil {
							logger.Warn("auth.login: DB revoke evicted session failed",
								"error", rErr,
								"token_prefix", tok[:min(len(tok), 8)],
							)
						}
						_ = h.sessionStore.RevokeSession(ctx, userIDStr, tok, now.Add(refreshTokenTTL))
					}
					if cErr := evictTx.Commit(ctx); cErr != nil {
						logger.Warn("auth.login: commit evict tx failed", "error", cErr)
						_ = evictTx.Rollback(ctx)
					}
				}
			}
		}

		if trackErr := h.sessionStore.TrackSession(ctx, userIDStr, refreshToken, refreshExp); trackErr != nil {
			logger.Warn("auth.login: session track failed (continuing)", "error", trackErr)
		}
	}
}
