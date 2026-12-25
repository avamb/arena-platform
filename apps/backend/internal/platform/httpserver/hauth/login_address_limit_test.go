package hauth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
)

const loginTestPassword = "correct horse"

// loginDB knows one account, person@example.test. down makes it unreachable.
type loginDB struct {
	hash string
	down bool
}

func (d *loginDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	if d.down {
		return nil, fmt.Errorf("no connection")
	}
	return &loginTx{db: d}, nil
}

type loginTx struct {
	pgx.Tx
	db *loginDB
}

func (*loginTx) Rollback(context.Context) error { return nil }
func (*loginTx) Commit(context.Context) error   { return nil }
func (*loginTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (tx *loginTx) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	return loginRow{known: args[0] == "person@example.test", hash: tx.db.hash}
}

type loginRow struct {
	known bool
	hash  string
}

func (r loginRow) Scan(dest ...any) error {
	if !r.known {
		return pgx.ErrNoRows
	}
	*dest[0].(*uuid.UUID) = uuid.MustParse("0197aaaa-0000-7000-8000-000000000001")
	*dest[2].(*string) = r.hash
	*dest[4].(*time.Time) = time.Now()
	return nil
}

func newLoginLimitHandler(t *testing.T) (*Handler, *loginDB) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(loginTestPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	db := &loginDB{hash: string(hash)}
	return New(db, nil, nil, "unit-test-secret-0123456789-0123456789", "arena-api", "arena-api", 0, 0), db
}

func login(h *Handler, email, password, remote string) *httptest.ResponseRecorder {
	return sendAccountRequest(h.Login, http.MethodPost, "/v1/auth/login",
		fmt.Sprintf(`{"email":%q,"password":%q}`, email, password), remote)
}

// failSignIns makes n failed sign-ins from remote, each for another address.
func failSignIns(t *testing.T, h *Handler, n int, remote func(i int) string) {
	t.Helper()
	for i := 0; i < n; i++ {
		if rec := login(h, fmt.Sprintf("nobody%d@example.test", i), "wrong", remote(i)); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401; %s", i, rec.Code, rec.Body.String())
		}
	}
}

func fixed(remote string) func(int) string { return func(int) string { return remote } }

func TestLogin_FailedAttemptsLimitedPerClientAddress(t *testing.T) {
	h, _ := newLoginLimitHandler(t)
	const remote = "198.51.100.7:1000"
	failSignIns(t, h, loginFailuresPerAddress, fixed(remote))

	assertRateLimited(t, login(h, "person@example.test", loginTestPassword, remote))
	if n := h.rateLimiter.Count("198.51.100.7:person@example.test"); n != 0 {
		t.Fatalf("the address+email limiter counted %d refused requests", n)
	}
	if rec := login(h, "person@example.test", loginTestPassword, "198.51.100.8:1000"); rec.Code != http.StatusOK {
		t.Fatalf("another client address: status = %d; %s", rec.Code, rec.Body.String())
	}
}

func TestLogin_WrongPasswordCountsForTheAddress(t *testing.T) {
	h, _ := newLoginLimitHandler(t)
	if rec := login(h, "person@example.test", "wrong", "198.51.100.7:1"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", rec.Code)
	}
	if n := h.loginFailures.Count("login-ip:198.51.100.7"); n != 1 {
		t.Fatalf("failed attempts counted = %d, want 1", n)
	}
}

// Only wrong credentials are failed attempts: a sign-in that works, an empty
// password, the 429 of one e-mail and an unavailable database are not.
func TestLogin_OtherAnswersAreNotCountedForTheAddress(t *testing.T) {
	h, db := newLoginLimitHandler(t)
	const remote, key = "198.51.100.7:1000", "login-ip:198.51.100.7"
	for i := 0; i < loginFailuresPerAddress+20; i++ {
		if rec := login(h, "person@example.test", loginTestPassword, remote); rec.Code != http.StatusOK {
			t.Fatalf("sign-in %d: status = %d; %s", i, rec.Code, rec.Body.String())
		}
	}
	if n := h.loginFailures.Count(key); n != 0 {
		t.Fatalf("successful sign-ins counted: %d", n)
	}
	login(h, "blank@example.test", "", remote)
	db.down = true
	for i := 0; i < loginRateLimitAttempts; i++ {
		login(h, "down@example.test", "x", remote)
	}
	assertRateLimited(t, login(h, "down@example.test", "x", remote))
	if n := h.loginFailures.Count(key); n != 0 {
		t.Fatalf("answers that checked no password were counted: %d", n)
	}
}

func TestLogin_IPv6ClientsAreGroupedBy64(t *testing.T) {
	h, _ := newLoginLimitHandler(t)
	failSignIns(t, h, loginFailuresPerAddress, func(i int) string {
		return fmt.Sprintf("[2001:db8:1:2::%x]:443", i+1)
	})
	assertRateLimited(t, login(h, "person@example.test", loginTestPassword, "[2001:db8:1:2:ffff::1]:443"))
	if rec := login(h, "person@example.test", loginTestPassword, "[2001:db8:1:3::1]:443"); rec.Code != http.StatusOK {
		t.Fatalf("another /64: status = %d; %s", rec.Code, rec.Body.String())
	}
}

// The slot is taken before the password check, so requests that run together
// share one limit.
func TestLogin_AddressLimitHoldsForParallelRequests(t *testing.T) {
	h, _ := newLoginLimitHandler(t)
	var wrong, limited atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 3 * loginFailuresPerAddress {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			switch login(h, fmt.Sprintf("nobody%d@example.test", i), "wrong", "198.51.100.7:1").Code {
			case http.StatusUnauthorized:
				wrong.Add(1)
			case http.StatusTooManyRequests:
				limited.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wrong.Load() != loginFailuresPerAddress || limited.Load() != 2*loginFailuresPerAddress {
		t.Fatalf("401: %d, 429: %d; want %d and %d", wrong.Load(), limited.Load(), loginFailuresPerAddress, 2*loginFailuresPerAddress)
	}
}

// A request without a password is no attempt and leaves no key.
func TestLogin_BlankPasswordLeavesNoKey(t *testing.T) {
	h, _ := newLoginLimitHandler(t)
	if rec := login(h, "person@example.test", " ", "198.51.100.7:1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
	if n := h.rateLimiter.Count("198.51.100.7:person@example.test"); n != 0 {
		t.Fatalf("address+email attempts = %d, want 0", n)
	}
}

// Behind the proxy the limit follows the client, not the proxy.
func TestLogin_AddressLimitFollowsTheClientBehindTheProxy(t *testing.T) {
	h, _ := newLoginLimitHandler(t)
	h.trustedProxyCount = 1
	key := func(xff string) string {
		r := httptest.NewRequest(http.MethodPost, "/v1/auth/login", http.NoBody)
		r.RemoteAddr = "10.0.0.2:1"
		r.Header.Set("X-Forwarded-For", xff)
		return h.loginAddressKey(r)
	}
	if a, b := key("198.51.100.7"), key("198.51.100.8"); a == b {
		t.Fatalf("two clients share the key %q", a)
	}
}
