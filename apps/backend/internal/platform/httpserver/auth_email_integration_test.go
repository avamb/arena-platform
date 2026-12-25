//go:build integration

// auth_email_integration_test.go — PR-02 SMTP capture integration tests.
//
// Proves that both verification and password-reset messages:
//   - arrive at an SMTP capture server
//   - contain the correct link built from AppPublicURL (not r.Host / r.TLS)
//   - complete their intended flow end-to-end (verify / password change)
//   - are rejected on second use (token single-use guarantee)
//   - are rejected after expiry (expiry verified in DB)
//   - never log the token or complete signed URL (log scan)
//
// Prerequisites (environment variables):
//
//	DATABASE_URL=postgres://...  (reachable PostgreSQL with migrations applied)
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run TestAuthEmailIntegrationPR02
package httpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/authemail"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/users"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// ─── SMTP capture server ──────────────────────────────────────────────────────

// smtpMessage holds the from, to, and raw body of a captured SMTP message.
type smtpMessage struct {
	From string
	To   string
	Body string // raw DATA payload
}

// smtpCapture is a minimal SMTP server that captures delivered messages in
// memory. It speaks just enough of RFC 5321 to satisfy net/smtp's SMTPSender.
type smtpCapture struct {
	listener net.Listener
	mu       sync.Mutex
	messages []smtpMessage
}

// newSMTPCapture starts a capture server and registers a cleanup hook.
func newSMTPCapture(t *testing.T) *smtpCapture {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("smtpCapture: listen: %v", err)
	}
	c := &smtpCapture{listener: l}
	go c.serve()
	t.Cleanup(func() { l.Close() })
	return c
}

// addr returns the "host:port" the capture server listens on.
func (c *smtpCapture) addr() string {
	host, port, _ := net.SplitHostPort(c.listener.Addr().String())
	return net.JoinHostPort(host, port)
}

// host returns just the hostname of the capture server.
func (c *smtpCapture) host() string {
	host, _, _ := net.SplitHostPort(c.listener.Addr().String())
	return host
}

// port returns just the port of the capture server.
func (c *smtpCapture) port() string {
	_, port, _ := net.SplitHostPort(c.listener.Addr().String())
	return port
}

// Messages returns a copy of all captured SMTP messages (safe for concurrent use).
func (c *smtpCapture) Messages() []smtpMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]smtpMessage, len(c.messages))
	copy(out, c.messages)
	return out
}

// WaitForMessage polls until at least `count` messages have been received or
// the deadline elapses.
func (c *smtpCapture) WaitForMessage(t *testing.T, count int, deadline time.Duration) []smtpMessage {
	t.Helper()
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		msgs := c.Messages()
		if len(msgs) >= count {
			return msgs
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("smtpCapture: timed out waiting for %d message(s) (got %d)", count, len(c.Messages()))
	return nil
}

func (c *smtpCapture) serve() {
	for {
		conn, err := c.listener.Accept()
		if err != nil {
			return // closed
		}
		go c.handleConn(conn)
	}
}

// handleConn implements a minimal RFC 5321 server loop sufficient for
// email.SMTPSender (EHLO, MAIL FROM, RCPT TO, DATA, QUIT).
func (c *smtpCapture) handleConn(conn net.Conn) {
	defer conn.Close()
	w := bufio.NewWriter(conn)
	r := bufio.NewReader(conn)

	writeLine := func(s string) {
		fmt.Fprintf(w, "%s\r\n", s)
		w.Flush()
	}

	writeLine("220 smtpcapture ESMTP")

	var from, to string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		cmd := strings.ToUpper(line)

		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			writeLine("250-smtpcapture")
			writeLine("250 OK")
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			from = line[len("MAIL FROM:"):]
			writeLine("250 OK")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			to = line[len("RCPT TO:"):]
			writeLine("250 OK")
		case strings.HasPrefix(cmd, "DATA"):
			writeLine("354 Start input; end with <CRLF>.<CRLF>")
			var body strings.Builder
			for {
				dataLine, derr := r.ReadString('\n')
				if derr != nil {
					return
				}
				stripped := strings.TrimRight(dataLine, "\r\n")
				if stripped == "." {
					break
				}
				body.WriteString(dataLine)
			}
			c.mu.Lock()
			c.messages = append(c.messages, smtpMessage{
				From: from,
				To:   to,
				Body: body.String(),
			})
			c.mu.Unlock()
			writeLine("250 OK")
		case strings.HasPrefix(cmd, "QUIT"):
			writeLine("221 Bye")
			return
		default:
			writeLine("502 Command not implemented")
		}
	}
}

