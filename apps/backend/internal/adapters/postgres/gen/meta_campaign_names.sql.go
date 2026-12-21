// Hand-maintained typed query wrappers; follow sqlc output conventions.
// source: meta_campaign_names of migration 0264

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

const upsertMetaCampaignNames = `INSERT INTO meta_campaign_names (org_id, meta_id, name)
SELECT $1, t.id, t.name FROM unnest($2::text[], $3::text[]) AS t(id, name)
WHERE t.id <> '' AND t.name <> ''
ON CONFLICT (org_id, meta_id) DO UPDATE SET name = EXCLUDED.name, updated_at = now()`

// UpsertMetaCampaignNames remembers id -> name pairs of one organization's
// Meta campaigns in one statement. ids and names are parallel slices.
func (q *Queries) UpsertMetaCampaignNames(ctx context.Context, orgID uuid.UUID, ids, names []string) error {
	if len(ids) == 0 || len(ids) != len(names) {
		return nil
	}
	_, err := q.db.Exec(ctx, upsertMetaCampaignNames, orgID, ids, names)
	return err
}

const listMetaCampaignNames = `SELECT meta_id, name FROM meta_campaign_names
WHERE org_id = $1 AND meta_id = ANY($2::text[])`

// ListMetaCampaignNames returns meta_id -> name for the ids the organization
// has a stored name for.
func (q *Queries) ListMetaCampaignNames(ctx context.Context, orgID uuid.UUID, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.db.Query(ctx, listMetaCampaignNames, orgID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

const listMetaCampaignNamesAged = `SELECT meta_id, name, updated_at FROM meta_campaign_names
WHERE org_id = $1 AND meta_id = ANY($2::text[])`

// MetaCampaignNameAged is a stored campaign name with the time it was last
// confirmed by Meta.
type MetaCampaignNameAged struct {
	Name      string
	UpdatedAt time.Time
}

// ListMetaCampaignNamesAged is ListMetaCampaignNames with each name's
// updated_at, so a caller can tell a stale name from a fresh one.
func (q *Queries) ListMetaCampaignNamesAged(ctx context.Context, orgID uuid.UUID, ids []string) (map[string]MetaCampaignNameAged, error) {
	out := map[string]MetaCampaignNameAged{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.db.Query(ctx, listMetaCampaignNamesAged, orgID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var v MetaCampaignNameAged
		if err := rows.Scan(&id, &v.Name, &v.UpdatedAt); err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}
