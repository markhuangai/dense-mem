-- Small logical export for the real PostgreSQL image and guard handoff.
CREATE EXTENSION vector;
CREATE TABLE goose_db_version (id serial PRIMARY KEY, version_id bigint, is_applied boolean, tstamp timestamp DEFAULT now());
INSERT INTO goose_db_version(version_id,is_applied) VALUES (1,true);
CREATE TABLE memory_spaces(id integer);
INSERT INTO memory_spaces VALUES (1);
CREATE TABLE heading_maintenance(scans int, inspected int, assessments int, embedding_batches int, retries int, input_tokens int, output_tokens int, unknown_usage int,backend int,discovered boolean);
INSERT INTO heading_maintenance VALUES(1,1,1,1,0,55,11,0,NULL,true);
CREATE TABLE search_reconciliation_runs(id int);
CREATE TABLE search_index_generations(activation_state text, embedding_contract_id uuid, search_index_generation_id uuid);
INSERT INTO search_index_generations VALUES ('active',gen_random_uuid(),gen_random_uuid());
CREATE TABLE evidence_fragments(id int);
CREATE TABLE remember_submitted_items(team_id text, source_item_id text, content text, content_hash text, owner_profile_id text, space_id text, space_generation bigint);
INSERT INTO remember_submitted_items SELECT 'team','item',body,'sha256:'||encode(sha256(convert_to(body,'UTF8')),'hex'),'owner','space',1
 FROM (SELECT E'Atlas\nTail' AS body) AS s;
CREATE TABLE remember_item_partitions(team_id text,source_item_id text,partition_index int,span_start int,span_end int,occurrence_id int);
INSERT INTO remember_item_partitions VALUES ('team','item',0,0,6,1),('team','item',1,6,10,2);
CREATE TABLE evidence_occurrences(team_id text,occurrence_id int,canonical_fragment_id int,content text);
INSERT INTO evidence_occurrences VALUES ('team',1,1,E'Atlas\n'),('team',2,2,'Tail');
CREATE TABLE remember_headings AS SELECT team_id,source_item_id,content_hash AS original_hash, 'title'::text AS kind,
 'Atlas'::text AS heading,'fixture'::text AS model,'ready'::text AS status,'one'::text AS decision_id,
 'remember.heading.v1'::text AS policy_version,1 AS vector_count FROM remember_submitted_items;
CREATE TABLE search_documents AS SELECT 'team'::text AS team_id, 2 AS source_id, 'evidence'::text AS source_kind, 'current'::text AS search_state,
 embedding_contract_id,1 AS document_version,'body-hash'::text AS document_hash,3 AS embedding_dimensions FROM search_index_generations;
CREATE TABLE recall_heading_vectors AS SELECT team_id,'item'::text AS source_item_id,'one'::text AS decision_id,1 AS partition_index,
 2 AS occurrence_id,2 AS fragment_id,document_version,document_hash,embedding_dimensions,embedding_contract_id,search_index_generation_id,
 encode(sha256(convert_to(E'Atlas\nTail','UTF8')),'hex') AS input_hash,'[1,2,3]'::vector(3) AS embedding
 FROM search_documents JOIN search_index_generations USING (embedding_contract_id);
DO $block$
DECLARE table_name text;
BEGIN
 FOREACH table_name IN ARRAY ARRAY['remember_headings','recall_heading_vectors','remember_submitted_items','search_documents','evidence_fragments'] LOOP
   EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', table_name);
   EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', table_name);
 END LOOP;
END
$block$;
