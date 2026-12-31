-- +goose Up
-- +goose StatementBegin
-- Lock/rewrite impact: stopped writers. The installer takes ordered exclusive
-- locks before inspection. Index creation and grant reconciliation scan existing
-- rows. Constant column defaults do not rewrite the heap.
-- RLS impact: system mode on the pinned installer connection, forced RLS on
-- the deletion inventory. Never bypass a released source.
-- Backfill: one atomic access snapshot. Per-team cleanup resumes from receipts.
-- Backward compatibility: non-serving until all cleanup receipts are verified.
-- Rollback: irreversible boundary. Restore only before reopening, repair forward after.
SET LOCAL app.tx_mode = 'system';

ALTER TABLE team_memberships
    ADD COLUMN ended_at timestamptz,
    ADD COLUMN end_reason text,
    ADD CONSTRAINT membership_departure CHECK (
      (ended_at IS NULL AND end_reason IS NULL) OR
      (ended_at IS NOT NULL AND end_reason IS NOT NULL AND sso_provider_id IS NOT NULL
       AND status='revoked' AND NOT team_admin AND cardinality(maximum_grants)=0)),
    DROP CONSTRAINT team_memberships_actor_identity_id_team_id_key;
CREATE UNIQUE INDEX current_team_identity ON team_memberships(actor_identity_id,team_id) WHERE ended_at IS NULL;

ALTER TABLE ownership_aliases ADD COLUMN membership_id uuid;
UPDATE ownership_aliases a SET membership_id=m.id FROM team_memberships m
 WHERE a.team_id=m.team_id AND a.canonical_identity_id=m.actor_identity_id
 AND NOT EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=a.team_id AND f.direction='source' AND f.state='released');
CREATE FUNCTION dense_mem_bind_owner_membership() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.membership_id IS NULL THEN
   SELECT id INTO STRICT NEW.membership_id FROM team_memberships
     WHERE team_id=NEW.team_id AND actor_identity_id=NEW.canonical_identity_id AND ended_at IS NULL;
 END IF;
 IF NOT EXISTS(SELECT FROM team_memberships WHERE id=NEW.membership_id AND team_id=NEW.team_id
       AND actor_identity_id=NEW.canonical_identity_id) THEN
   RAISE EXCEPTION 'owner membership mismatch';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER bind_owner_membership BEFORE INSERT ON ownership_aliases
 FOR EACH ROW EXECUTE FUNCTION dense_mem_bind_owner_membership();

ALTER TABLE user_portal_sessions ADD COLUMN key_revision bigint NOT NULL DEFAULT 1 CHECK(key_revision>0);
ALTER TABLE credentials
 ADD COLUMN management_class text,
 ADD COLUMN owner_membership_id uuid,
 ADD COLUMN issued_by_membership_id uuid,
 ADD COLUMN read_owner_notes boolean NOT NULL DEFAULT false,
 ADD COLUMN key_revision bigint NOT NULL DEFAULT 1 CHECK(key_revision>0),
 ADD COLUMN read_revision bigint NOT NULL DEFAULT 1 CHECK(read_revision>0);
ALTER TABLE credentials ALTER COLUMN management_class SET DEFAULT 'team';

