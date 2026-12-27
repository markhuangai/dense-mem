-- Lock/rewrite impact: bounded exclusive application fence while writers and DDL are stopped.
-- RLS impact: preserve the reference policies, including forced RLS.
-- Backfill: no copy. The application executor checks the origin and existing history.
-- Backward compatibility: v3 authority is required after this transaction.
-- Rollback: restore the verified offline backup before reopening writes. Repair forward afterwards.

-- The v3 installer verifies the complete catalog, Goose prefix and
-- origin-specific authority while holding the application fence. Keep the
-- independent #279 approval and dependency gates in this transaction.
-- +goose Up
-- +goose StatementBegin

SELECT set_config('app.tx_mode', 'migration', true);
SELECT set_config('app.current_team_id', '', true);
SELECT set_config('app.current_profile_id', '', true);
SET LOCAL lock_timeout = '1s';
SET LOCAL statement_timeout = '30s';
SET LOCAL quote_all_identifiers = off;

LOCK TABLE public.v2_compatibility_markers,
           public.v2_migration_operator_actions,
           public.v2_migration_gate_results,
           public.v2_migration_exclusions,
           public.v2_migration_errors,
           public.v2_migration_checkpoints,
           public.v2_migration_source_maps,
           public.v2_migration_corpus_items,
           public.v2_migration_runs
    IN ACCESS EXCLUSIVE MODE;

DO $$
DECLARE
    retired_tables CONSTANT text[] := ARRAY[
        'v2_migration_runs',
        'v2_migration_corpus_items',
        'v2_migration_source_maps',
        'v2_migration_checkpoints',
        'v2_migration_errors',
        'v2_migration_exclusions',
        'v2_migration_gate_results',
        'v2_migration_operator_actions'
    ];
    detached_constraints CONSTANT text[] := ARRAY[
        'knowledge_ingests_migration_run_id_fkey',
        'v2_compatibility_markers_run_id_fkey',
        'v2_migration_corpus_items_team_id_fkey',
        'v2_migration_corpus_items_team_id_owner_profile_id_fkey',
        'v2_migration_corpus_items_team_id_ingest_id_fkey',
        'v2_migration_corpus_items_team_id_placement_item_id_fkey'
    ];
    table_count bigint;
    origin text;
    marker_version text;
    marker_status text;
    retirement_run_id uuid;
    retirement_state text;
    retirement_preflight_approved boolean;
    retirement_backup_reference text;
    retirement_preflight_checks jsonb;
    retirement_operator_metadata jsonb;
    detached_release_evidence_ref text;
    current_main_evidence_ref text;
    backup_restore_evidence_ref text;
    coordinated_stop_evidence_ref text;
    catalog_preflight_evidence_ref text;
    expected_count bigint;
    current_count bigint;
    table_name text;
    unexpected text;
