-- Lock/rewrite impact: ACCESS EXCLUSIVE DDL locks remain until commit; constant defaults avoid table rewrites, but constraint validation scans providers and invalidation updates affected caches. Drain writers and check row counts before upgrade; lock acquisition times out after 10s.
-- RLS impact: Existing forced system-only provider/cache policies remain; the SECURITY DEFINER grant reader validates and restores transaction-local scope.
-- Backfill: Apply revision/order metadata defaults and expire legacy cache entries for providers with group endpoints and no active SCIM authority.
-- Backward compatibility: Drain old writers before upgrade; new writers require the new authority/cache columns and must not coexist with older binaries.
-- Rollback: Forward-only after activation; use forward recovery or restore a verified offline backup before reopening writes.
-- +goose Up
-- +goose StatementBegin
SET LOCAL lock_timeout = '10s';
SELECT set_config('app.tx_mode','system',true);
ALTER TABLE sso_providers ADD COLUMN entitlement_lookup JSONB,
 ADD COLUMN authority_revision BIGINT NOT NULL DEFAULT 1;
ALTER TABLE sso_providers ADD CONSTRAINT sso_lookup_object CHECK (entitlement_lookup IS NULL OR jsonb_typeof(entitlement_lookup) = 'object');
CREATE SEQUENCE sso_entitlement_check_order CACHE 1;
ALTER TABLE sso_entitlement_cache ADD COLUMN authority_revision BIGINT NOT NULL DEFAULT 1,
 ADD COLUMN check_order BIGINT NOT NULL DEFAULT 0;

CREATE FUNCTION dense_mem_sso_authority_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF (NEW.issuer_url IS DISTINCT FROM OLD.issuer_url OR
  COALESCE(NULLIF(NEW.identity_claim,''),CASE WHEN NEW.kind='azure_ad' THEN 'oid' ELSE 'sub' END)
  IS DISTINCT FROM COALESCE(NULLIF(OLD.identity_claim,''),CASE WHEN OLD.kind='azure_ad' THEN 'oid' ELSE 'sub' END))
  AND EXISTS(SELECT 1 FROM sso_identities WHERE provider_id=OLD.id) THEN
  RAISE EXCEPTION 'sso identity authority cannot change after identities exist';
 END IF;
 IF (NEW.issuer_url,NEW.identity_claim,NEW.tenant_id,NEW.kind,NEW.client_id,NEW.client_secret_env,NEW.scopes,NEW.group_claims,NEW.groups_endpoint,NEW.groups_scopes,NEW.entitlement_lookup,NEW.enabled,NEW.retired_at)
  IS DISTINCT FROM (OLD.issuer_url,OLD.identity_claim,OLD.tenant_id,OLD.kind,OLD.client_id,OLD.client_secret_env,OLD.scopes,OLD.group_claims,OLD.groups_endpoint,OLD.groups_scopes,OLD.entitlement_lookup,OLD.enabled,OLD.retired_at) THEN
  NEW.authority_revision := OLD.authority_revision+1;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER sso_authority_revision BEFORE UPDATE ON sso_providers FOR EACH ROW EXECUTE FUNCTION dense_mem_sso_authority_revision();
CREATE FUNCTION dense_mem_sso_invalidate_cache() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE sso_entitlement_cache SET expires_at=LEAST(expires_at,clock_timestamp()) WHERE provider_id=NEW.id;
 RETURN NEW;
END $$;
CREATE TRIGGER sso_authority_cache AFTER UPDATE ON sso_providers FOR EACH ROW
 WHEN (OLD.authority_revision IS DISTINCT FROM NEW.authority_revision) EXECUTE FUNCTION dense_mem_sso_invalidate_cache();

CREATE OR REPLACE FUNCTION dense_mem_sso_memory_grants(p_team UUID,p_identity UUID) RETURNS TEXT[]
LANGUAGE plpgsql SECURITY DEFINER SET search_path=public AS $$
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
   SELECT sso_group_id INTO membership_group_id FROM team_memberships WHERE team_id=p_team AND actor_identity_id=p_identity;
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
   AND membership.status='active' AND membership.sso_entitlement_status='active' AND membership.sso_provider_id=provider FOR SHARE;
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

UPDATE sso_entitlement_cache c SET expires_at=LEAST(c.expires_at,clock_timestamp())
 FROM sso_providers p WHERE p.id=c.provider_id AND p.groups_endpoint<>''
 AND NOT EXISTS(SELECT 1 FROM sso_directory_connectors d WHERE d.provider_id=p.id AND d.status='active');
CREATE FUNCTION dense_mem_sso_directory_authority_changed() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE authority UUID; was_active BOOLEAN:=false; is_active BOOLEAN:=false;
BEGIN
 IF TG_OP<>'INSERT' THEN was_active:=OLD.status='active';authority:=OLD.provider_id; END IF;
 IF TG_OP<>'DELETE' THEN is_active:=NEW.status='active';authority:=NEW.provider_id; END IF;
 IF was_active IS DISTINCT FROM is_active THEN
  UPDATE sso_providers SET authority_revision=authority_revision+1 WHERE id=authority;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER sso_directory_authority_changed AFTER INSERT OR UPDATE OF status OR DELETE ON sso_directory_connectors
 FOR EACH ROW EXECUTE FUNCTION dense_mem_sso_directory_authority_changed();
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'SSO entitlement renewal migration is forward only and requires forward recovery'; END $$;
-- +goose StatementEnd