CREATE TEMP TABLE private_key_inventory ON COMMIT DROP AS
-- A manager label alone can come from another team's tab. memory_access
-- identifies the writer family introduced in #574, after personal creation
-- required a positive rate. Match numeric JSON, never a current rate or a
-- correlation ID. Transfers omit this local evidence.
WITH original AS (
 SELECT c.id,c.team_id,c.owner_identity_id,
        m.id AS key_membership, h.id AS human_membership, t.deleted_at, t.status AS team_state,
        EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=c.team_id
            AND f.direction='source' AND f.state='released') AS released,
        h.transfer_access_denied AS inherited_transfer_denial,
        h.sso_provider_id IS NOT NULL AND h.sso_provider_id=i.provider_id AND ha.kind='human' AS bound,
        EXISTS(SELECT FROM actor_identities actor JOIN ownership_aliases a
          ON a.canonical_identity_id=actor.id AND a.team_id=c.team_id AND a.membership_id=m.id
          WHERE actor.id=c.actor_identity_id AND actor.kind='api_client' AND a.credential_id=c.id) AS key_bound,
        audit.proven,
        ARRAY(SELECT g.grant_name FROM membership_grants g WHERE g.membership_id=m.id
            AND g.grant_name=ANY(c.scopes) AND g.grant_name=ANY(m.maximum_grants)
            AND g.grant_name IN ('read','write') ORDER BY g.grant_name) AS ceiling
 FROM credentials c JOIN teams t ON t.id=c.team_id
 LEFT JOIN team_memberships m ON m.team_id=c.team_id AND m.actor_identity_id=c.actor_identity_id
 LEFT JOIN team_memberships h ON h.team_id=c.team_id AND h.actor_identity_id=c.owner_identity_id
 LEFT JOIN actor_identities ha ON ha.id=h.actor_identity_id
 LEFT JOIN sso_identities i ON i.id=h.actor_identity_id
 LEFT JOIN LATERAL (
    SELECT count(*)=1 AND bool_and(e.actor_profile_id IS NULL AND e.actor_role='manager'
          AND e.after_payload->>'id'=c.id::text AND e.after_payload->>'team_id'=c.team_id::text
          AND e.after_payload->>'role'='member' AND e.after_payload->'rate_limit'='0'::jsonb
          AND jsonb_typeof(e.after_payload->'memory_access'->'private'->'write')='boolean'
          AND jsonb_typeof(e.after_payload->'memory_access'->'team_shared'->'read')='boolean'
          AND EXISTS(SELECT FROM memory_spaces s WHERE s.team_id=c.team_id AND s.id=e.memory_space_id
               AND s.kind='private' AND s.owner_membership_id=m.id)) AS proven
    FROM audit_log e WHERE e.team_id=c.team_id AND e.entity_type='api_key'
       AND e.operation='CREATE' AND e.entity_id=c.id::text
 ) audit ON c.owner_identity_id IS NOT NULL
 WHERE c.kind='api_key'
), classified AS (
 SELECT *, CASE
    WHEN released THEN 'released'
    WHEN deleted_at IS NOT NULL AND team_state='deleted' THEN 'deleted_team'
    WHEN key_membership IS NULL OR NOT key_bound OR (owner_identity_id IS NOT NULL AND bound IS NOT TRUE) THEN 'blocked'
    WHEN owner_identity_id IS NULL THEN 'independent'
    WHEN proven AND inherited_transfer_denial THEN 'transfer_denied'
    WHEN proven THEN 'manager_issued'
    ELSE 'personal' END AS reason
 FROM original
)
SELECT team_id,id AS credential_id,key_membership,human_membership,reason,
   CASE WHEN reason='personal' THEN 'personal'
        WHEN reason IN ('independent','manager_issued','transfer_denied') THEN 'team' END AS management_class,
   ceiling
FROM classified;

DO $$ BEGIN
 IF EXISTS (SELECT FROM private_key_inventory WHERE reason='blocked') THEN
   RAISE EXCEPTION 'unverified credential binding, check membership integrity';
 END IF;
END $$;

-- Only the key's own persisted grants determine a job's ceiling. Issuer
-- membership is retained as attribution, never as a live dependency.
UPDATE private_key_inventory SET ceiling=array_remove(ceiling,'write') WHERE management_class='personal';

UPDATE credentials c SET management_class=i.management_class,issued_by_membership_id=i.human_membership,
 owner_membership_id=CASE WHEN i.management_class='personal' THEN i.human_membership END,
 owner_identity_id=CASE WHEN i.management_class='personal' THEN c.owner_identity_id END,
 scopes=CASE WHEN i.reason='independent' THEN c.scopes ELSE i.ceiling END
 FROM private_key_inventory i WHERE c.id=i.credential_id AND i.management_class IS NOT NULL;
