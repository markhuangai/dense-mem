WITH scope AS (
    SELECT $1::uuid AS team_id,$2::uuid AS owner_id,$3::uuid AS space_id,$4::bigint AS generation,$5::uuid AS credential_id
), attempts AS (
    SELECT jsonb_build_object('team_id',b.team_id,'space_id',b.shared_space_id,'generation',b.space_generation,
        'window_id',a.window_id,'operation_key',COALESCE(eq.operation_key,'maintenance:'||b.batch_id::text),
        'assessment_id',a.assessment_id,'number',a.attempt,'admitted_at',a.admitted_at,
        'reconciled_at',a.reconciled_at,'terminal',a.reconciled_at IS NOT NULL AND (
            r.operation_key IS NOT NULL OR eq.operation_key IS NOT NULL OR (b.status IN ('completed','lost') AND b.failure_code<>'')
            OR (b.batch_kind='consolidation' AND b.status='completed' AND cardinality(a.participants)>0
               AND NOT EXISTS (SELECT FROM unnest(a.participants) participant WHERE NOT EXISTS (
                 SELECT FROM topic_consolidation_assessments c WHERE (c.team_id,c.shared_space_id,c.space_generation)=(b.team_id,b.shared_space_id,b.space_generation)
                  AND c.left_topic_id::text||':'||c.right_topic_id::text=participant AND c.completed_at>=b.created_at)
                 -- A merge can supersede another already assessed pair in the same batch.
                 -- Require the overlapping pair, its assessment and a committed retirement.
                 AND NOT EXISTS (
                   SELECT FROM topic_maintenance_attempts sibling
                   CROSS JOIN LATERAL unnest(sibling.participants) pair
                   JOIN topic_consolidation_assessments c ON c.left_topic_id::text||':'||c.right_topic_id::text=pair
                   JOIN topic_publications p ON (p.team_id,p.shared_space_id,p.space_generation)=(c.team_id,c.shared_space_id,c.space_generation)
                   JOIN topic_record_revisions rev ON (rev.team_id,rev.shared_space_id,rev.space_generation,rev.publication_id)=(p.team_id,p.shared_space_id,p.space_generation,p.publication_id)
                   WHERE sibling.batch_id=b.batch_id AND pair<>participant
                     AND (c.team_id,c.shared_space_id,c.space_generation)=(b.team_id,b.shared_space_id,b.space_generation)
                     AND string_to_array(pair,':') && string_to_array(participant,':')
                     AND c.completed_at BETWEEN b.created_at AND b.completed_at
                     AND p.created_at BETWEEN b.created_at AND b.completed_at
                     AND p.origin='automatic' AND p.operation_key LIKE 'consolidation:%'
                     AND rev.kind='topic' AND rev.retired AND rev.record_id IN (c.left_topic_id,c.right_topic_id)
                     AND NOT EXISTS (SELECT FROM topic_maintenance_work w WHERE w.batch_id=b.batch_id
                        AND w.topic_id::text||':'||w.peer_id::text=participant))))
            OR (b.status='completed' AND cardinality(a.participants)>0 AND split_part(a.call_kind,':',1) IN ('generation','decision') AND (
              (b.batch_kind='assignment' AND NOT EXISTS (SELECT FROM unnest(a.participants) participant WHERE NOT EXISTS (
                SELECT FROM topic_assignment_outcomes o WHERE (o.team_id,o.shared_space_id,o.space_generation)=(b.team_id,b.shared_space_id,b.space_generation)
                  AND o.operation_id=b.batch_id AND o.evidence_id::text=participant)))
              OR (b.batch_kind='community' AND NOT EXISTS (SELECT FROM unnest(a.participants) participant WHERE NOT EXISTS (
                SELECT FROM community_placement_outcomes o WHERE (o.team_id,o.shared_space_id,o.space_generation)=(b.team_id,b.shared_space_id,b.space_generation)
                  AND o.operation_id=b.batch_id AND o.topic_id::text=participant)))))),
        'usage_available',COALESCE(a.reported_input,0)>0 OR COALESCE(a.reported_output,0)>0 OR COALESCE(a.reported_total,0)>0,
        'input_tokens',COALESCE(a.reported_input,0),'output_tokens',COALESCE(a.reported_output,0),
        'total_tokens',COALESCE(a.reported_total,0),
        'outcome',COALESCE(NULLIF(r.body->'result'->>'failure_code',''),NULLIF(eq.body->'result'->>'failure_code',''),NULLIF(b.failure_code,''),b.status)) AS receipt
    FROM topic_maintenance_attempts a JOIN topic_maintenance_batches b ON b.batch_id=a.batch_id
    JOIN scope s ON s.team_id=b.team_id AND s.space_id=b.shared_space_id AND s.generation=b.space_generation
    LEFT JOIN historical_organization_assessments r ON r.team_id=b.team_id AND r.shared_space_id=b.shared_space_id
        AND r.space_generation=b.space_generation AND r.operation_key='maintenance:'||b.batch_id::text
        AND r.assessment_id=a.assessment_id
    LEFT JOIN LATERAL (
        SELECT e.operation_key,e.body FROM evidence_equivalence_outcomes e
        WHERE e.team_id=b.team_id AND e.shared_space_id=b.shared_space_id
          AND e.space_generation=b.space_generation
          -- Older receipts identify the operation by assessment and scoped key.
          AND ((coalesce(cardinality(a.participants),0)=0 AND e.assessment_id=a.assessment_id) OR (
             b.batch_kind='equivalence' AND b.status='completed' AND split_part(a.call_kind,':',1) IN ('screen','verify') AND cardinality(a.participants)>0
             AND e.operation_key='equivalence:'||b.batch_id::text||':'||a.participants[1]
             AND NOT EXISTS (SELECT FROM unnest(a.participants) participant WHERE NOT EXISTS (
               SELECT FROM evidence_equivalence_outcomes o WHERE (o.team_id,o.shared_space_id,o.space_generation)=(b.team_id,b.shared_space_id,b.space_generation)
                 AND o.operation_key='equivalence:'||b.batch_id::text||':'||participant))))
          AND e.operation_key LIKE 'equivalence:'||b.batch_id::text||':%'
        ORDER BY e.operation_key LIMIT 1
    ) eq ON true
)
SELECT jsonb_build_object(
    'active_batches',(SELECT count(*) FROM topic_maintenance_batches b WHERE b.status='running'),
    'active_preparations',(SELECT count(*) FROM topic_maintenance_teams t WHERE t.lease_until>clock_timestamp()),
    'unreconciled_attempts',(SELECT count(*) FROM topic_maintenance_attempts a WHERE a.reconciled_at IS NULL),
    'budget_deferred',(SELECT count(*) FROM topic_maintenance_sources x WHERE x.eligible AND x.status='budget_deferred'),
    'foreign_work',(SELECT count(*) FROM topic_maintenance_batches b WHERE b.team_id<>s.team_id AND b.status='running'),
    'provider_attempts',COALESCE((SELECT jsonb_agg(receipt ORDER BY receipt->>'operation_key',receipt->>'assessment_id',receipt->>'number') FROM attempts),'[]'::jsonb)
)
FROM scope AS s
