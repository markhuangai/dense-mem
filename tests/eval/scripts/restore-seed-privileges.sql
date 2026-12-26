-- The portable seed uses --no-privileges to exclude local roles. Restore
-- the original PUBLIC revocations on the disposable copy before handing
-- ownership to the restricted login. Older seeds may lack later routines.
DO $restore$
DECLARE
    routine regprocedure;
BEGIN
    FOR routine IN
        SELECT oid::regprocedure FROM pg_proc
        WHERE proacl IS NULL AND oid IN (
            to_regprocedure('public.dense_mem_active_space_generation(uuid,uuid)'),
            to_regprocedure('public.dense_mem_lock_memory_space(uuid,uuid)'),
            to_regprocedure('public.validate_synchronous_write_space_generation()'),
            to_regprocedure('public.dense_mem_create_operation_log_partition(regclass,date)'),
            to_regprocedure('public.dense_mem_maintain_operation_log_partitions(integer,bigint,integer,integer)'),
            to_regprocedure('public.dense_mem_measure_operation_log_storage()'))
    LOOP
        EXECUTE format('REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC', routine);
    END LOOP;
END
$restore$;