-- Membership grants are shared by a few legacy actors. Restrict the key
-- directly and shrink the member only where it has no sibling credential.
UPDATE team_memberships m SET team_admin=CASE WHEN i.management_class='personal' THEN false ELSE m.team_admin END,
 maximum_grants=i.ceiling,transfer_access_denied=m.transfer_access_denied OR i.reason='transfer_denied'
 FROM private_key_inventory i WHERE m.id=i.key_membership AND i.human_membership IS NOT NULL
 AND i.management_class IS NOT NULL AND NOT EXISTS (
 SELECT FROM credentials sibling WHERE sibling.team_id=m.team_id AND sibling.actor_identity_id=m.actor_identity_id
 AND sibling.id<>i.credential_id);
DELETE FROM membership_grants g USING team_memberships m,private_key_inventory i
 WHERE g.membership_id=m.id AND m.id=i.key_membership AND i.human_membership IS NOT NULL
 AND i.management_class IS NOT NULL AND NOT g.grant_name=ANY(m.maximum_grants)
 AND NOT EXISTS (SELECT FROM credentials sibling WHERE sibling.team_id=m.team_id
 AND sibling.actor_identity_id=m.actor_identity_id AND sibling.id<>i.credential_id);

UPDATE oauth_authorization_codes o SET expires_at=clock_timestamp()
 FROM private_key_inventory i WHERE o.team_id=i.team_id AND o.credential_id=i.credential_id
 AND i.human_membership IS NOT NULL AND i.management_class IS NOT NULL
 AND (NOT o.scopes <@ i.ceiling OR i.reason='transfer_denied')
 AND o.used_at IS NULL AND o.expires_at>clock_timestamp();
WITH revoked AS (
 UPDATE oauth_grants g SET revoked_at=now(),revoked_reason='underlying_auth_revoked'
 FROM private_key_inventory i WHERE g.team_id=i.team_id AND g.credential_id=i.credential_id
 AND i.human_membership IS NOT NULL AND i.management_class IS NOT NULL
 AND (NOT g.scopes <@ i.ceiling OR i.reason='transfer_denied') AND g.revoked_at IS NULL
 RETURNING g.id
), tokens AS (
 UPDATE oauth_access_tokens t SET revoked_at=now() FROM revoked g WHERE t.grant_id=g.id AND t.revoked_at IS NULL
) UPDATE oauth_refresh_tokens t SET revoked_at=now() FROM revoked g WHERE t.grant_id=g.id AND t.revoked_at IS NULL;

ALTER TABLE credentials ADD CONSTRAINT credential_management_shape CHECK (
 kind<>'api_key' OR (management_class IS NULL AND NOT read_owner_notes) OR
 (management_class='personal' AND owner_identity_id IS NOT NULL AND owner_membership_id IS NOT NULL
   AND scopes <@ ARRAY['read']::text[]) OR
 (management_class='team' AND NOT read_owner_notes AND owner_identity_id IS NULL AND owner_membership_id IS NULL));
CREATE INDEX personal_membership_keys ON credentials(team_id,owner_membership_id) WHERE management_class='personal';
CREATE FUNCTION dense_mem_credential_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.kind<>'api_key' THEN RETURN NEW; END IF;
 IF NEW.management_class IS NULL OR (TG_OP='UPDATE' AND
       (OLD.management_class IS DISTINCT FROM NEW.management_class OR
        OLD.issued_by_membership_id IS DISTINCT FROM NEW.issued_by_membership_id OR
           NEW.owner_membership_id IS DISTINCT FROM OLD.owner_membership_id OR
           NEW.owner_identity_id IS DISTINCT FROM OLD.owner_identity_id)) THEN
   RAISE EXCEPTION 'immutable credential management class or binding';
 END IF;
 IF NEW.owner_identity_id IS NOT NULL AND NOT EXISTS(
    SELECT FROM team_memberships m WHERE m.team_id=NEW.team_id AND m.id=NEW.owner_membership_id
      AND m.actor_identity_id=NEW.owner_identity_id AND m.sso_provider_id IS NOT NULL) THEN
    RAISE EXCEPTION 'invalid employee membership';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER credential_binding BEFORE INSERT OR UPDATE ON credentials
 FOR EACH ROW EXECUTE FUNCTION dense_mem_credential_binding();

