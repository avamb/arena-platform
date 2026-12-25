package worker

import "strings"

// LetterMaxAttempts is max_attempts of every job that sends a letter to a
// person. With the default retry pauses (10 s doubling up to 10 min) twelve
// attempts cover about one hour without a mail server.
const LetterMaxAttempts = 12

// PermanentPrefix starts last_error of a job whose failure no retry can cure.
const PermanentPrefix = "permanent: "

// permanentError marks a failure that repeating the job cannot cure.
type permanentError struct{ err error }

func (e *permanentError) Error() string   { return e.err.Error() }
func (e *permanentError) Unwrap() error   { return e.err }
func (e *permanentError) Permanent() bool { return true }

// Permanent marks err as a failure that no retry can cure: the worker moves
// the job to the dead letter at once. Permanent(nil) is nil.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

// IsPermanent reports whether err is a failure no retry can cure: made by
// Permanent, or any error in the chain whose Permanent() method says so (the
// mail adapter's errors do, without importing this package). Of several joined
// errors every one must be permanent: a retry may still cure the others.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	if p, ok := err.(interface{ Permanent() bool }); ok && p.Permanent() { //nolint:errorlint // the chain is walked below
		return true
	}
	switch x := err.(type) { //nolint:errorlint // walks the chain itself
	case interface{ Unwrap() error }:
		return IsPermanent(x.Unwrap())
	case interface{ Unwrap() []error }:
		all := false
		for _, e := range x.Unwrap() {
			if e == nil {
				continue
			}
			if !IsPermanent(e) {
				return false
			}
			all = true
		}
		return all
	}
	return false
}

// failureText is what the worker stores as last_error.
func failureText(err error) string {
	text := err.Error()
	if IsPermanent(err) && !strings.HasPrefix(text, PermanentPrefix) {
		text = PermanentPrefix + text
	}
	return truncate(text, 4000)
}
