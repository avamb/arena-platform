// Package hauth owns the HTTP handlers for the auth domain:
// register, email verify, login, refresh, logout, and password reset.
// It depends only on the httputil sub-package (no import cycle back to httpserver).
package hauth

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ratelimit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/redissession"
)

const (
	loginRateLimitAttempts = 5
	loginRateLimitWindow   = 15 * time.Minute
	// loginFailuresPerAddress is how many failed sign-ins one client address
	// may make within loginRateLimitWindow, over all e-mail addresses.
	loginFailuresPerAddress = 60
)

// Exported constants for use by the httpserver shim layer (auth_shims.go).
const (
	LoginRateLimitAttempts = loginRateLimitAttempts
	LoginRateLimitWindow   = loginRateLimitWindow
)

// Exported TTL constants for use by the httpserver shim layer (auth_login_test.go).
// These are defined in login.go but re-exported here so the shim file can forward
// them as package-level constants without importing login.go symbols directly.
const (
	AccessTokenTTL  = accessTokenTTL
	RefreshTokenTTL = refreshTokenTTL
)

// DB is the minimal database interface required by auth handlers.
type DB interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// Handler owns all auth domain HTTP handlers and their resolved dependencies.
type Handler struct {
	db                    DB
	audit                 audit.Writer
	sessionStore          redissession.Store
	jwtSecret             string
	jwtIssuer             string
	jwtAudience           string
	maxConcurrentSessions int
	rateLimiter           ratelimit.Limiter
	// loginFailures counts failed sign-ins per client address (login.go). Nil
	// allows every request.
	loginFailures *ratelimit.SlidingWindow
	// trustedProxyCount is forwarded to httputil.TrustedClientIP so that the
	// rate-limit key is derived from the real client IP rather than from the
	// client-controlled X-Forwarded-For header. See config.TrustedProxyCount.
	trustedProxyCount int
	// webSessionIdle is the idle window of a web event center session
	// (session_policy.go); zero keeps the fixed refresh lifetime.
	webSessionIdle time.Duration
	// stepUpLimiter counts wrong passwords on POST /v1/auth/step-up.
	stepUpLimiter ratelimit.Limiter
	// webLinkLimiter counts exchanges on POST /v1/auth/web/link per address.
	webLinkLimiter ratelimit.Limiter
	// miniappKey is the derived key Telegram signs Mini App launch data with
	// (nil = POST /v1/auth/telegram-miniapp answers 503); miniappLimiter
	// counts requests per client address; miniappNow is the clock (tests).
	miniappKey     []byte
	miniappLimiter ratelimit.Limiter
	miniappMetrics MiniappMetrics
	miniappNow     func() time.Time
	// accountLimits count requests on register, password reset and e-mail
	// verification (account_limits.go).
	accountLimits accountLimiters
}

func newLoginFailures() *ratelimit.SlidingWindow {
	return ratelimit.New(ratelimit.Config{MaxAttempts: loginFailuresPerAddress, Window: loginRateLimitWindow})
}

// New creates a Handler. jwtSecret, issuer, and audience must be fully resolved
// by the caller (mount_auth.go derives them from the stub provider or hardcoded
// fallbacks before calling New).
//
// trustedProxies controls how many reverse-proxy hops are trusted when
// deriving the client IP for rate limiting — see httputil.TrustedClientIP.
// Pass 0 (the safe default) if the API server receives connections directly
// or you are not behind a load balancer / reverse proxy.
func New(
	db DB,
	auditW audit.Writer,
	store redissession.Store,
	jwtSecret, issuer, audience string,
	maxSessions int,
	trustedProxies int,
) *Handler {
	return &Handler{
		db:                    db,
		audit:                 auditW,
		sessionStore:          store,
		jwtSecret:             jwtSecret,
		jwtIssuer:             issuer,
		jwtAudience:           audience,
		maxConcurrentSessions: maxSessions,
		trustedProxyCount:     trustedProxies,
		rateLimiter: ratelimit.New(ratelimit.Config{
			MaxAttempts: loginRateLimitAttempts,
			Window:      loginRateLimitWindow,
		}),
		loginFailures:  newLoginFailures(),
		webSessionIdle: DefaultWebSessionIdle,
		stepUpLimiter:  newStepUpLimiter(),
		webLinkLimiter: newWebLinkLimiter(),
		miniappLimiter: newMiniappLimiter(),
		accountLimits:  newAccountLimiters(),
	}
}

// NewWithLimiter is like New but accepts an external ratelimit.Limiter instead of
// constructing the default sliding-window limiter. Used by the httpserver shim layer
// (auth_shims.go) so that auth_login_test.go can substitute a test-controlled limiter
// via the package-level loginRateLimiter variable.
func NewWithLimiter(
	db DB,
	auditW audit.Writer,
	store redissession.Store,
	jwtSecret, issuer, audience string,
	maxSessions int,
	trustedProxies int,
	limiter ratelimit.Limiter,
) *Handler {
	return &Handler{
		db:                    db,
		audit:                 auditW,
		sessionStore:          store,
		jwtSecret:             jwtSecret,
		jwtIssuer:             issuer,
		jwtAudience:           audience,
		maxConcurrentSessions: maxSessions,
		trustedProxyCount:     trustedProxies,
		rateLimiter:           limiter,
		loginFailures:         newLoginFailures(),
		webSessionIdle:        DefaultWebSessionIdle,
		stepUpLimiter:         newStepUpLimiter(),
		webLinkLimiter:        newWebLinkLimiter(),
		miniappLimiter:        newMiniappLimiter(),
		accountLimits:         newAccountLimiters(),
	}
}