ALTER TABLE sso_group_mappings ADD COLUMN explicitly_deleted boolean NOT NULL DEFAULT false;

ALTER TABLE retired_ownership_aliases ADD COLUMN membership_id uuid;
ALTER TABLE retired_team_memberships ADD COLUMN human boolean NOT NULL DEFAULT false;
ALTER TABLE oauth_auth_requests ADD COLUMN key_preview jsonb;

-- The space keeps non-secret custody information after deletion of the last
-- credential row. Never infer a personal owner from the issuer of a team job.
ALTER TABLE memory_spaces
 ADD COLUMN private_key_id uuid,
 ADD COLUMN private_employee_membership_id uuid,
 ADD CONSTRAINT private_key_custody CHECK(
  (private_key_id IS NULL AND private_employee_membership_id IS NULL)
  OR (private_key_id IS NOT NULL AND kind='private' AND NOT migration_archive AND owner_membership_id IS NOT NULL));
CREATE UNIQUE INDEX private_key_space ON memory_spaces(team_id,private_key_id) WHERE private_key_id IS NOT NULL;
DO $$ BEGIN
 IF EXISTS(SELECT FROM private_key_inventory WHERE management_class IS NOT NULL
        GROUP BY team_id,key_membership HAVING count(*)>1) THEN
    RAISE EXCEPTION 'multiple credentials share a private target, verify ownership before upgrading';
 END IF;
END $$;
UPDATE memory_spaces s SET private_key_id=i.credential_id,
 private_employee_membership_id=CASE WHEN i.management_class='personal' THEN i.human_membership END
 FROM private_key_inventory i WHERE i.team_id=s.team_id AND i.key_membership=s.owner_membership_id
 AND i.management_class IS NOT NULL AND s.kind='private' AND NOT s.migration_archive;
CREATE FUNCTION dense_mem_bind_key_space() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.kind='api_key' AND NOT coalesce(dense_mem_transfer_staging_team(NEW.team_id),false) THEN
    UPDATE memory_spaces s SET private_key_id=NEW.id,
        private_employee_membership_id=CASE WHEN NEW.management_class='personal' THEN NEW.owner_membership_id END
      FROM team_memberships m WHERE m.team_id=NEW.team_id AND m.actor_identity_id=NEW.actor_identity_id
       AND m.id=s.owner_membership_id AND s.team_id=m.team_id AND s.kind='private'
       AND NOT s.migration_archive AND s.private_key_id IS NULL;
    IF NOT FOUND THEN RAISE EXCEPTION 'credential has no unique private target'; END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER bind_key_space AFTER INSERT ON credentials FOR EACH ROW EXECUTE FUNCTION dense_mem_bind_key_space();

ALTER TABLE private_memory_erasure_operations DROP CONSTRAINT private_memory_erasure_operations_action_check,
 ADD CONSTRAINT private_memory_erasure_operations_action_check CHECK(action IN
 ('erase_private','erase_profile_private','erase_credential_private','retire_credential','retire_membership','retention_purge'));
CREATE TABLE private_retirement_intents(
 team_id uuid NOT NULL, space_id uuid NOT NULL, membership_id uuid NOT NULL, credential_id uuid,
 generation bigint NOT NULL CHECK(generation>0), reason text NOT NULL, requested_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(team_id,space_id)
);
ALTER TABLE private_retirement_intents ENABLE ROW LEVEL SECURITY;
ALTER TABLE private_retirement_intents FORCE ROW LEVEL SECURITY;
CREATE POLICY retirement_system ON private_retirement_intents USING(current_setting('app.tx_mode',true)='system')
 WITH CHECK(current_setting('app.tx_mode',true)='system');
