-- Synthetic upgrade fixture for the last pre-removal schema.
BEGIN;
SET LOCAL app.tx_mode='system';
DO $fixture$
DECLARE
  team uuid := gen_random_uuid();
  space uuid;
  owner_id uuid := gen_random_uuid();
  ingest uuid := gen_random_uuid();
  group_id uuid := gen_random_uuid();
  retired_id uuid := gen_random_uuid();
  group_pub uuid := gen_random_uuid();
  retired_pub uuid := gen_random_uuid();
  members uuid[] := ARRAY[gen_random_uuid(),gen_random_uuid()];
  hash text := 'sha256:'||repeat('a',64);
  k integer;
BEGIN
  INSERT INTO teams(id,name) VALUES(team,'Grouping upgrade fixture');
  space:=dense_mem_team_shared_space(team);
  INSERT INTO actor_identities(id,kind,team_id) VALUES(owner_id,'human',team);
  INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id) VALUES(team,owner_id,owner_id);
  INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,space_id,space_generation,status)
    VALUES(team,ingest,owner_id,space,1,'completed');
  FOR k IN 1..2 LOOP
    INSERT INTO evidence_fragments(team_id,fragment_id,ingest_id,owner_profile_id,evidence_index,content,content_hash,space_id,space_generation)
      VALUES(team,members[k],ingest,owner_id,k-1,CASE k WHEN 1 THEN 'Juniper ships Friday.' ELSE 'Friday is the Juniper release.' END,
        encode(sha256(k::text::bytea),'hex'),space,1);
  END LOOP;
  INSERT INTO topic_publications(team_id,shared_space_id,space_generation,publication_id,revision,operation_key,request_hash,origin,reason,result)
    VALUES (team,space,1,retired_pub,1,'retire-fixture',hash,'automatic','old catalog','{}'),
           (team,space,1,group_pub,2,'equivalence:fixture',hash,'automatic','retained group','{}');
  PERFORM dense_mem_insert_topic_revision(team,space,1,retired_pub,jsonb_build_object('id',retired_id,'version',1,'kind','topic',
    'retired',false,'fingerprint',hash,'definition',jsonb_build_object('label','Obsolete')));
  PERFORM dense_mem_insert_topic_revision(team,space,1,group_pub,jsonb_build_object('id',group_id,'version',1,'kind','evidence_group',
    'retired',false,'fingerprint',hash,'group',jsonb_build_object('members',jsonb_build_array(
       jsonb_build_object('kind','evidence','id',members[1],'version',1),jsonb_build_object('kind','evidence','id',members[2],'version',1)))));
  INSERT INTO topics(team_id,shared_space_id,space_generation,topic_id,definition_version,version,retired,topic_key,label,description,aliases,placement)
    VALUES(team,space,1,retired_id,1,1,false,'obsolete','Obsolete','Old label','{}','declared');
  INSERT INTO evidence_equivalences(team_id,shared_space_id,space_generation,record_id,version,retired,members)
    VALUES(team,space,1,group_id,1,false,members);
  INSERT INTO topic_record_heads(team_id,shared_space_id,space_generation,record_id,version,kind,retired)
    SELECT team_id,shared_space_id,space_generation,record_id,version,kind,retired FROM topic_record_revisions WHERE team_id=team;
  INSERT INTO topic_source_dependencies(team_id,shared_space_id,space_generation,record_id,record_version,source_kind,source_id,source_version,fingerprint)
    SELECT team,space,1,record_id,1,'evidence',member::text,1,hash FROM topic_record_heads CROSS JOIN unnest(members) AS member WHERE team_id=team;
  UPDATE topic_maintenance_state SET paused=true;
  UPDATE app_config SET value='true' WHERE key='TOPIC_MAINTENANCE_ENABLED';
  INSERT INTO app_config(key,value) VALUES ('DECISION_TOPIC_ASSIGNMENT_ENABLED','false'),('DECISION_COMMUNITY_PLACEMENT_ENABLED','true');
END $fixture$;
COMMIT;
