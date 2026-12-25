package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// disputeKey is a key that answers GetDispute with err.
type disputeKey struct {
	readBackModule
	err error
}

func (k *disputeKey) GetDispute(context.Context, string) (payments.Dispute, error) {
	return payments.Dispute{}, k.err
}

// TestRetiredModule_SecondKeyOutcome: a refusal is the outcome only when every
// key gave a final answer; an outage or a database error is returned as it is.
func TestRetiredModule_SecondKeyOutcome(t *testing.T) {
	refused := fmt.Errorf("%w: 401", payments.ErrDisputeNotWritable)
	notFound := fmt.Errorf("%w: 404", payments.ErrDisputeNotFound)
	outage, dbDown := errors.New("status 503"), errors.New("database is down")
	for _, tc := range []struct {
		name   string
		own    error
		others []error
		list   error
		want   error
		key    int // which key answers: 0 none, 1 the retired one, 2.. the others
	}{
		{"own key works", nil, nil, dbDown, nil, 1},
		{"own key has another failure", outage, []error{nil}, nil, outage, 0},
		{"key in use works", refused, []error{notFound, nil}, nil, nil, 3},
		{"every key refused", refused, []error{refused}, nil, refused, 0},
		{"the key in use does not have it", refused, []error{notFound}, nil, refused, 0},
		{"the key in use has an outage", refused, []error{notFound, outage, refused}, nil, outage, 0},
		{"the configurations cannot be read", refused, nil, dbDown, dbDown, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := []readBackModule{&disputeKey{err: tc.own}}
			for _, err := range tc.others {
				keys = append(keys, &disputeKey{err: err})
			}
			m := &retiredModule{readBackModule: keys[0], inUse: func(context.Context) ([]readBackModule, error) { return keys[1:], tc.list }}
			if _, err := m.GetDispute(t.Context(), "dp_1"); !errors.Is(err, tc.want) {
				t.Errorf("GetDispute = %v, want %v", err, tc.want)
			}
			r, err := m.ResponderForDispute(t.Context(), "dp_1")
			if !errors.Is(err, tc.want) {
				t.Errorf("ResponderForDispute = %v, want %v", err, tc.want)
			}
			if tc.key == 0 {
				if r != nil {
					t.Errorf("a key was chosen: %v", r)
				}
			} else if r != payments.DisputeResponder(keys[tc.key-1]) {
				t.Errorf("chose %v, want key %d", r, tc.key)
			}
		})
	}
}