CREATE INDEX retirement_intent_order ON private_retirement_intents(requested_at,team_id,space_id);

-- Distinguish the last successful complete observation from failed/partial
-- lookups. Pending directory decisions are host-local and version checked.
ALTER TABLE sso_directory_users ADD COLUMN removed_at timestamptz;
ALTER TABLE sso_directory_groups ADD COLUMN removed_at timestamptz;
ALTER TABLE sso_directory_connectors ADD COLUMN pending_membership_check boolean NOT NULL DEFAULT false;
ALTER TABLE sso_entitlement_cache ADD COLUMN complete_groups boolean NOT NULL DEFAULT false;
ALTER TABLE team_memberships ADD COLUMN departure_evidence text;
-- Prior writers retired both paused and deleted mappings. A missing or
-- retired source alone cannot authorize deletion on a later empty lookup.
UPDATE team_memberships m SET departure_evidence='legacy_uncertain'
 WHERE m.sso_provider_id IS NOT NULL AND NOT m.transfer_access_denied
 AND NOT EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=m.team_id AND f.state='released')
 AND NOT EXISTS(SELECT FROM sso_group_mappings g WHERE g.provider_id=m.sso_provider_id
     AND g.team_id=m.team_id AND g.group_id=m.sso_group_id AND g.enabled AND g.retired_at IS NULL)
 AND (m.status<>'active' OR m.sso_entitlement_status<>'active' OR
      EXISTS(SELECT FROM sso_group_mappings g WHERE g.provider_id=m.sso_provider_id
        AND g.team_id=m.team_id AND g.retired_at IS NOT NULL)
      OR NOT EXISTS(SELECT FROM sso_group_mappings g WHERE g.provider_id=m.sso_provider_id
        AND g.team_id=m.team_id AND g.enabled AND g.retired_at IS NULL));

-- Only the migration owner can bind an old deletion to its inventory.
ALTER TABLE team_deletions ADD COLUMN origin text NOT NULL DEFAULT 'control'
 CHECK(origin IN ('control','legacy_upgrade')),
 ADD CONSTRAINT legacy_no_expiry CHECK(origin='control' OR audit_expired_at IS NULL);
CREATE TABLE private_cleanup_inventory (
 team_id uuid PRIMARY KEY, deletion_id uuid NOT NULL UNIQUE, deleted_at timestamptz NOT NULL,
 origin text NOT NULL CHECK(origin IN ('control','legacy_upgrade')),
 space_count bigint NOT NULL CHECK(space_count>=0),
 completed_at timestamptz,
 completed_xid xid8,
 CHECK((completed_at IS NULL)=(completed_xid IS NULL))
);
ALTER TABLE private_cleanup_inventory ENABLE ROW LEVEL SECURITY;
ALTER TABLE private_cleanup_inventory FORCE ROW LEVEL SECURITY;
CREATE POLICY cleanup_read ON private_cleanup_inventory FOR SELECT
 USING(current_setting('app.tx_mode',true) IN ('system','migration'));
CREATE POLICY cleanup_prepare ON private_cleanup_inventory FOR INSERT
 WITH CHECK(current_setting('app.tx_mode',true)='system');
INSERT INTO private_cleanup_inventory(team_id,deletion_id,deleted_at,origin,space_count)
 SELECT t.id,coalesce(d.deletion_id,gen_random_uuid()),t.deleted_at,
   CASE WHEN d.team_id IS NULL THEN 'legacy_upgrade' ELSE 'control' END,
   (SELECT count(*) FROM memory_spaces s WHERE s.team_id=t.id)
 FROM teams t LEFT JOIN team_deletions d ON d.team_id=t.id
 WHERE t.deleted_at IS NOT NULL AND t.status='deleted';
DROP POLICY cleanup_prepare ON private_cleanup_inventory;

