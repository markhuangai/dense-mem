-- Both disposable clusters use UTC. The legacy Go step chooses its
-- day between the preceding receipt and its own. Fresh entry uses the
-- transaction date of its receipt. Neither date changes on restart.
WITH history AS (
 SELECT id, version_id, tstamp::date AS applied, lag(tstamp::date) OVER (ORDER BY id) AS previous,
        min(tstamp::date) OVER () AS created
 FROM goose_db_version WHERE is_applied
), setup AS (
 SELECT created, CASE WHEN version_id=20261210001920 THEN previous ELSE applied END AS earliest, applied AS latest
 FROM history WHERE version_id IN (20261210001920,20261226010001) ORDER BY id LIMIT 1
), actual AS (
 SELECT c.relname AS name, pg_get_expr(c.relpartbound,c.oid) AS bounds,
        c.relnamespace='public'::regnamespace AND NOT i.inhdetachpending AS attached
 FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid
 WHERE i.inhparent='public.operation_logs'::regclass
), horizon AS (
 SELECT min(right(name,8)::date) FILTER (WHERE name ~ '^operation_logs_p[0-9]{8}$') AS first_day,
        count(*)::int-1 AS days FROM actual
), expected AS (
 SELECT 'operation_logs_p'||to_char(d,'YYYYMMDD') AS name,
        format('FOR VALUES FROM (%L) TO (%L)', d::timestamptz,(d+1)::timestamptz) AS bounds
 FROM (SELECT first_day+i AS d FROM horizon, generate_series(0,days-1) i) dates
 UNION ALL SELECT 'operation_logs_pdefault','DEFAULT'
)
SELECT name,bounds FROM actual,setup,horizon
WHERE bounds<>'DEFAULT' AND days>=8
  AND first_day BETWEEN created AND latest AND first_day+days-8 BETWEEN earliest AND CURRENT_DATE
  AND NOT EXISTS (SELECT FROM expected FULL JOIN actual USING(name,bounds) WHERE expected.name IS NULL OR attached IS NOT TRUE)
ORDER BY name;
