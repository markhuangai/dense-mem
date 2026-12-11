CREATE OR REPLACE FUNCTION public.dense_mem_create_operation_log_partition(p_parent regclass, p_day date)
RETURNS void LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $body$
DECLARE
    part text := CASE WHEN p_day IS NULL THEN 'operation_logs_pdefault'
                      ELSE 'operation_logs_p' || to_char(p_day, 'YYYYMMDD') END;
    bounds text := 'DEFAULT';
BEGIN
    IF (p_parent IS DISTINCT FROM 'public.operation_logs'::regclass
        AND p_parent IS DISTINCT FROM to_regclass('public.operation_logs_partitioned_new'))
        OR (p_day IS NOT NULL AND part !~ '^operation_logs_p[0-9]{8}$') THEN
        RAISE EXCEPTION 'invalid operation log partition';
    END IF;
    IF p_day IS NOT NULL THEN
        bounds := format('FOR VALUES FROM (%L) TO (%L)', p_day::timestamp AT TIME ZONE 'UTC',
            (p_day + 1)::timestamp AT TIME ZONE 'UTC');
    END IF;
    EXECUTE format('CREATE TABLE public.%I PARTITION OF %s %s', part, p_parent, bounds);
    EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', part);
    EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', part);
    EXECUTE format('CREATE POLICY operation_logs_system_access ON public.%I
        USING (current_setting(''app.tx_mode'', true) = ''system'')
        WITH CHECK (current_setting(''app.tx_mode'', true) = ''system'')', part);
END
$body$;

REVOKE ALL ON FUNCTION public.dense_mem_create_operation_log_partition(regclass, date) FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.dense_mem_measure_operation_log_storage()
RETURNS TABLE (total_bytes bigint, active_day_bytes bigint, default_bytes bigint, default_nonempty boolean)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $body$
    SELECT COALESCE(sum(bytes), 0)::bigint,
        COALESCE(sum(bytes) FILTER (WHERE relname = 'operation_logs_p' || to_char(statement_timestamp() AT TIME ZONE 'UTC', 'YYYYMMDD')), 0)::bigint,
        COALESCE(sum(bytes) FILTER (WHERE relname = 'operation_logs_pdefault'), 0)::bigint,
        EXISTS (SELECT FROM public.operation_logs_pdefault)
    FROM (
        SELECT c.relname, pg_total_relation_size(c.oid) AS bytes
        FROM pg_inherits i JOIN pg_class c ON i.inhrelid = c.oid
        WHERE i.inhparent = 'public.operation_logs'::regclass
    ) AS partitions
    HAVING current_setting('app.tx_mode', true) = 'system';
$body$;

REVOKE ALL ON FUNCTION public.dense_mem_measure_operation_log_storage() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.dense_mem_maintain_operation_log_partitions(
    p_retention_days integer, p_max_bytes bigint, p_precreate_days integer DEFAULT 7, p_lock_timeout_ms integer DEFAULT 2000
)
RETURNS TABLE (
    lock_acquired boolean, created_partitions integer, dropped_expired_partitions integer,
    dropped_budget_partitions integer, pruned_default_rows bigint, pruned_boundary_rows bigint,
    reclaimed_bytes bigint, total_bytes bigint, active_day_bytes bigint, default_bytes bigint,
    default_nonempty boolean, default_conflict_days integer, retention_pending boolean
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $body$
DECLARE
    utc_today date := (transaction_timestamp() AT TIME ZONE 'UTC')::date;
    cutoff timestamptz := ((transaction_timestamp() AT TIME ZONE 'UTC') - make_interval(days => p_retention_days)) AT TIME ZONE 'UTC';
    cutoff_day date := (cutoff AT TIME ZONE 'UTC')::date;
    parent_oid regclass := 'public.operation_logs'::regclass;
    part record;
    part_day date;
    part_name text;
    day_start timestamptz;
    day_end timestamptz;
    conflicting integer;
    overlap_bytes bigint;
    prior_default_bytes bigint;
    live_row record;
    live_payload jsonb;
    live_rows jsonb[];
    moved_rows public.operation_logs[];
    limit_rows constant integer := 10000;
BEGIN
    IF current_setting('app.tx_mode', true) IS DISTINCT FROM 'system' THEN
        RAISE EXCEPTION 'operation log partition maintenance requires system transaction mode' USING ERRCODE = '42501';
    END IF;
    IF p_retention_days IS NULL OR p_retention_days NOT BETWEEN 1 AND 365
        OR p_max_bytes IS NULL OR p_max_bytes <= 0
        OR p_precreate_days IS NULL OR p_precreate_days NOT BETWEEN 1 AND 30
        OR p_lock_timeout_ms IS NULL OR p_lock_timeout_ms NOT BETWEEN 100 AND 30000 THEN
        RAISE EXCEPTION 'invalid operation log partition maintenance settings' USING ERRCODE = '22023';
    END IF;

    created_partitions := 0;
    dropped_expired_partitions := 0;
    dropped_budget_partitions := 0;
    pruned_default_rows := 0;
    pruned_boundary_rows := 0;
    reclaimed_bytes := 0;
    default_conflict_days := 0;
    retention_pending := false;
    lock_acquired := pg_try_advisory_xact_lock(hashtextextended('dense_mem:operation_logs:partition_maintenance', 0));
    IF lock_acquired THEN
        PERFORM set_config('lock_timeout', p_lock_timeout_ms::text || 'ms', true);
        FOR part_day IN SELECT utc_today + n FROM generate_series(0, p_precreate_days) n LOOP
            part_name := 'operation_logs_p' || to_char(part_day, 'YYYYMMDD');
            IF EXISTS (SELECT FROM pg_inherits WHERE inhparent = parent_oid AND inhrelid = to_regclass(format('public.%I', part_name))) THEN
                CONTINUE;
            END IF;
            -- Lock before inspecting the default partition so a concurrent insert
            -- cannot make the new partition's bounds invalid.
            LOCK TABLE ONLY public.operation_logs IN ACCESS EXCLUSIVE MODE;
            day_start := part_day::timestamp AT TIME ZONE 'UTC';
            day_end := (part_day + 1)::timestamp AT TIME ZONE 'UTC';
            SELECT count(*), coalesce(sum(bytes), 0) INTO conflicting, overlap_bytes FROM (
                SELECT pg_column_size(ROW(d.*)) AS bytes FROM public.operation_logs_pdefault d
                WHERE "timestamp" >= day_start AND "timestamp" < day_end LIMIT limit_rows + 1
            ) AS overlap;
            IF conflicting > limit_rows OR overlap_bytes > 8388608 THEN
                default_conflict_days := default_conflict_days + 1;
                CONTINUE;
            END IF;
            WITH moved AS (
                DELETE FROM public.operation_logs_pdefault WHERE "timestamp" >= day_start AND "timestamp" < day_end
                RETURNING *
            )
            SELECT array_agg(ROW(moved.*)::public.operation_logs) INTO moved_rows FROM moved;
            PERFORM public.dense_mem_create_operation_log_partition(parent_oid, part_day);
            INSERT INTO public.operation_logs SELECT * FROM unnest(moved_rows);
            created_partitions := created_partitions + 1;
        END LOOP;

        SELECT usage.total_bytes INTO total_bytes FROM public.dense_mem_measure_operation_log_storage() usage;
        FOR part IN
            SELECT c.oid, c.relname, pg_total_relation_size(c.oid) AS bytes
            FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
            JOIN pg_namespace n ON n.oid = c.relnamespace
            WHERE i.inhparent = parent_oid AND n.nspname = 'public' AND c.relispartition
              AND c.relname ~ '^operation_logs_p[0-9]{8}$'
              AND c.relname < 'operation_logs_p' || to_char(utc_today, 'YYYYMMDD')
            ORDER BY c.relname
        LOOP
            part_day := make_date(substr(part.relname, 17, 4)::int, substr(part.relname, 21, 2)::int, substr(part.relname, 23, 2)::int);
            IF part_day >= cutoff_day AND total_bytes < p_max_bytes THEN
                EXIT;
            END IF;
            EXECUTE format('DROP TABLE public.%I', part.relname);
            reclaimed_bytes := reclaimed_bytes + part.bytes;
            total_bytes := total_bytes - part.bytes;
            IF part_day < cutoff_day THEN
                dropped_expired_partitions := dropped_expired_partitions + 1;
            ELSE
                dropped_budget_partitions := dropped_budget_partitions + 1;
            END IF;
        END LOOP;

        DELETE FROM public.operation_logs_pdefault
        WHERE ctid IN (SELECT ctid FROM public.operation_logs_pdefault WHERE "timestamp" < cutoff LIMIT limit_rows);
        GET DIAGNOSTICS pruned_default_rows = ROW_COUNT;
        part_name := 'operation_logs_p' || to_char(cutoff_day, 'YYYYMMDD');
        IF EXISTS (SELECT FROM pg_inherits WHERE inhparent = parent_oid AND inhrelid = to_regclass(format('public.%I', part_name))) THEN
            EXECUTE format('DELETE FROM public.%1$I WHERE ctid IN
                (SELECT ctid FROM public.%1$I WHERE "timestamp" < $1 LIMIT $2)', part_name) USING cutoff, limit_rows;
            GET DIAGNOSTICS pruned_boundary_rows = ROW_COUNT;
        END IF;
        SELECT EXISTS (SELECT FROM public.operation_logs WHERE "timestamp" < cutoff) INTO retention_pending;
    END IF;

    SELECT usage.total_bytes, usage.active_day_bytes, usage.default_bytes, usage.default_nonempty
    INTO total_bytes, active_day_bytes, default_bytes, default_nonempty
    FROM public.dense_mem_measure_operation_log_storage() usage;
    IF lock_acquired AND total_bytes >= p_max_bytes
        AND current_setting('transaction_isolation') = 'read committed'
        AND EXISTS (SELECT FROM pg_class WHERE oid = 'public.operation_logs_pdefault'::regclass
            AND (pg_relation_size(oid) > 0 OR pg_relation_size(reltoastrelid) > 0)) THEN
        LOCK TABLE ONLY public.operation_logs_pdefault IN ACCESS EXCLUSIVE MODE;
        -- The buffer must own its TOAST payloads before TRUNCATE replaces the storage.
        conflicting := 0;
        overlap_bytes := 0;
        FOR live_row IN SELECT d.* FROM public.operation_logs_pdefault d LIMIT limit_rows + 1 LOOP
            conflicting := conflicting + 1;
            EXIT WHEN conflicting > limit_rows;
            live_payload := to_jsonb(live_row);
            overlap_bytes := overlap_bytes + pg_column_size(live_payload);
            EXIT WHEN overlap_bytes > 8388608;
            live_rows := array_append(live_rows, live_payload);
        END LOOP;
        IF conflicting <= limit_rows AND overlap_bytes <= 8388608
            AND (conflicting = 0 OR default_bytes > 2 * overlap_bytes + 1048576) THEN
            prior_default_bytes := pg_total_relation_size('public.operation_logs_pdefault');
            TRUNCATE ONLY public.operation_logs_pdefault;
            INSERT INTO public.operation_logs_pdefault SELECT log.*
            FROM unnest(live_rows) AS entry(payload)
            CROSS JOIN LATERAL jsonb_populate_record(NULL::public.operation_logs, entry.payload) AS log;
            SELECT usage.total_bytes, usage.active_day_bytes, usage.default_bytes, usage.default_nonempty
            INTO total_bytes, active_day_bytes, default_bytes, default_nonempty
            FROM public.dense_mem_measure_operation_log_storage() usage;
            reclaimed_bytes := reclaimed_bytes + greatest(0, prior_default_bytes - default_bytes);
        END IF;
    END IF;
    RETURN NEXT;
END
$body$;

REVOKE ALL ON FUNCTION public.dense_mem_maintain_operation_log_partitions(integer, bigint, integer, integer) FROM PUBLIC;