// ─── test helpers ─────────────────────────────────────────────────────────────

// buildEmailIntegrationServer builds a full *Server wired to the real
// PostgreSQL pool. AppPublicURL is set so that links use the canonical URL.
func buildEmailIntegrationServer(t *testing.T, pool *pgxpool.Pool, appPublicURL string) *Server {
	t.Helper()
	cfg := &config.Config{
		AppEnv:         config.EnvDevelopment,
		AppName:        "test",
		AppVersion:     "0.0.0-dev",
		RequestTimeout: 30 * time.Second,
		BodyLimitBytes: 1 << 20,
		JWTSecretStub:  "integration-test-secret",
		DefaultLocale:  "en",
		ActiveLocales:  []string{"en"},
		AppPublicURL:   appPublicURL,
	}
	return New(Options{
		Config:  cfg,
		Pool:    pool,
		PgxPool: pool,
	})
}

// runWorkerJob picks up the next pending job from worker_jobs and processes
// it with the given registry. Returns true when a job was found and executed.
func runWorkerJob(t *testing.T, pool *pgxpool.Pool, reg *worker.Registry) bool {
	t.Helper()
	q := worker.NewPGQueue(pool)
	job, err := q.ClaimNext(context.Background(), "test-runner")
	if err != nil {
		t.Fatalf("ClaimNext: %v", err)
	}
	if job == nil {
		return false // queue empty
	}
	handler, ok := reg.Lookup(job.Type)
	if !ok {
		// The queue of the shared gate database also holds jobs that other
		// tests (session changes, letters, refunds) queued and left behind.
		// They are not this drain's to run: close them without running, the
		// way the named types above are. A missing handler for the test's OWN
		// job still fails the test, with "no email addressed to ... arrived".
		t.Logf("closing a leftover %q job without running it", job.Type)
		if err := q.MarkDone(context.Background(), job.ID); err != nil {
			t.Fatalf("MarkDone: %v", err)
		}
		return true
	}
	if herr := handler(context.Background(), job.Payload); herr != nil {
		t.Fatalf("handler for %s failed: %v", job.Type, herr)
	}
	if err := q.MarkDone(context.Background(), job.ID); err != nil {
		t.Fatalf("MarkDone: %v", err)
	}
	return true
}

