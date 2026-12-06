package scannerapp

import (
	"github.com/google/uuid"
	"testing"
)

func TestTransitionRequiresEveryVerifiedParticipant(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	org, session, transition, lineage := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	base := transitionSnapshot{orgID: org, sessionID: session, transitionID: transition, lineageID: lineage, sourceRevision: 4, targetEnabled: true, epoch: 7, preparing: true, inventoryComplete: true,
		expectedParticipants: []uuid.UUID{first, second},
		participants: []transitionParticipant{
			{deviceID: first, ackDeviceID: first, ackOrgID: org, ackSessionID: session, ackTransitionID: transition, ackLineageID: lineage, ackSourceRevision: 4, ackTargetEnabled: true, ackEpoch: 7, ackVerified: true},
			{deviceID: second, ackDeviceID: second, ackOrgID: org, ackSessionID: session, ackTransitionID: transition, ackLineageID: lineage, ackSourceRevision: 4, ackTargetEnabled: true, ackEpoch: 7, ackVerified: true},
		}}
	if err := transitionReady(base); err != nil {
		t.Fatalf("ready: %v", err)
	}
	cases := []struct {
		name string
		edit func(*transitionSnapshot)
	}{
		{"legacy inventory unknown", func(s *transitionSnapshot) { s.inventoryComplete = false }},
		{"not preparing", func(s *transitionSnapshot) { s.preparing = false }},
		{"active copy", func(s *transitionSnapshot) { s.activeCopies = true }},
		{"active pass", func(s *transitionSnapshot) { s.activePasses = true }},
		{"in-flight record", func(s *transitionSnapshot) { s.inFlight = true }},
		{"lost participant", func(s *transitionSnapshot) { s.participants[1].ackVerified = false }},
		{"ack from older epoch", func(s *transitionSnapshot) { s.participants[1].ackEpoch = 6 }},
		{"ack from another device", func(s *transitionSnapshot) { s.participants[1].ackDeviceID = first }},
		{"ack from another organization", func(s *transitionSnapshot) { s.participants[1].ackOrgID = uuid.New() }},
		{"ack from another session", func(s *transitionSnapshot) { s.participants[1].ackSessionID = uuid.New() }},
		{"ack from another transition", func(s *transitionSnapshot) { s.participants[1].ackTransitionID = uuid.New() }},
		{"ack from another lineage", func(s *transitionSnapshot) { s.participants[1].ackLineageID = uuid.New() }},
		{"ack from another source revision", func(s *transitionSnapshot) { s.participants[1].ackSourceRevision-- }},
		{"ack for another target", func(s *transitionSnapshot) { s.participants[1].ackTargetEnabled = false }},
		{"missing lineage", func(s *transitionSnapshot) { s.lineageID = uuid.Nil }},
		{"invalid source revision", func(s *transitionSnapshot) { s.sourceRevision = -1 }},
		{"missing transition", func(s *transitionSnapshot) { s.transitionID = uuid.Nil }},
		{"missing organization", func(s *transitionSnapshot) { s.orgID = uuid.Nil }},
		{"missing session", func(s *transitionSnapshot) { s.sessionID = uuid.Nil }},
		{"duplicate participant", func(s *transitionSnapshot) { s.participants[1].deviceID = first }},
		{"missing identity", func(s *transitionSnapshot) { s.participants[1].deviceID = uuid.Nil }},
		{"unsealed roster", func(s *transitionSnapshot) { s.expectedParticipants = nil }},
		{"omitted participant", func(s *transitionSnapshot) { s.participants = s.participants[:1] }},
		{"substituted participant", func(s *transitionSnapshot) { s.participants[1].deviceID = uuid.New() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			s.participants = append([]transitionParticipant(nil), base.participants...)
			tc.edit(&s)
			if transitionReady(s) == nil {
				t.Fatal("ambiguous state must block transition")
			}
		})
	}
}