BEGIN
    SELECT count(*)
      INTO table_count
      FROM pg_class AS table_row
      JOIN pg_namespace AS namespace_row ON namespace_row.oid = table_row.relnamespace
     WHERE namespace_row.nspname = 'public'
       AND table_row.relname = ANY(retired_tables)
       AND table_row.relkind = 'r';
    IF table_count <> cardinality(retired_tables) THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: expected % regular tables, found %',
            cardinality(retired_tables), table_count;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM pg_attribute AS attribute_row
          JOIN pg_class AS table_row ON table_row.oid = attribute_row.attrelid
          JOIN pg_namespace AS namespace_row ON namespace_row.oid = table_row.relnamespace
         WHERE namespace_row.nspname = 'public'
           AND table_row.relname = 'knowledge_ingests'
           AND table_row.relkind = 'r'
           AND attribute_row.attname = 'migration_run_id'
           AND attribute_row.attnum > 0
           AND NOT attribute_row.attisdropped
    ) THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: knowledge_ingests.migration_run_id is still present';
    END IF;
    IF to_regclass('public.knowledge_ingests_migration_run_idx') IS NOT NULL THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: knowledge ingest lineage index is still present';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM pg_constraint
         WHERE conname = ANY(detached_constraints)
    ) THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: detached foreign-key constraints remain';
    END IF;


    PERFORM set_config('app.tx_mode', 'system', true);
    SELECT marker_kind, version, status
      INTO origin, marker_version, marker_status
      FROM public.v2_compatibility_markers WHERE marker_kind IN ('v3_fresh', 'v3_upgrade');
    IF NOT FOUND OR marker_version IS DISTINCT FROM 'dense-mem.v3.entry.v1'
       OR marker_status IS DISTINCT FROM 'compatible'
       OR NOT EXISTS (SELECT FROM public.goose_db_version WHERE version_id=20261226010001 AND is_applied)
       OR (origin='v3_upgrade' AND (
           NOT EXISTS (SELECT FROM public.goose_db_version WHERE version_id=20260913010001 AND is_applied)
           OR NOT EXISTS (SELECT FROM public.goose_db_version WHERE version_id=20260913020001 AND is_applied)
           OR NOT EXISTS (SELECT FROM public.v2_compatibility_markers WHERE marker_kind='v2_cutover'
                          AND version='dense-mem.v2.6.1.cutover.v1' AND status='compatible')))
    THEN
        RAISE EXCEPTION 'migration-control retirement blocked: v3 authority and its prerequisites are required';
    END IF;
    SELECT run_row.run_id,
           run_row.state,
           run_row.preflight_approved,
           run_row.backup_reference,
           run_row.preflight_checks
      INTO retirement_run_id,
           retirement_state,
           retirement_preflight_approved,
           retirement_backup_reference,
           retirement_preflight_checks
      FROM public.v2_migration_runs AS run_row
     ORDER BY run_row.updated_at DESC, run_row.run_id DESC
     LIMIT 1;
    IF NOT FOUND
       OR retirement_state NOT IN ('ready_to_cutover', 'cut_over')
       OR retirement_preflight_approved IS DISTINCT FROM true
       OR btrim(retirement_backup_reference) = ''
       OR (retirement_preflight_checks @> $preflight$
           {
             "detached_release_deployed": true,
             "current_main_rehearsal": true,
             "backup_restore_rehearsal": true,
             "coordinated_stop": true,
             "catalog_preflight": true
           }
           $preflight$::jsonb) IS NOT TRUE
    THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: latest migration run lacks approved detached-release retirement preflight';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM (VALUES
              ('detached_release_deployed'),
              ('current_main_rehearsal'),
              ('backup_restore_rehearsal'),
              ('coordinated_stop'),
              ('catalog_preflight')
          ) AS required_gate(gate_name)
         WHERE NOT EXISTS (
             SELECT 1
               FROM public.v2_migration_gate_results AS gate_row
              WHERE gate_row.run_id = retirement_run_id
                AND gate_row.gate_name = required_gate.gate_name
                AND gate_row.outcome = 'pass'
                AND btrim(gate_row.evidence_ref) <> ''
                AND btrim(gate_row.evidence_hash) <> ''
         )
    ) THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: required operational gate evidence is incomplete';
    END IF;

    SELECT max(gate_row.evidence_ref) FILTER (WHERE gate_row.gate_name = 'detached_release_deployed'),
           max(gate_row.evidence_ref) FILTER (WHERE gate_row.gate_name = 'current_main_rehearsal'),
           max(gate_row.evidence_ref) FILTER (WHERE gate_row.gate_name = 'backup_restore_rehearsal'),
           max(gate_row.evidence_ref) FILTER (WHERE gate_row.gate_name = 'coordinated_stop'),
           max(gate_row.evidence_ref) FILTER (WHERE gate_row.gate_name = 'catalog_preflight')
      INTO detached_release_evidence_ref,
           current_main_evidence_ref,
           backup_restore_evidence_ref,
           coordinated_stop_evidence_ref,
           catalog_preflight_evidence_ref
      FROM public.v2_migration_gate_results AS gate_row
     WHERE gate_row.run_id = retirement_run_id
       AND gate_row.outcome = 'pass';

    SELECT action_row.metadata
      INTO retirement_operator_metadata
      FROM public.v2_migration_operator_actions AS action_row
     WHERE action_row.run_id = retirement_run_id
       AND action_row.action = 'retire_migration_control'
       AND btrim(action_row.actor) <> ''
       AND btrim(action_row.reason) <> ''
     ORDER BY action_row.created_at DESC, action_row.action_id DESC
     LIMIT 1;
    IF NOT FOUND
       OR jsonb_typeof(retirement_operator_metadata) IS DISTINCT FROM 'object'
       OR NULLIF(btrim(retirement_operator_metadata->>'approved_commit'), '') IS NULL
       OR btrim(retirement_operator_metadata->>'detached_release_receipt') IS DISTINCT FROM btrim(detached_release_evidence_ref)
       OR btrim(retirement_operator_metadata->>'current_main_rehearsal') IS DISTINCT FROM btrim(current_main_evidence_ref)
       OR btrim(retirement_operator_metadata->>'backup_restore_rehearsal') IS DISTINCT FROM btrim(backup_restore_evidence_ref)
       OR btrim(retirement_operator_metadata->>'coordinated_stop') IS DISTINCT FROM btrim(coordinated_stop_evidence_ref)
       OR btrim(retirement_operator_metadata->>'node_fence') IS DISTINCT FROM btrim(coordinated_stop_evidence_ref)
       OR btrim(retirement_operator_metadata->>'catalog_preflight') IS DISTINCT FROM btrim(catalog_preflight_evidence_ref)
    THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: explicit operator authorization is incomplete or not bound to gate evidence';
    END IF;

    IF jsonb_typeof(retirement_preflight_checks->'row_counts') IS DISTINCT FROM 'object'
       OR (
           SELECT count(*)
             FROM jsonb_object_keys(retirement_preflight_checks->'row_counts')
       ) <> cardinality(retired_tables)
       OR EXISTS (
           SELECT 1
             FROM unnest(retired_tables) AS required_table(table_name)
            WHERE (retirement_preflight_checks->'row_counts'->required_table.table_name) IS NULL
               OR (retirement_preflight_checks->'row_counts'->>required_table.table_name) !~ '^[0-9]+$'
       )
    THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: approved row-count snapshot is incomplete';
    END IF;

    FOREACH table_name IN ARRAY retired_tables LOOP
        expected_count := (retirement_preflight_checks->'row_counts'->>table_name)::bigint;
        EXECUTE format('SELECT count(*) FROM public.%I', table_name) INTO current_count;
        IF current_count IS DISTINCT FROM expected_count THEN
            RAISE EXCEPTION
                'migration-control retirement blocked: approved row-count snapshot differs for % (expected %, found %)',
                table_name, expected_count, current_count;
        END IF;
    END LOOP;
    PERFORM set_config('app.tx_mode', 'migration', true);

    SELECT string_agg(
               format('constraint %I on %I.%I references %I.%I',
                      constraint_row.conname,
                      source_namespace.nspname,
                      source_table.relname,
                      target_namespace.nspname,
                      target_table.relname),
               '; ' ORDER BY constraint_row.conname
           )
      INTO unexpected
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS source_table ON source_table.oid = constraint_row.conrelid
      JOIN pg_namespace AS source_namespace ON source_namespace.oid = source_table.relnamespace
      JOIN pg_class AS target_table ON target_table.oid = constraint_row.confrelid
      JOIN pg_namespace AS target_namespace ON target_namespace.oid = target_table.relnamespace
     WHERE constraint_row.contype = 'f'
       AND source_namespace.nspname = 'public'
       AND target_namespace.nspname = 'public'
       AND ((source_table.relname = ANY(retired_tables)) <> (target_table.relname = ANY(retired_tables)));
    IF unexpected IS NOT NULL THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: unexpected cross-boundary foreign keys: %',
            unexpected;
    END IF;

    -- A table drop also removes indexes, constraints, policies, sequences,
    -- defaults, composite types, rules, and triggers owned by that table. Any
    -- other catalog dependency is an external object and must stop the drop.
    SELECT string_agg(dependency_result.description, '; ' ORDER BY dependency_result.description)
      INTO unexpected
      FROM (
          SELECT pg_describe_object(dependency_row.classid,
                                    dependency_row.objid,
                                    dependency_row.objsubid) AS description
            FROM pg_depend AS dependency_row
            JOIN pg_class AS target_table
              ON target_table.oid = dependency_row.refobjid
             AND target_table.relnamespace = 'public'::regnamespace
             AND target_table.relname = ANY(retired_tables)
           WHERE dependency_row.refclassid = 'pg_class'::regclass
             AND dependency_row.deptype <> 'i'
             AND NOT (
                 dependency_row.classid = 'pg_class'::regclass
                 AND (
                     EXISTS (
                         SELECT 1
                           FROM pg_index AS owned_index
                          WHERE owned_index.indexrelid = dependency_row.objid
                            AND owned_index.indrelid = target_table.oid
                     )
                     OR EXISTS (
                         SELECT 1
                           FROM pg_class AS sequence_row
                          WHERE sequence_row.oid = dependency_row.objid
                            AND sequence_row.relkind = 'S'
                            AND dependency_row.deptype = 'a'
                     )
                 )
             )
             AND NOT (
                 dependency_row.classid = 'pg_constraint'::regclass
                 AND EXISTS (
                 SELECT 1
                       FROM pg_constraint AS owned_constraint
                      WHERE owned_constraint.oid = dependency_row.objid
                        AND EXISTS (
                            SELECT 1
                              FROM pg_class AS owning_table
                             WHERE owning_table.oid = owned_constraint.conrelid
                               AND owning_table.relnamespace = 'public'::regnamespace
                               AND owning_table.relname = ANY(retired_tables)
                        )
             )
             )
             AND NOT (
                 dependency_row.classid = 'pg_policy'::regclass
                 AND EXISTS (
                     SELECT 1
                       FROM pg_policy AS owned_policy
                      WHERE owned_policy.oid = dependency_row.objid
                        AND owned_policy.polrelid = target_table.oid
                 )
             )
             AND NOT (
                 dependency_row.classid = 'pg_attrdef'::regclass
                 AND EXISTS (
                     SELECT 1
                       FROM pg_attrdef AS owned_default
                      WHERE owned_default.oid = dependency_row.objid
                        AND owned_default.adrelid = target_table.oid
                 )
             )
             AND NOT (
                 dependency_row.classid = 'pg_type'::regclass
                 AND EXISTS (
                     SELECT 1
                       FROM pg_type AS owned_type
                      WHERE owned_type.oid = dependency_row.objid
                        AND owned_type.typrelid = target_table.oid
                 )
             )
             AND NOT (
                 dependency_row.classid = 'pg_rewrite'::regclass
                 AND EXISTS (
                     SELECT 1
                       FROM pg_rewrite AS owned_rule
                      WHERE owned_rule.oid = dependency_row.objid
                        AND owned_rule.ev_class = target_table.oid
                 )
             )
             AND NOT (
                 dependency_row.classid = 'pg_trigger'::regclass
                 AND EXISTS (
                     SELECT 1
                       FROM pg_trigger AS owned_trigger
                      WHERE owned_trigger.oid = dependency_row.objid
                        AND owned_trigger.tgrelid = target_table.oid
                 )
             )
      ) AS dependency_result;
    IF unexpected IS NOT NULL THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: unexpected dependency on retired tables: %',
            unexpected;
    END IF;

    -- Catalog dependency tracking does not see dynamic SQL in definitions.
    -- Scan retained definitions as a second, bounded guard before mutation.
    SELECT string_agg(reference_name, '; ' ORDER BY reference_name)
      INTO unexpected
      FROM (
          SELECT format('view %I.%I', view_row.schemaname, view_row.viewname) AS reference_name
            FROM pg_views AS view_row
           WHERE view_row.schemaname NOT IN ('pg_catalog', 'information_schema')
             AND view_row.viewname <> ALL(retired_tables)
             AND view_row.definition ~* '(v2_migration_(runs|corpus_items|source_maps|checkpoints|errors|exclusions|gate_results|operator_actions)([^a-z_]|$)|migration_run_id([^a-z_]|$))'
          UNION ALL
          SELECT format('function %s', routine.oid::regprocedure) AS reference_name
            FROM pg_proc AS routine
            JOIN pg_namespace AS routine_namespace ON routine_namespace.oid = routine.pronamespace
            JOIN pg_language AS routine_language ON routine_language.oid = routine.prolang
           WHERE routine_namespace.nspname NOT IN ('pg_catalog', 'information_schema')
             AND routine.prokind IN ('f', 'p', 'w')
             AND routine_language.lanname IN ('sql', 'plpgsql')
             AND pg_get_functiondef(routine.oid) ~* '(v2_migration_(runs|corpus_items|source_maps|checkpoints|errors|exclusions|gate_results|operator_actions)([^a-z_]|$)|migration_run_id([^a-z_]|$))'
          UNION ALL
          SELECT format('trigger %I on %I.%I', trigger_row.tgname, trigger_namespace.nspname, trigger_table.relname) AS reference_name
            FROM pg_trigger AS trigger_row
            JOIN pg_class AS trigger_table ON trigger_table.oid = trigger_row.tgrelid
            JOIN pg_namespace AS trigger_namespace ON trigger_namespace.oid = trigger_table.relnamespace
           WHERE NOT trigger_row.tgisinternal
             AND trigger_namespace.nspname NOT IN ('pg_catalog', 'information_schema')
             AND trigger_table.relname <> ALL(retired_tables)
             AND pg_get_triggerdef(trigger_row.oid) ~* '(v2_migration_(runs|corpus_items|source_maps|checkpoints|errors|exclusions|gate_results|operator_actions)([^a-z_]|$)|migration_run_id([^a-z_]|$))'
          UNION ALL
          SELECT format('policy %I on %I.%I', policy_row.policyname, policy_row.schemaname, policy_row.tablename) AS reference_name
            FROM pg_policies AS policy_row
           WHERE policy_row.schemaname NOT IN ('pg_catalog', 'information_schema')
             AND policy_row.tablename <> ALL(retired_tables)
             AND (coalesce(policy_row.qual, '') ~* '(v2_migration_(runs|corpus_items|source_maps|checkpoints|errors|exclusions|gate_results|operator_actions)([^a-z_]|$)|migration_run_id([^a-z_]|$))'
               OR coalesce(policy_row.with_check, '') ~* '(v2_migration_(runs|corpus_items|source_maps|checkpoints|errors|exclusions|gate_results|operator_actions)([^a-z_]|$)|migration_run_id([^a-z_]|$))')
          UNION ALL
          SELECT format('index %I on %I.%I', index_row.indexname, index_row.schemaname, index_row.tablename) AS reference_name
            FROM pg_indexes AS index_row
           WHERE index_row.schemaname NOT IN ('pg_catalog', 'information_schema')
             AND index_row.tablename <> ALL(retired_tables)
             AND index_row.indexdef ~* '(v2_migration_(runs|corpus_items|source_maps|checkpoints|errors|exclusions|gate_results|operator_actions)([^a-z_]|$)|migration_run_id([^a-z_]|$))'
      ) AS definition_rows;
    IF unexpected IS NOT NULL THEN
        RAISE EXCEPTION
            'migration-control retirement blocked: unexpected retained definition references: %',
            unexpected;
    END IF;

END
$$;

DROP TABLE public.v2_migration_operator_actions RESTRICT;
DROP TABLE public.v2_migration_gate_results RESTRICT;
DROP TABLE public.v2_migration_exclusions RESTRICT;
DROP TABLE public.v2_migration_errors RESTRICT;
DROP TABLE public.v2_migration_checkpoints RESTRICT;
DROP TABLE public.v2_migration_source_maps RESTRICT;
DROP TABLE public.v2_migration_corpus_items RESTRICT;
DROP TABLE public.v2_migration_runs RESTRICT;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DO $$
BEGIN
    RAISE EXCEPTION
        '20261226010000 is irreversible: restore the verified pre-retirement backup and schema or use a new ordered recovery migration; do not recreate empty migration-control tables';
END
$$;

-- +goose StatementEnd
