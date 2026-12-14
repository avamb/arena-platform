package shop

import (
	"slices"
	"testing"
)

func TestPickupFulfillmentTransitions(t *testing.T) {
	tests := []struct {
		from     string
		pickup   []string
		shipping []string
	}{
		{StepWaiting, []string{StepHandedOver, StepFailed}, []string{StepPacked, StepHandedOver, StepFailed}},
		{StepPacked, nil, []string{StepHandedOver, StepFailed}},
		{StepFailed, []string{StepHandedOver}, []string{StepHandedOver}},
		{StepHandedOver, nil, []string{StepDelivered, StepFailed}},
		{StepDelivered, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.from, func(t *testing.T) {
			if got := NextSteps(tt.from, DeliveryPickup); !slices.Equal(got, tt.pickup) {
				t.Errorf("pickup next steps = %v, want %v", got, tt.pickup)
			}
			if got := NextSteps(tt.from); !slices.Equal(got, tt.shipping) {
				t.Errorf("courier next steps = %v, want %v", got, tt.shipping)
			}
			for to := range fulfillmentSteps {
				if got := CanMove(tt.from, to, DeliveryPickup); got != slices.Contains(tt.pickup, to) {
					t.Errorf("pickup CanMove(%q, %q) = %t", tt.from, to, got)
				}
			}
		})
	}
}