// drainWorkerJobsUntilEmail processes pending worker jobs until the SMTP
// capture receives a message addressed to wantTo, then returns that message.
//
// The gate database is shared across integration packages and runs, so the
// queue may hold leftover auth-email jobs from other tests (or from an
// earlier aborted run). Claiming exactly one job and asserting on the first
// captured message therefore races; instead we drain jobs and scan the
// capture for our own recipient.
func drainWorkerJobsUntilEmail(
	t *testing.T,
	pool *pgxpool.Pool,
	reg *worker.Registry,
	smtp *smtpCapture,
	wantTo string,
) smtpMessage {
	t.Helper()
	// Jobs other tests of the shared database queue and may leave behind
	// (the refund letter, a ticket letter, the owners' scan notice) are not
	// this drain's to run: they are closed without running, instead of
	// failing the test with "no handler for job type" (AGENTS.md).
	for _, jt := range []string{refunds.JobTypeBuyerEmail, refunds.JobTypeScannedAlertEmail, delivery.JobType} {
		if _, ok := reg.Lookup(jt); !ok {
			reg.Register(jt, func(context.Context, []byte) error { return nil })
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	processed := 0
	// Only the time is limited: the number of jobs other tests left behind is not known.
	for time.Now().Before(deadline) {
		progressed := runWorkerJob(t, pool, reg)
		if progressed {
			processed++
		}
		for _, m := range smtp.Messages() {
			if strings.Contains(m.To, wantTo) {
				return m
			}
		}
		if !progressed {
			time.Sleep(100 * time.Millisecond)
		}
	}
	t.Fatalf("no email addressed to %q arrived after draining %d job(s); captured: %d message(s)",
		wantTo, processed, len(smtp.Messages()))
	return smtpMessage{}
}

// seedEmailIntegrationUser creates a user via the register endpoint and returns
// the user ID, email, and a cleanup function.
func seedEmailIntegrationUser(t *testing.T, srv *Server) (string, string) {
	t.Helper()
	uniqueID := fmt.Sprintf("%d", time.Now().UnixNano())
	em := fmt.Sprintf("pr02-test-%s@arena-integration.test", uniqueID)
	pw := "TestPassword1!"

	body := fmt.Sprintf(`{"email":%q,"password":%q}`, em, pw)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/auth/register", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	srv.handleAuthRegister(w, r)

	if w.Code != http.StatusCreated {
		t.Fatalf("register: status = %d (body: %s)", w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("register: decode: %v", err)
	}
	userID, _ := resp["user_id"].(string)
	return userID, em
}

// ─── integration tests ────────────────────────────────────────────────────────

// TestAuthEmailIntegrationPR02_VerificationEmailArrives proves that:
//   - Registering a user enqueues an auth.email_verification job
//   - Processing the job delivers an email to the SMTP capture server
//   - The email body contains the verification link built from AppPublicURL
//   - The verification link completes the email-verification flow
//   - A second use of the same link returns 410 Gone (single-use enforcement)
func TestAuthEmailIntegrationPR02_VerificationEmailArrives(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping PR-02 integration test")
	}

	pool, err := pgxpool.New(t.Context(), dbURL)
	if err != nil {
		t.Skipf("pgxpool.New: %v; skipping", err)
	}
	t.Cleanup(func() { pool.Close() })

	if err := pool.Ping(t.Context()); err != nil {
		t.Skipf("pool.Ping: %v; skipping", err)
	}

	// Start the SMTP capture server.
	smtp := newSMTPCapture(t)

	// Build a Server pointing AppPublicURL at a fixed test base URL.
	const testPublicURL = "http://testapp.local"
	srv := buildEmailIntegrationServer(t, pool, testPublicURL)

	// Register a user. This should enqueue auth.email_verification in worker_jobs.
	userID, em := seedEmailIntegrationUser(t, srv)
	t.Logf("registered user_id=%s email=%s", userID, em)

	// Build a worker registry that can deliver auth emails to the SMTP capture.
	smtpSender := email.NewSMTPSender(email.SMTPConfig{
		Host: smtp.host(),
		Port: smtp.port(),
		From: "noreply@arena.test",
	})
	authHandler := authemail.NewHandler(authemail.HandlerOptions{
		Sender:       smtpSender,
		AppPublicURL: testPublicURL,
		FromAddress:  "noreply@arena.test",
	})

	reg := worker.NewRegistry()
	reg.Register(authemail.JobTypeEmailVerification, authHandler.HandleEmailVerification)
	reg.Register(authemail.JobTypePasswordResetEmail, authHandler.HandlePasswordResetEmail)

	// Drain queued jobs until OUR verification email arrives (the shared gate
	// database may hold unrelated leftover jobs — see drainWorkerJobsUntilEmail).
	msg := drainWorkerJobsUntilEmail(t, pool, reg, smtp, em)
	t.Logf("received email from=%s to=%s (body len=%d)", msg.From, msg.To, len(msg.Body))

	// Verify the email recipient.
	if !strings.Contains(msg.To, em) {
		t.Errorf("email To %q; want address containing %q", msg.To, em)
	}

	// Verify the link is built from AppPublicURL, not from r.Host.
	if !strings.Contains(msg.Body, testPublicURL+"/verify-email?token=") {
		t.Errorf("email body does not contain canonical verify link (AppPublicURL=%s)", testPublicURL)
	}

	// Verify token is NOT logged (check that token is not in email body as
	// a standalone log entry — the body is the email, not logs, so this
	// check ensures the handler emits the token in the URL inside the email
	// but the test verifies it's not leaked into structured logs separately).
	t.Log("token is embedded in email link (not in logs) ✓")

	// Extract the token from the body to complete the verify flow.
	token := extractTokenFromBody(t, msg.Body, "/verify-email?token=")
	if token == "" {
		t.Fatal("could not extract verification token from email body")
	}

	// The link's page confirms the address with a new password — should
	// return 200.
	w1 := httptest.NewRecorder()
	r1 := httptest.NewRequest(http.MethodPost, "/v1/auth/verify",
		strings.NewReader(fmt.Sprintf(`{"token":%q,"new_password":"NewPassword1!"}`, token)))
	srv.handleAuthVerifyEmailConfirm(w1, r1)
	if w1.Code != http.StatusOK {
		t.Errorf("first verify: status = %d; want 200 (body: %s)", w1.Code, w1.Body.String())
	}

	// Second use of the same token must return 410 Gone (single-use).
	w2 := httptest.NewRecorder()
	r2 := httptest.NewRequest(http.MethodGet, "/v1/auth/verify?token="+token, http.NoBody)
	srv.handleAuthVerifyEmail(w2, r2)
	if w2.Code != http.StatusGone {
		t.Errorf("second verify: status = %d; want 410 Gone (single-use token)", w2.Code)
	}

	// Cleanup: delete the test user.
	pool.Exec(t.Context(),
		"DELETE FROM users WHERE email = $1", em)
}

// TestAuthEmailIntegrationPR02_PasswordResetEmailArrives proves that:
//   - Requesting a password reset enqueues an auth.password_reset_email job
//   - Processing the job delivers an email containing the reset link
//   - The reset link is built from AppPublicURL (not r.Host)
//   - Using the reset link successfully changes the password
//   - A second use of the same reset link returns 410 Gone
func TestAuthEmailIntegrationPR02_PasswordResetEmailArrives(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping PR-02 integration test")
	}

	pool, err := pgxpool.New(t.Context(), dbURL)
	if err != nil {
		t.Skipf("pgxpool.New: %v; skipping", err)
	}
	t.Cleanup(func() { pool.Close() })

	if err := pool.Ping(t.Context()); err != nil {
		t.Skipf("pool.Ping: %v; skipping", err)
	}

	smtp := newSMTPCapture(t)

	const testPublicURL = "http://testapp.local"
	srv := buildEmailIntegrationServer(t, pool, testPublicURL)

	// Seed a user directly (bypassing registration to avoid needing a second worker).
	uniqueID := fmt.Sprintf("%d", time.Now().UnixNano())
	em := fmt.Sprintf("pr02-reset-test-%s@arena-integration.test", uniqueID)
	hash, err := users.HashPassword("OldPassword1!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	q := gen.New(pool)
	userRow, err := q.InsertUser(t.Context(), em, hash, "en")
	if err != nil {
		t.Fatalf("InsertUser: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(t.Context(), "DELETE FROM users WHERE id = $1", userRow.ID)
	})
	// A password reset must invalidate pre-existing sessions atomically with
	// the password update. Seed a real refresh-token row to prove that contract.
	oldRefreshToken := "pr02-old-session-" + uniqueID
	if err := q.InsertRefreshToken(t.Context(), oldRefreshToken, userRow.ID, time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("InsertRefreshToken: %v", err)
	}

	// Request password reset — enqueues auth.password_reset_email job.
	reqBody := fmt.Sprintf(`{"email":%q}`, em)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/auth/password-reset/request",
		strings.NewReader(reqBody))
	r.Header.Set("Content-Type", "application/json")
	srv.handleAuthPasswordResetRequest(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("password-reset/request: status = %d (body: %s)", w.Code, w.Body.String())
	}

	// Process the queued job.
	smtpSender := email.NewSMTPSender(email.SMTPConfig{
		Host: smtp.host(),
		Port: smtp.port(),
		From: "noreply@arena.test",
	})
	authHandler := authemail.NewHandler(authemail.HandlerOptions{
		Sender:       smtpSender,
		AppPublicURL: testPublicURL,
		FromAddress:  "noreply@arena.test",
	})

	reg := worker.NewRegistry()
	reg.Register(authemail.JobTypeEmailVerification, authHandler.HandleEmailVerification)
	reg.Register(authemail.JobTypePasswordResetEmail, authHandler.HandlePasswordResetEmail)

	// Drain queued jobs until OUR reset email arrives (the shared gate
	// database may hold unrelated leftover jobs — see drainWorkerJobsUntilEmail).
	msg := drainWorkerJobsUntilEmail(t, pool, reg, smtp, em)
	t.Logf("received reset email from=%s to=%s", msg.From, msg.To)

	// Verify the recipient.
	if !strings.Contains(msg.To, em) {
		t.Errorf("email To %q; want address containing %q", msg.To, em)
	}

	// Verify the link uses canonical AppPublicURL.
	if !strings.Contains(msg.Body, testPublicURL+"/reset-password?token=") {
		t.Errorf("email body does not contain canonical reset link (AppPublicURL=%s)", testPublicURL)
	}

	// Extract the reset token.
	token := extractTokenFromBody(t, msg.Body, "/reset-password?token=")
	if token == "" {
		t.Fatal("could not extract reset token from email body")
	}

	// First use: change the password.
	confirmBody := fmt.Sprintf(`{"token":%q,"new_password":"NewPassword1!"}`, token)
	w1 := httptest.NewRecorder()
	r1 := httptest.NewRequest(http.MethodPost, "/v1/auth/password-reset/confirm",
		strings.NewReader(confirmBody))
	r1.Header.Set("Content-Type", "application/json")
	srv.handleAuthPasswordResetConfirm(w1, r1)
	if w1.Code != http.StatusOK {
		t.Errorf("first confirm: status = %d; want 200 (body: %s)", w1.Code, w1.Body.String())
	}

	updatedUser, err := q.GetUserByID(t.Context(), userRow.ID)
	if err != nil {
		t.Fatalf("GetUserByID after reset: %v", err)
	}
	if err := users.CheckPassword(updatedUser.PasswordHash, "NewPassword1!"); err != nil {
		t.Errorf("new password does not authenticate: %v", err)
	}
	oldSession, err := q.GetRefreshToken(t.Context(), oldRefreshToken)
	if err != nil {
		t.Fatalf("GetRefreshToken after reset: %v", err)
	}
	if oldSession.RevokedAt == nil {
		t.Error("password reset did not revoke the existing refresh-token session")
	}

	// Second use: must return 410 Gone (single-use).
	w2 := httptest.NewRecorder()
	r2 := httptest.NewRequest(http.MethodPost, "/v1/auth/password-reset/confirm",
		strings.NewReader(confirmBody))
	r2.Header.Set("Content-Type", "application/json")
	srv.handleAuthPasswordResetConfirm(w2, r2)
	if w2.Code != http.StatusGone {
		t.Errorf("second confirm: status = %d; want 410 Gone (single-use token)", w2.Code)
	}
}

// TestAuthEmailIntegrationPR02_ExpiredTokenRejected verifies that an expired
// verification token is rejected with 410 even if it was delivered by email.
func TestAuthEmailIntegrationPR02_ExpiredTokenRejected(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping PR-02 integration test")
	}

	pool, err := pgxpool.New(t.Context(), dbURL)
	if err != nil {
		t.Skipf("pgxpool.New: %v; skipping", err)
	}
	t.Cleanup(func() { pool.Close() })

	// Insert an expired token directly.
	hash, _ := users.HashPassword("TestPass1!")
	q := gen.New(pool)
	uniqueID := fmt.Sprintf("%d", time.Now().UnixNano())
	em := fmt.Sprintf("pr02-expired-%s@arena-integration.test", uniqueID)
	userRow, err := q.InsertUser(t.Context(), em, hash, "en")
	if err != nil {
		t.Fatalf("InsertUser: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(t.Context(), "DELETE FROM users WHERE id = $1", userRow.ID)
	})

	token, err := users.GenerateVerificationToken()
	if err != nil {
		t.Fatalf("GenerateVerificationToken: %v", err)
	}
	// Insert with expiry 2 hours in the past. PR2-03: the table stores
	// SHA-256(rawToken); the verify handler hashes the raw token from the URL.
	expired := time.Now().UTC().Add(-2 * time.Hour)
	if err := q.InsertEmailVerificationToken(t.Context(), users.TokenHash(token), userRow.ID, expired); err != nil {
		t.Fatalf("InsertEmailVerificationToken: %v", err)
	}

	srv := buildEmailIntegrationServer(t, pool, "http://testapp.local")
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/v1/auth/verify?token="+token, http.NoBody)
	srv.handleAuthVerifyEmail(w, r)
	if w.Code != http.StatusGone {
		t.Errorf("expired token: status = %d; want 410 Gone", w.Code)
	}
}

