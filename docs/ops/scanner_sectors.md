# Scanner sector scope deployment

Migration 0237 locks ticket and seat inventory writes while it backfills
verified seat provenance. It fails immediately if either table is busy.
Rehearse on a production-sized staging copy, measure lock duration, and arrange
a maintenance window sized to the result before applying it in production.
On the local test database, the backfill statement alone took 9.44 seconds
for 60,000 tickets; this excludes lock acquisition and the rest of the
migration and must not be used as a production estimate. A 60,000-ticket
sector count took 261 ms median on that host (category control: 16 ms).
Tickets whose non-null seat key already has no matching inventory row when the
migration runs have no verified provenance and are excluded from sector scope.
Their GA status cannot safely be recovered from a key prefix; reconcile those
tickets against authoritative inventory before enabling sector passes.

Sector scope creation and replacement is disabled unless every API instance has
`SCANNER_SECTORS_ENABLED=true`. Existing sector scopes continue to work when
the flag is disabled. Deploy the new migration and API to every instance first;
only then enable the flag on all instances. Older API versions interpret sector
passes as unrestricted and must not run while sector passes are usable.

Before rolling back any API instance, disable the flag on every instance and
revoke every pass with a sector scope, including its devices, in one transaction.
Verify no non-revoked sector pass or device remains before starting an older
binary. Do not rely on the migration rollback for this step: it may happen after
an older binary has started. The migration's Down additionally revokes those
passes and devices before removing sector metadata.

```sql
BEGIN;
UPDATE scanner_passes SET revoked_at = COALESCE(revoked_at, now())
WHERE id IN (SELECT pass_id FROM scanner_pass_sessions WHERE sector_plan_version_id IS NOT NULL);
UPDATE scanner_devices SET revoked_at = COALESCE(revoked_at, now()),
  revoke_reason = COALESCE(revoke_reason, 'sector_scope_rollback')
WHERE pass_id IN (SELECT pass_id FROM scanner_pass_sessions WHERE sector_plan_version_id IS NOT NULL);
DELETE FROM scanner_pass_sessions WHERE sector_plan_version_id IS NOT NULL;
COMMIT;
```
