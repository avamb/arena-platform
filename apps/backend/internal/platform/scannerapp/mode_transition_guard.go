package scannerapp

import (
	"errors"
	"github.com/google/uuid"
)

var errModeTransitionNotReady = errors.New("scannerapp: mode transition not ready")

// transitionSnapshot is an internal validation primitive, not an API and not
// an enforcement mechanism. A caller must first lock the common barrier,
// collect a complete immutable participant set after the lock, and validate
// each acknowledgement and its authenticated manifest against the device and
// immutable transition target. The boolean does not itself verify a signature,
// durability, or a full roster. No current path uses this to change the mode.
type transitionSnapshot struct {
	orgID             uuid.UUID
	sessionID         uuid.UUID
	transitionID      uuid.UUID
	lineageID         uuid.UUID
	sourceRevision    int64
	targetEnabled     bool
	epoch             int64
	preparing         bool
	inventoryComplete bool
	activeCopies      bool
	activePasses      bool
	inFlight          bool
	// Captured under the barrier at prepare; nil means no roster was sealed.
	expectedParticipants []uuid.UUID
	participants         []transitionParticipant
}

type transitionParticipant struct {
	deviceID          uuid.UUID
	ackDeviceID       uuid.UUID
	ackOrgID          uuid.UUID
	ackSessionID      uuid.UUID
	ackTransitionID   uuid.UUID
	ackLineageID      uuid.UUID
	ackSourceRevision int64
	ackTargetEnabled  bool
	ackEpoch          int64
	ackVerified       bool
}

func transitionReady(s transitionSnapshot) error {
	if s.orgID == uuid.Nil || s.sessionID == uuid.Nil || s.transitionID == uuid.Nil || s.lineageID == uuid.Nil || s.sourceRevision < 0 ||
		s.epoch <= 0 || !s.preparing || !s.inventoryComplete ||
		s.activeCopies || s.activePasses || s.inFlight {
		return errModeTransitionNotReady
	}
	if s.expectedParticipants == nil || len(s.expectedParticipants) != len(s.participants) {
		return errModeTransitionNotReady
	}
	expected := make(map[uuid.UUID]bool, len(s.expectedParticipants))
	for _, id := range s.expectedParticipants {
		if id == uuid.Nil || expected[id] {
			return errModeTransitionNotReady
		}
		expected[id] = true
	}
	seen := make(map[uuid.UUID]bool, len(s.participants))
	for _, p := range s.participants {
		if !expected[p.deviceID] || seen[p.deviceID] ||
			!p.ackVerified || p.ackDeviceID != p.deviceID || p.ackEpoch != s.epoch || p.ackOrgID != s.orgID ||
			p.ackSessionID != s.sessionID || p.ackTransitionID != s.transitionID ||
			p.ackLineageID != s.lineageID || p.ackSourceRevision != s.sourceRevision || p.ackTargetEnabled != s.targetEnabled {
			return errModeTransitionNotReady
		}
		seen[p.deviceID] = true
	}
	return nil
}
