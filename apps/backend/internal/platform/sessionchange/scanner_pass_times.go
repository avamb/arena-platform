package sessionchange

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// The caller holds the session lock. NOWAIT prevents a deadlock with a pass
// editor that already owns the pass and is about to lock the session.
// A single-date pass keeps its custom lead and tail. For a shared pass shift
// only the boundaries that moved, preserving all the other dates. Never
// silently reactivate a closed pass or a device in its upload grace period.
func moveScannerWindows(ctx context.Context, tx DB, session uuid.UUID, oldStart time.Time) error {
	_, err := tx.Exec(ctx, `
 WITH locked AS MATERIALIZED (
   SELECT p.id,p.valid_from,p.valid_until
   FROM scanner_passes p JOIN scanner_pass_sessions link ON link.pass_id=p.id
   WHERE link.session_id=$1 AND p.kind='standard' AND p.revoked_at IS NULL
     AND p.valid_until > now()
   ORDER BY p.id FOR NO KEY UPDATE OF p NOWAIT
 ), bounds AS (
   SELECT l.id,
     min(s.start_at) AS new_first, max(s.start_at) AS new_last,
     min(CASE WHEN s.id=$1 THEN $2::timestamptz ELSE s.start_at END) AS old_first,
     max(CASE WHEN s.id=$1 THEN $2::timestamptz ELSE s.start_at END) AS old_last
   FROM locked l JOIN scanner_pass_sessions ps ON ps.pass_id=l.id
   JOIN sessions s ON s.id=ps.session_id AND s.deleted_at IS NULL
   GROUP BY l.id
 )
 UPDATE scanner_passes p SET valid_from=p.valid_from+(b.new_first-b.old_first),
   valid_until=p.valid_until+(b.new_last-b.old_last)
 FROM bounds b WHERE p.id=b.id AND (b.new_first<>b.old_first OR b.new_last<>b.old_last)
 AND p.valid_until+(b.new_last-b.old_last)>p.valid_from+(b.new_first-b.old_first)`, session, oldStart)
	if err != nil {
		return fmt.Errorf("sessionchange: reschedule scanner passes: %w", err)
	}
	return nil
}