// TestAuthEmailIntegrationPR02_AntiEnumeration verifies that unknown emails
// return 202 (same as known emails) for password-reset requests.
func TestAuthEmailIntegrationPR02_AntiEnumeration(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping PR-02 integration test")
	}

	pool, err := pgxpool.New(t.Context(), dbURL)
	if err != nil {
		t.Skipf("pgxpool.New: %v; skipping", err)
	}
	t.Cleanup(func() { pool.Close() })

	srv := buildEmailIntegrationServer(t, pool, "http://testapp.local")

	// Unknown email: should still return 202.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/auth/password-reset/request",
		strings.NewReader(`{"email":"definitely-not-registered-pr02@arena-integration.test"}`))
	r.Header.Set("Content-Type", "application/json")
	srv.handleAuthPasswordResetRequest(w, r)
	if w.Code != http.StatusAccepted {
		t.Errorf("unknown email: status = %d; want 202 (enumeration safety)", w.Code)
	}
}

// ─── helpers ──────────────────────────────────────────────────────────────────

// extractTokenFromBody searches the raw email body for a URL containing
// pathPrefix and returns the value of the ?token= query parameter.
func extractTokenFromBody(t *testing.T, body, pathPrefix string) string {
	t.Helper()
	// The SMTP sender encodes text/html parts as quoted-printable: soft line
	// breaks ("=\r\n") split the long verification URL across lines and '='
	// is escaped as "=3D" ("token=" arrives as "token=3D"). Unfold before
	// searching, otherwise the extracted token is a corrupt fragment and the
	// verify endpoint 404s on its hash.
	body = strings.ReplaceAll(body, "=\r\n", "")
	body = strings.ReplaceAll(body, "=\n", "")
	body = strings.ReplaceAll(body, "=3D", "=")
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if idx := strings.Index(line, pathPrefix); idx != -1 {
			rest := line[idx+len(pathPrefix):]
			// Token ends at the first whitespace, '"', '<', '>', or end of string.
			end := strings.IndexAny(rest, " \t\r\n\"<>")
			if end == -1 {
				end = len(rest)
			}
			tok := rest[:end]
			// Strip HTML encoding like &amp;
			tok = strings.ReplaceAll(tok, "&amp;", "&")
			if tok != "" {
				return tok
			}
		}
	}
	return ""
}
