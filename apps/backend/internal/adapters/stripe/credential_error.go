package stripe

import (
	"errors"
	"net/http"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// refusedKeyError marks an error as a verdict on the key without changing its
// text or what it already wraps.
type refusedKeyError struct{ err error }

func (e *refusedKeyError) Error() string   { return e.err.Error() }
func (e *refusedKeyError) Unwrap() []error { return []error{e.err, payments.ErrCredentialRefused} }

// markRefusedKey returns err wrapping payments.ErrCredentialRefused too when
// cause is Stripe refusing the key itself: revoked, or without the right to
// the call. Only a read that has another key to try looks at it.
func markRefusedKey(cause, err error) error {
	var e *apiError
	if errors.As(cause, &e) && e.refusesKey() {
		return &refusedKeyError{err: err}
	}
	return err
}

// refusesKey: Stripe itself says so. A 401 or 403 of a proxy or an edge, which
// has no Stripe error in its body, says nothing about the key.
func (e *apiError) refusesKey() bool {
	return e.definitive() && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden || e.Type == "permission_error")
}
