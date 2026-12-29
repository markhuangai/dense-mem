-- Both paths use the original verified cursors. Later growth must never
-- silently replace a historical key with the current maximum.
WITH units AS (
 SELECT * FROM jsonb_to_recordset($1::jsonb) u(work_unit text, rows bigint, last_key jsonb)
), imported AS (
 SELECT team_id FROM team_transfer_fences WHERE direction='destination' AND state='active'
), retained(work_unit,team_id,row_key) AS (
    -- Releasing a hold or completing an erasure changes state in place.
    -- New operations may add records. Neither removes historical keys.
    SELECT 'private_memory_legal_holds',team_id,jsonb_build_array(id) FROM private_memory_legal_holds
    UNION ALL SELECT 'private_memory_erasure_operations',team_id,jsonb_build_array(id) FROM private_memory_erasure_operations
    UNION ALL SELECT 'private_memory_erasure_idempotency_keys',o.team_id,jsonb_build_array(k.idempotency_scope_hash)
        FROM private_memory_erasure_idempotency_keys k JOIN private_memory_erasure_operations o ON o.id=k.operation_id
    UNION ALL SELECT 'private_memory_erased_operations',team_id,jsonb_build_array(team_id,owner_profile_id,operation_kind,key_hash)
        FROM private_memory_erased_operations
    UNION ALL SELECT 'private_memory_retention_runs',NULL,jsonb_build_array(id) FROM private_memory_retention_runs
    UNION ALL SELECT CASE reason WHEN 'translated_active_topic' THEN 'translated_topic_markers' ELSE 'retired_definition_markers' END,
        team_id,jsonb_build_array(team_id,shared_space_id,space_generation,anchor_id) FROM historical_topic_marker_dispositions
)
SELECT count(*)=7 AND count(DISTINCT work_unit)=7 AND bool_and((
 work_unit IN ('private_memory_legal_holds','private_memory_erasure_operations',
 'private_memory_erasure_idempotency_keys','private_memory_erased_operations','private_memory_retention_runs',
 'translated_topic_markers','retired_definition_markers')
 AND rows>=0 AND (SELECT CASE WHEN u.work_unit IN ('translated_topic_markers','retired_definition_markers')
    THEN count(*)=u.rows ELSE count(*)>=u.rows END
    AND (u.rows=0 AND u.last_key='[]'::jsonb OR u.rows>0 AND bool_or(r.row_key=u.last_key))
    FROM retained r WHERE r.work_unit=u.work_unit
    AND NOT EXISTS (SELECT FROM imported i WHERE i.team_id=r.team_id))
 ) IS TRUE)
FROM units u;
