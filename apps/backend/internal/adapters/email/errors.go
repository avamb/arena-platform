package email

import (
	"errors"
	"net/textproto"
	"strings"
)

// OutcomeUnknownError: the message was handed over in full, but the server's
// final answer never came (a timeout, a lost connection, a shutdown). The
// letter may be on its way, so it must not be sent again by itself. A clear
// 4xx or 5xx answer is not this error: nothing was accepted then.
type OutcomeUnknownError struct{ Err error }

func (e *OutcomeUnknownError) Error() string {
	return "the mail server did not confirm the letter; check whether it arrived before resending: " + e.Err.Error()
}

// Unwrap returns the connection error behind the missing answer.
func (e *OutcomeUnknownError) Unwrap() error { return e.Err }

// Permanent tells the worker not to repeat the job (worker.IsPermanent).
func (e *OutcomeUnknownError) Permanent() bool { return true }

// RecipientError: the recipient address is unusable, either refused by the
// mail server for good (5xx to RCPT TO) or not an address at all.
type RecipientError struct{ Err error }

func (e *RecipientError) Error() string {
	return "the recipient address was refused: " + e.Err.Error()
}

// Unwrap returns the server's refusal.
func (e *RecipientError) Unwrap() error { return e.Err }

// Permanent tells the worker not to repeat the job (worker.IsPermanent).
func (e *RecipientError) Permanent() bool { return true }

// IsOutcomeUnknown reports whether err says the letter may have gone out.
func IsOutcomeUnknown(err error) bool {
	var u *OutcomeUnknownError
	return errors.As(err, &u)
}

// checkRecipient refuses what no server can deliver to. It is deliberately
// loose: the mail server has the last word on a plausible address.
func checkRecipient(to string) error {
	at := strings.LastIndex(to, "@")
	if at < 1 || at == len(to)-1 || strings.ContainsAny(to, " \t\r\n<>") {
		return &RecipientError{Err: errors.New("not an e-mail address")}
	}
	return nil
}

// rcptError types the failure of RCPT TO: a 5xx answer is about the address
// and final, anything else (4xx, a lost connection) may pass on a retry.
func rcptError(err error) error {
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 500 && reply.Code < 600 {
		return &RecipientError{Err: err}
	}
	return err
}

// finalReplyError types the failure of the reply to a complete message: a
// clear 4xx or 5xx is a refusal, everything else leaves the outcome unknown.
func finalReplyError(err error) error {
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 400 && reply.Code < 600 {
		return err
	}
	return &OutcomeUnknownError{Err: err}
}
