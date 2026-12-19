package orderexport

import (
	"maps"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestUpstreamCountsByCategory(t *testing.T) {
	first, second, platformOnly := uuid.New(), uuid.New(), uuid.New()
	rows := []gen.SessionSummaryPlacesRow{
		{TierID: &first, Kind: "seat", Sold: 7, SoldUpstream: 6},
		{TierID: &first, Kind: "ga_unit", Sold: 3, SoldUpstream: 3},
		{TierID: &second, Kind: "seat", Sold: 3, SoldUpstream: 2},
		{TierID: &platformOnly, Kind: "ga_unit", Sold: 2},
		{Kind: "seat", Available: 1, Sold: 1, SoldUpstream: 1},
	}
	want := map[uuid.UUID]int64{first: 9, second: 2, uuid.Nil: 1}
	got, total := upstreamCounts(rows)
	if !maps.Equal(got, want) || total != 12 {
		t.Fatalf("counts = %v, total = %d, want %v and 12", got, total, want)
	}
	if counts, total := upstreamCounts(rows[3:4]); len(counts) != 0 || total != 0 {
		t.Fatalf("platform-only sales: counts = %v, total = %d", counts, total)
	}
}
