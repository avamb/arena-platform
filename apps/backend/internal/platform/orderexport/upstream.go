package orderexport

import (
	"context"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// UpstreamCategory contains sold places without an arena reservation.
type UpstreamCategory struct {
	Name  string
	Count int64
}

// QueryUpstreamSales reuses the inventory counters of the session summary.
// The caller resolves the session within the organization before exporting.
func QueryUpstreamSales(ctx context.Context, q *gen.Queries, sessionID uuid.UUID) ([]UpstreamCategory, int64, error) {
	places, err := q.ListSessionSummaryPlaces(ctx, []uuid.UUID{sessionID})
	if err != nil {
		return nil, 0, err
	}
	counts, total := upstreamCounts(places)
	if total == 0 {
		return nil, 0, nil
	}
	// Sold places can still reference an archived category, whose name
	// belongs in the report.
	tiers, err := q.DB().Query(ctx, `
		SELECT id, name
		FROM ticket_tiers
		WHERE session_id = $1
		ORDER BY sort_order, id
	`, sessionID)
	if err != nil {
		return nil, 0, err
	}
	defer tiers.Close()
	categories := make([]UpstreamCategory, 0, len(counts))
	for tiers.Next() {
		var id uuid.UUID
		var name string
		if err := tiers.Scan(&id, &name); err != nil {
			return nil, 0, err
		}
		if count := counts[id]; count > 0 {
			categories = append(categories, UpstreamCategory{Name: name, Count: count})
			delete(counts, id)
		}
	}
	if err := tiers.Err(); err != nil {
		return nil, 0, err
	}
	// Seats without a category still count toward the session total.
	var uncategorized int64
	for _, count := range counts {
		uncategorized += count
	}
	if uncategorized > 0 {
		categories = append(categories, UpstreamCategory{Count: uncategorized})
	}
	return categories, total, nil
}

func upstreamCounts(places []gen.SessionSummaryPlacesRow) (map[uuid.UUID]int64, int64) {
	counts := make(map[uuid.UUID]int64)
	var total int64
	for _, p := range places {
		if p.SoldUpstream == 0 {
			continue
		}
		var tierID uuid.UUID
		if p.TierID != nil {
			tierID = *p.TierID
		}
		counts[tierID] += p.SoldUpstream
		total += p.SoldUpstream
	}
	return counts, total
}