CREATE FUNCTION dense_mem_offline_cleanup(t uuid) RETURNS boolean
 LANGUAGE sql STABLE SET search_path=pg_catalog,public AS $$
 SELECT current_setting('app.tx_mode',true)='system'
 AND t=nullif(current_setting('app.current_team_id',true),'')::uuid
 AND current_user=pg_get_userbyid((SELECT relowner FROM pg_class WHERE oid='public.goose_db_version'::regclass))
 AND nullif(current_setting('app.offline_cleanup_xid',true),'')::xid8=pg_current_xact_id_if_assigned()
 AND EXISTS(SELECT FROM private_cleanup_inventory i WHERE i.team_id=t AND i.completed_at IS NULL
       AND i.deletion_id=nullif(current_setting('app.team_deletion_id',true),'')::uuid)
 AND EXISTS(SELECT FROM goose_db_version WHERE version_id=20261230194714 AND is_applied)
 AND NOT EXISTS(SELECT FROM goose_db_version WHERE version_id=20261230194715 AND is_applied)
$$;
CREATE POLICY cleanup_complete ON private_cleanup_inventory FOR UPDATE
 USING(completed_at IS NULL AND current_setting('app.tx_mode',true)='system'
       AND current_user=pg_get_userbyid((SELECT relowner FROM pg_class WHERE oid='public.goose_db_version'::regclass)))
 WITH CHECK(completed_at IS NOT NULL AND completed_xid=pg_current_xact_id());
ALTER POLICY receipt_insert ON team_deletions WITH CHECK (
 current_setting('app.tx_mode',true)='system' AND team_id=nullif(current_setting('app.current_team_id',true),'')::uuid
 AND audit_expired_at IS NULL AND deleting_xid=pg_current_xact_id()
 AND EXISTS(SELECT FROM teams t WHERE t.id=team_deletions.team_id AND t.deleted_at IS NOT NULL)
 AND ((origin='control' AND NOT EXISTS(SELECT FROM private_cleanup_inventory i WHERE i.team_id=team_deletions.team_id))
   OR (origin='legacy_upgrade' AND dense_mem_offline_cleanup(team_id)
     AND EXISTS(SELECT FROM private_cleanup_inventory i WHERE i.team_id=team_deletions.team_id
        AND i.origin='legacy_upgrade' AND i.deletion_id=team_deletions.deletion_id
        AND i.deleted_at=team_deletions.deleted_at))));
