//go:build integration

package migrationapp

// Compare logical objects, independently of pg_dump's rendering and ordering.
// In particular a failed CONCURRENTLY build is still an index in pg_catalog.
// Neither object IDs nor dropped column slots survive a logical restore.
const schemaCatalogSQL = `
WITH relation AS (
 SELECT * FROM pg_class WHERE relnamespace='public'::regnamespace
), objects(line) AS (
 SELECT jsonb_build_array('relation',relname,relkind,relpersistence,(SELECT amname FROM pg_am WHERE oid=relam),
 relowner::regrole,relacl,reloptions,relrowsecurity,relforcerowsecurity,relreplident,
 pg_get_partkeydef(oid),pg_get_expr(relpartbound,oid)) FROM relation
 UNION ALL
 SELECT jsonb_build_array('column',c.relname,row_number() OVER (PARTITION BY c.oid ORDER BY a.attnum),
 a.attname,format_type(a.atttypid,a.atttypmod),a.attnotnull,a.attidentity,a.attgenerated,
 a.attcollation::regcollation,a.attacl,pg_get_expr(d.adbin,d.adrelid))
 FROM relation c JOIN pg_attribute a ON a.attrelid=c.oid
 LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
 WHERE a.attnum>0 AND NOT a.attisdropped AND c.relkind NOT IN ('i','I')
 UNION ALL
 SELECT jsonb_build_array('sequence',c.relname,s.seqtypid::regtype,s.seqstart,s.seqincrement,
 s.seqmax,s.seqmin,s.seqcache,s.seqcycle,d.refobjid::regclass,a.attname,d.deptype)
 FROM relation c JOIN pg_sequence s ON s.seqrelid=c.oid
 LEFT JOIN pg_depend d ON d.classid='pg_class'::regclass AND d.objid=c.oid AND d.refclassid='pg_class'::regclass
 LEFT JOIN pg_attribute a ON a.attrelid=d.refobjid AND a.attnum=d.refobjsubid
 UNION ALL
 SELECT jsonb_build_array('constraint',c.relname,x.conname,x.contype,x.convalidated,
 x.condeferrable,x.condeferred,x.conenforced,pg_get_constraintdef(x.oid))
 FROM relation c JOIN pg_constraint x ON x.conrelid=c.oid
 UNION ALL
 SELECT jsonb_build_array('index',c.relname,pg_get_indexdef(c.oid),i.indisvalid,i.indisready,i.indislive,i.indisclustered,i.indisreplident)
 FROM relation c JOIN pg_index i ON i.indexrelid=c.oid
 UNION ALL
 SELECT jsonb_build_array('inherits',c.relname,i.inhparent::regclass,i.inhseqno,i.inhdetachpending)
 FROM relation c JOIN pg_inherits i ON i.inhrelid=c.oid
 UNION ALL
 SELECT jsonb_build_array('policy',tablename,policyname,permissive,roles,cmd,qual,with_check) FROM pg_policies WHERE schemaname='public'
 UNION ALL
 SELECT jsonb_build_array('view',relname,pg_get_viewdef(oid)) FROM relation WHERE relkind IN ('v','m')
 UNION ALL
 SELECT jsonb_build_array('routine',oid::regprocedure,proowner::regrole,proacl,pg_get_functiondef(oid))
 FROM pg_proc WHERE pronamespace='public'::regnamespace AND prokind<>'a'
 UNION ALL
 SELECT jsonb_build_array('trigger',c.relname,tr.tgname,tr.tgenabled,pg_get_triggerdef(tr.oid))
 FROM relation c JOIN pg_trigger tr ON tr.tgrelid=c.oid WHERE NOT tr.tgisinternal
 UNION ALL
 SELECT jsonb_build_array('internal_trigger',c.relname,tr.tgfoid::regproc,tr.tgtype,tr.tgenabled,tr.tgconstrrelid::regclass,x.conname)
 FROM relation c JOIN pg_trigger tr ON tr.tgrelid=c.oid LEFT JOIN pg_constraint x ON x.oid=tr.tgconstraint WHERE tr.tgisinternal
 UNION ALL
 SELECT jsonb_build_array('rewrite',c.relname,r.rulename,r.ev_enabled,pg_get_ruledef(r.oid))
 FROM relation c JOIN pg_rewrite r ON r.ev_class=c.oid WHERE r.rulename<>'_RETURN'
 UNION ALL
 SELECT jsonb_build_array('type',typname,typtype,typowner::regrole,typacl,typdefault,typbasetype::regtype,
 ARRAY(SELECT enumlabel FROM pg_enum WHERE enumtypid=t.oid ORDER BY enumsortorder))
 FROM pg_type t WHERE typnamespace='public'::regnamespace
 UNION ALL
 SELECT jsonb_build_array('schema',nspowner::regrole,nspacl) FROM pg_namespace WHERE nspname='public'
 UNION ALL
 SELECT jsonb_build_array('extension',extname,extversion,extowner::regrole,extnamespace::regnamespace) FROM pg_extension
)
SELECT line::text FROM objects ORDER BY line::text COLLATE "C"`
