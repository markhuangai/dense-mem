WITH progress AS MATERIALIZED (SELECT discovered AND backend IS NULL AS idle FROM heading_maintenance)
SELECT count(*) FILTER(WHERE invalid_decision OR needs_repair OR status IN ('pending','failed'))
 + CASE WHEN (SELECT idle FROM progress) THEN 0 ELSE 1 END,
 count(*) FILTER(WHERE status='excluded' OR (status='failed' AND retry_at IS NULL))
 FROM heading_maintenance_items WHERE (SELECT idle FROM progress)