CREATE OR REPLACE FUNCTION dense_mem_deleting_team(t uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT current_setting('app.tx_mode',true)='system'
 AND t=nullif(current_setting('app.current_team_id',true),'')::uuid
 AND EXISTS(SELECT FROM public.team_deletions d WHERE d.team_id=t
 AND d.deletion_id=nullif(current_setting('app.team_deletion_id',true),'')::uuid
 AND (d.deleting_xid=pg_current_xact_id_if_assigned() OR public.dense_mem_offline_cleanup(t)))
$$;
CREATE OR REPLACE FUNCTION public.dense_mem_sso_memory_grants(p_team uuid, p_identity uuid) RETURNS text[]
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode TEXT; provider UUID; provider_revision BIGINT; subject_name TEXT; member UUID; maximum TEXT[]; membership_group_id TEXT; current_group TEXT;
 connector UUID; groups TEXT[]; allowed TEXT[] := ARRAY[]::text[]; mapped RECORD;
BEGIN
 previous_mode:=current_setting('app.tx_mode',true);
 IF previous_mode NOT IN ('team','profile','system','migration') OR
  (previous_mode IN ('team','profile') AND p_team IS DISTINCT FROM NULLIF(current_setting('app.current_team_id',true),'')::uuid) THEN RETURN allowed; END IF;
 PERFORM set_config('app.tx_mode','system',true);
 SELECT identity.provider_id,identity.subject,authority.authority_revision INTO provider,subject_name,provider_revision
 FROM sso_identities identity JOIN sso_providers authority ON authority.id=identity.provider_id
 WHERE identity.id=p_identity AND identity.active AND authority.enabled AND authority.retired_at IS NULL
 FOR SHARE OF authority;
 IF provider IS NOT NULL THEN
  PERFORM 1 FROM sso_directory_connectors WHERE provider_id=provider ORDER BY id FOR SHARE;
  PERFORM 1 FROM sso_identities WHERE id=p_identity AND provider_id=provider AND subject=subject_name AND active FOR SHARE;
  IF NOT FOUND THEN
   PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
   RETURN allowed;
  END IF;
  SELECT id INTO connector FROM sso_directory_connectors WHERE provider_id=provider AND status='active';
  IF connector IS NULL THEN
   SELECT cache.groups INTO groups FROM sso_entitlement_cache cache
   WHERE cache.provider_id=provider AND cache.subject=subject_name AND cache.status='active' AND cache.authority_revision=provider_revision AND cache.expires_at>clock_timestamp() FOR SHARE;
   FOR mapped IN SELECT mapping.scopes,mapping.role FROM sso_group_mappings mapping
    WHERE mapping.provider_id=provider AND mapping.team_id=p_team AND mapping.group_id=ANY(groups)
     AND mapping.enabled AND mapping.retired_at IS NULL ORDER BY mapping.id FOR SHARE LOOP
    allowed:=allowed || CASE WHEN mapped.role='manager' THEN ARRAY['read','write'] ELSE COALESCE(NULLIF(mapped.scopes,ARRAY[]::text[]),ARRAY['read']) END;
   END LOOP;
  ELSE
   SELECT sso_group_id INTO membership_group_id FROM team_memberships WHERE team_id=p_team AND actor_identity_id=p_identity AND ended_at IS NULL;
   FOR mapped IN SELECT mapping.scopes,mapping.role FROM sso_group_mappings mapping
    JOIN sso_directory_groups directory_group ON directory_group.connector_id=connector AND directory_group.active
     AND mapping.group_id=CASE WHEN directory_group.external_id<>'' THEN directory_group.external_id ELSE directory_group.id::text END
    JOIN sso_directory_group_memberships edge ON edge.connector_id=connector AND edge.group_id=directory_group.id
    JOIN sso_directory_users directory_user ON directory_user.connector_id=connector AND directory_user.id=edge.user_id AND directory_user.active AND directory_user.identity_id=p_identity
    WHERE mapping.provider_id=provider AND mapping.team_id=p_team AND mapping.group_id=membership_group_id AND mapping.enabled AND mapping.retired_at IS NULL
    ORDER BY mapping.id,directory_group.id,directory_user.id FOR SHARE OF mapping,directory_group,edge,directory_user LOOP
    allowed:=allowed || CASE WHEN mapped.role='manager' THEN ARRAY['read','write'] ELSE COALESCE(NULLIF(mapped.scopes,ARRAY[]::text[]),ARRAY['read']) END;
   END LOOP;
  END IF;
  PERFORM 1 FROM actor_identities WHERE id=p_identity AND active FOR SHARE;
  IF NOT FOUND THEN allowed:=ARRAY[]::text[]; END IF;
  SELECT membership.id,membership.maximum_grants,membership.sso_group_id INTO member,maximum,current_group
  FROM team_memberships membership WHERE membership.team_id=p_team AND membership.actor_identity_id=p_identity
   AND membership.ended_at IS NULL AND membership.status='active' AND NOT membership.transfer_access_denied AND membership.sso_entitlement_status='active' AND membership.sso_provider_id=provider FOR SHARE;
  IF member IS NULL OR (connector IS NOT NULL AND current_group IS DISTINCT FROM membership_group_id) THEN allowed:=ARRAY[]::text[];
  ELSE
   SELECT COALESCE(array_agg(grant_name),ARRAY[]::text[]) INTO allowed FROM (
    SELECT grant_name FROM membership_grants WHERE membership_id=member AND grant_name=ANY(maximum) AND grant_name=ANY(allowed) FOR SHARE
   ) live_grants;
  END IF;
 END IF;
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
 RETURN allowed;
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $$;

-- +goose StatementEnd
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'private access migration is irreversible'; END $$;
-- +goose StatementEnd
