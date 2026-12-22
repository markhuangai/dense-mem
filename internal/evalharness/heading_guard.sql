-- Durable fail-closed reservations in the disposable restore. They survive
-- guard connection loss and are installed before the server starts. The
-- ordinary repair reservation remains blocked for the lifetime of the job.
CREATE SCHEMA eval_guard;
GRANT USAGE ON SCHEMA eval_guard TO eval_runtime;
CREATE FUNCTION eval_guard.deny() RETURNS trigger LANGUAGE plpgsql AS $deny$
BEGIN RAISE EXCEPTION 'seed maintenance is not admitted'; END
$deny$;
CREATE FUNCTION eval_guard.install() RETURNS event_trigger LANGUAGE plpgsql AS $install$
BEGIN
  IF to_regclass('public.heading_maintenance') IS NOT NULL AND NOT EXISTS (
    SELECT FROM pg_trigger WHERE tgrelid=to_regclass('public.heading_maintenance') AND tgname='heading_admission'
  ) THEN
    CREATE TRIGGER heading_admission BEFORE UPDATE ON public.heading_maintenance
      FOR EACH STATEMENT EXECUTE FUNCTION eval_guard.deny();
  END IF;
END
$install$;
CREATE EVENT TRIGGER eval_heading_install ON ddl_command_end WHEN TAG IN ('CREATE TABLE')
 EXECUTE FUNCTION eval_guard.install();
CREATE TABLE eval_guard.install_existing(singleton boolean);
DO $block$
BEGIN
 IF to_regclass('public.search_reconciliation_runs') IS NOT NULL THEN
   CREATE TRIGGER ordinary_admission BEFORE INSERT ON public.search_reconciliation_runs
     FOR EACH STATEMENT EXECUTE FUNCTION eval_guard.deny();
 END IF;
END
$block$;
