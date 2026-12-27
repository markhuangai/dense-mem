-- One digest per relation (including its columns, grants, policies, triggers
-- and indexes) or routine. OIDs, statistics, storage locations, dropped column
-- slots and sequence *values* are not schema identities. Extension members
-- are installed and owned separately from application objects.
WITH relations AS MATERIALIZED (
    SELECT c.*, a.amname FROM pg_class c LEFT JOIN pg_am a ON a.oid=c.relam
    WHERE c.relnamespace='public'::regnamespace AND c.relkind NOT IN ('i','I')
      AND NOT EXISTS (SELECT FROM pg_depend d JOIN pg_extension e ON e.oid=d.refobjid
          WHERE d.classid='pg_class'::regclass AND d.objid=c.oid AND d.deptype='e'
            AND e.extname='pg_stat_statements' AND c.relkind='v'
            AND c.relname IN ('pg_stat_statements','pg_stat_statements_info'))
), restricted_roles AS (
    SELECT oid FROM pg_roles
    WHERE NOT (rolsuper OR rolbypassrls OR rolcreaterole OR rolcreatedb OR rolreplication)
), split_grants AS MATERIALIZED (
    -- The migration owner can delegate either pair to restricted roles.
    -- PUBLIC, grant options and individual or unrelated grants remain visible.
    SELECT acl.grantee,p.oid,
        count(*) OVER (PARTITION BY acl.grantee,p.proname IN
            ('dense_mem_active_space_generation','dense_mem_lock_memory_space')) AS pair_size
    FROM pg_proc p CROSS JOIN LATERAL aclexplode(p.proacl) acl
    JOIN restricted_roles r ON r.oid=acl.grantee
    WHERE p.pronamespace='public'::regnamespace AND acl.grantor=p.proowner
      AND acl.grantee<>p.proowner AND acl.privilege_type='EXECUTE' AND NOT acl.is_grantable
      AND p.oid::regprocedure::text IN (
        'dense_mem_active_space_generation(uuid,uuid)','dense_mem_lock_memory_space(uuid,uuid)',
        'dense_mem_maintain_operation_log_partitions(integer,bigint,integer,integer)',
        'dense_mem_measure_operation_log_storage()')
), app_roles AS (
    -- Direct table and sequence grants can accompany inherited function
    -- privileges. Use the same effective role set for ACLs and current_user.
    SELECT r.oid AS grantee FROM restricted_roles r
    WHERE EXISTS (SELECT FROM split_grants g WHERE g.pair_size=2 AND pg_has_role(r.oid,g.grantee,'USAGE'))
), schema_owner AS (
    -- Every application object belongs to the same migration owner, including
    -- when the service restarts as a separate, unprivileged application login.
    SELECT relowner AS id FROM relations JOIN pg_roles login ON login.rolname=current_user
    WHERE relname='goose_db_version'
      AND (relowner=login.oid OR login.oid IN (SELECT grantee FROM app_roles))
), seed_guards AS (
    -- Disposable seed restores install both maintenance reservations before
    -- startup. Match the pair, their exact bindings and the deny-only body.
    SELECT tr.oid FROM pg_trigger tr
    JOIN pg_proc p ON p.oid=tr.tgfoid
    WHERE tr.tgenabled='O' AND NOT tr.tgisinternal AND NOT p.prosecdef
        AND p.proconfig IS NULL AND p.prolang=(SELECT oid FROM pg_language WHERE lanname='plpgsql')
        AND p.prosrc=E'\nBEGIN RAISE EXCEPTION ''seed maintenance is not admitted''; END\n'
        AND pg_get_triggerdef(tr.oid) IN (
          'CREATE TRIGGER heading_admission BEFORE UPDATE ON public.heading_maintenance FOR EACH STATEMENT EXECUTE FUNCTION eval_guard.deny()',
          'CREATE TRIGGER ordinary_admission BEFORE INSERT ON public.search_reconciliation_runs FOR EACH STATEMENT EXECUTE FUNCTION eval_guard.deny()')
), objects(name,part) AS (
    SELECT c.relname::text, jsonb_build_array('relation',c.relkind,c.relpersistence,c.amname,
        c.relowner=(SELECT id FROM schema_owner),
        CASE WHEN c.relacl IS NOT NULL AND NOT (
            c.relacl @> acldefault(CASE WHEN c.relkind='S' THEN 's'::"char" ELSE 'r'::"char" END,c.relowner)
            AND NOT EXISTS (SELECT FROM aclexplode(c.relacl) acl
                WHERE acl.grantor<>c.relowner OR acl.is_grantable OR
                    (acl.grantee<>c.relowner AND NOT (c.relname='operation_logs' AND acl.privilege_type='INSERT'
                     AND acl.grantee IN (SELECT oid FROM restricted_roles))
                     AND (acl.grantee NOT IN (SELECT grantee FROM app_roles) OR
                     CASE WHEN c.relkind='S' THEN acl.privilege_type NOT IN ('USAGE','SELECT')
                     ELSE acl.privilege_type NOT IN ('SELECT','INSERT','UPDATE','DELETE') END)))
        ) THEN c.relacl END,c.reloptions,c.relrowsecurity,c.relforcerowsecurity,
        c.relreplident,pg_get_partkeydef(c.oid),c.relispartition,
        CASE WHEN c.relkind IN ('m','v') THEN pg_get_viewdef(c.oid) END)
    FROM relations c
    UNION ALL
    SELECT c.relname, jsonb_build_array('column',row_number() OVER (PARTITION BY c.oid ORDER BY a.attnum),
        a.attname,format_type(a.atttypid,a.atttypmod),a.attnotnull,a.attidentity,a.attgenerated,
        a.attcollation::regcollation,a.attacl,pg_get_expr(d.adbin,d.adrelid))
    FROM relations c JOIN pg_attribute a ON a.attrelid=c.oid
    LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
    WHERE a.attnum>0 AND NOT a.attisdropped
    UNION ALL
    SELECT c.relname,jsonb_build_array('sequence',s.seqtypid::regtype,s.seqstart,s.seqincrement,
        s.seqmax,s.seqmin,s.seqcache,s.seqcycle,d.refobjid::regclass,a.attname,d.deptype)
    FROM relations c JOIN pg_sequence s ON s.seqrelid=c.oid
    LEFT JOIN pg_depend d ON d.classid='pg_class'::regclass AND d.objid=c.oid AND d.refclassid='pg_class'::regclass
    LEFT JOIN pg_attribute a ON a.attrelid=d.refobjid AND a.attnum=d.refobjsubid
    UNION ALL
    SELECT c.relname,jsonb_build_array('constraint',x.conname,x.contype,x.convalidated,x.condeferrable,
        x.condeferred,x.conenforced,pg_get_constraintdef(x.oid))
    FROM relations c JOIN pg_constraint x ON x.conrelid=c.oid
    UNION ALL
    SELECT c.relname,jsonb_build_array('index',pg_get_indexdef(i.indexrelid),i.indisvalid,i.indisready,
        i.indislive,i.indisclustered,i.indisreplident,idx.relowner=(SELECT id FROM schema_owner),
        (SELECT inhparent::regclass FROM pg_inherits WHERE inhrelid=i.indexrelid))
    FROM relations c JOIN pg_index i ON i.indrelid=c.oid
    JOIN pg_class idx ON idx.oid=i.indexrelid
    WHERE NOT (c.relname IN ('search_documents','topic_embeddings','recall_heading_vectors')
               AND idx.relam=(SELECT oid FROM pg_am WHERE amname='hnsw'))
    UNION ALL
    SELECT c.relname,jsonb_build_array('inherits',i.inhparent::regclass,i.inhseqno,i.inhdetachpending)
    FROM relations c JOIN pg_inherits i ON i.inhrelid=c.oid
    UNION ALL
    SELECT tablename,jsonb_build_array('policy',policyname,permissive,roles,cmd,qual,with_check)
    FROM pg_policies WHERE schemaname='public'
    UNION ALL
    -- A disabled internal trigger leaves the declared foreign key intact,
    -- but can bypass both integrity checks and ON DELETE CASCADE.
    SELECT c.relname,jsonb_build_array('internal_trigger',tr.tgfoid::regproc,tr.tgtype,tr.tgenabled)
    FROM relations c JOIN pg_trigger tr ON tr.tgrelid=c.oid WHERE tr.tgisinternal AND tr.tgenabled<>'O'
    UNION ALL
    -- An INSERT rewrite can suppress a Goose receipt without an SQL error.
    SELECT c.relname,jsonb_build_array('rewrite',r.rulename,r.ev_enabled,pg_get_ruledef(r.oid))
    FROM relations c JOIN pg_rewrite r ON r.ev_class=c.oid
    WHERE NOT (c.relkind IN ('v','m') AND r.rulename='_RETURN' AND r.ev_type='1')
    UNION ALL
    SELECT c.relname,jsonb_build_array('trigger',tr.tgname,tr.tgenabled,pg_get_triggerdef(tr.oid))
    FROM relations c JOIN pg_trigger tr ON tr.tgrelid=c.oid WHERE NOT tr.tgisinternal
        AND NOT ((SELECT count(*) FROM seed_guards)=2 AND tr.oid IN (SELECT oid FROM seed_guards))
    UNION ALL
    SELECT 'function:'||p.oid::regprocedure,jsonb_build_array('routine',p.proowner=(SELECT id FROM schema_owner),
        -- GRANT can materialize the built-in owner and PUBLIC defaults.
        -- Preserve an explicit empty ACL when even the owner lost EXECUTE.
        CASE WHEN p.proacl IS NOT NULL AND NOT (
            p.proacl @> acldefault('f',p.proowner) AND p.proacl <@ acldefault('f',p.proowner)
        ) THEN ARRAY(
            SELECT jsonb_build_array(acl.grantee=p.proowner,acl.grantor=p.proowner,acl.privilege_type,acl.is_grantable)
            FROM aclexplode(p.proacl) acl
            WHERE NOT EXISTS (SELECT FROM split_grants g WHERE g.oid=p.oid AND g.grantee=acl.grantee AND g.pair_size=2)
            ORDER BY acl.grantee,acl.privilege_type
        ) END,
        CASE WHEN p.prokind<>'a' THEN pg_get_functiondef(p.oid) END)
    FROM pg_proc p WHERE p.pronamespace='public'::regnamespace
        AND NOT EXISTS (SELECT FROM pg_depend d WHERE d.classid='pg_proc'::regclass AND d.objid=p.oid AND d.deptype='e')
    UNION ALL
    SELECT 'type:'||t.typname,jsonb_build_array(t.typtype) FROM pg_type t
    WHERE t.typnamespace='public'::regnamespace AND t.typrelid=0 AND t.typelem=0
        AND NOT EXISTS (SELECT FROM pg_depend d WHERE d.classid='pg_type'::regclass AND d.objid=t.oid AND d.deptype='e')
), parts AS (
    SELECT name, CASE WHEN name ~ '^operation_logs_p[0-9]{8}$'
        THEN replace(part::text,name,'operation_logs_pYYYYMMDD') ELSE part::text END AS definition
    FROM objects
)
SELECT name,encode(sha256(convert_to(string_agg(definition,E'\n' ORDER BY definition COLLATE "C"),'UTF8')),'hex')
FROM parts GROUP BY name ORDER BY name COLLATE "C";
