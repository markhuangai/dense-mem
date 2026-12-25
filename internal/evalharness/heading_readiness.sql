-- The expensive vector joins are needed only for a positive readiness check.
-- Find committed failures independently, including during initial discovery.
WITH progress AS MATERIALIZED (
 SELECT discovered AND backend IS NULL AS idle, backend, started_at FROM heading_maintenance
), terminal AS (
 SELECT h.reason, h.status, h.checked_at
 FROM remember_headings h CROSS JOIN progress p
 WHERE (h.status='excluded' OR (h.status='failed' AND h.retry_at IS NULL))
 AND EXISTS (SELECT FROM heading_maintenance_items i WHERE i.team_id=h.team_id
   AND i.source_item_id=h.source_item_id AND NOT i.invalid_decision)
 -- The fifth reservation looks exhausted while its owner is still working.
 -- Only the current lease holder can finish this reservation.
 AND NOT (h.reason='worker_interrupted' AND h.checked_at>=p.started_at AND EXISTS (
   SELECT FROM pg_locks WHERE pid=p.backend AND locktype='advisory' AND granted AND objsubid=1
   AND classid=(hashtext('dense-mem.heading.v1')::bigint >> 32)::oid AND objid=hashtext('dense-mem.heading.v1')::oid))
 ORDER BY h.checked_at,h.team_id,h.source_item_id LIMIT 1
)
SELECT CASE WHEN (SELECT idle FROM progress) THEN
 (SELECT count(*) FROM heading_maintenance_items
  WHERE invalid_decision OR needs_repair OR status IN ('pending','failed','excluded'))
 ELSE 1 END,
 COALESCE((SELECT CASE WHEN reason ~ '^[a-z_]{1,64}$' THEN reason ELSE status END FROM terminal),'')
