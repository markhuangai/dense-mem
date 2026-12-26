import { readFileSync } from "node:fs";
import { setTimeout as delay } from "node:timers/promises";

export function headingPolicy(labels, manifest, revision, sourcePR) {
  if (sourcePR && labels?.["io.dense-mem.preview.pr"] === sourcePR && labels["io.dense-mem.heading-policy"]) {
    manifest.bound_source = true;
    if (manifest.source_revision !== revision) throw new Error("Heading preview differs from source revision");
  }
  const policy = labels?.["io.dense-mem.heading-policy"];
  if (!policy) return "";
  if (policy !== "remember.heading.v1" ||
      labels["org.opencontainers.image.revision"] !== revision ||
      (labels["io.dense-mem.preview.head"] &&
       (labels["io.dense-mem.preview.head"] !== revision || (manifest.bound_source && manifest.source_revision !== revision)))) {
    throw new Error("Heading policy or preview revision differs from this job");
  }
  return policy;
}

// The dated PG18 seeds admit only the bootstrap role. Restrict the new
// login to this job's database and leave extension and cluster objects alone.
export async function reserveHeadingStartup(docker, container, password, signal, resume = false) {
  if (!/^[A-Za-z0-9_-]{43}$/.test(password)) throw new Error("Invalid disposable role credential");
  const exec = ["exec", "--user", "postgres", container];
  const psql = ["psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-U", "densemem", "-d", "densemem"];
  if (resume) {
    // The verified checkpoint volume belongs exclusively to this stopped build.
    // Reinstall both gates before any server can connect. Never reset decisions.
    verifyHeadingRole(docker, container);
  } else docker([...exec, "sh", "-ec", 'printf "%s\\n" "host densemem eval_runtime all scram-sha-256" >> "$PGDATA/pg_hba.conf"']);
  docker(["exec", "-i", "--user", "postgres", container, ...psql], { input: String.raw`
BEGIN;
${resume ? "DROP EVENT TRIGGER IF EXISTS eval_heading_install; DROP SCHEMA IF EXISTS eval_guard CASCADE; ALTER" : "CREATE"} ROLE eval_runtime LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION PASSWORD '${password}';
GRANT CONNECT, CREATE, TEMPORARY ON DATABASE densemem TO eval_runtime;
GRANT USAGE, CREATE ON SCHEMA public TO eval_runtime;
SELECT format('ALTER %s %s OWNER TO eval_runtime', CASE relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW' WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END, c.oid::regclass)
FROM pg_class c WHERE relnamespace='public'::regnamespace AND relkind IN ('r','p','v','m','S')
-- Only owned sequences follow their table automatically. Partition keys
-- and child tables also have internal/automatic dependencies, but need owners.
AND NOT EXISTS(SELECT FROM pg_depend WHERE classid='pg_class'::regclass AND objid=c.oid
  AND (deptype='e' OR (c.relkind='S' AND deptype IN ('a','i'))))
ORDER BY relkind='S'
\gexec
SELECT format('ALTER ROUTINE %s OWNER TO eval_runtime',p.oid::regprocedure)
FROM pg_proc p WHERE pronamespace='public'::regnamespace
AND NOT EXISTS(SELECT FROM pg_depend WHERE classid='pg_proc'::regclass AND objid=p.oid AND deptype='e')
\gexec
${readFileSync(new URL("../../../internal/evalharness/heading_guard.sql", import.meta.url), "utf8")}
SELECT pg_reload_conf();
COMMIT;
` });
  verifyHeadingRole(docker, container);
  // Hold session locks, but let the transaction commit. A server-side pg_sleep
  // pins a snapshot that blocks CREATE INDEX CONCURRENTLY during bootstrap.
  docker(["exec", "-d", "--user", "postgres", "--env", "PGAPPNAME=heading_seed_guard", container, ...psql,
    "-c", "SELECT pg_advisory_lock(hashtext('dense-mem.search-reconciliation')); SELECT pg_advisory_lock(hashtext('dense-mem.heading.v1'))",
    "-c", "\\! sleep 21600"]);
  for (let attempt = 0; attempt < 50; attempt++) {
    if (docker([...exec, ...psql, "-c", "SELECT NOT pg_try_advisory_lock(hashtext('dense-mem.heading.v1'))"]) === "t") return;
    await delay(100, undefined, { signal });
  }
  throw new Error("Heading startup reservation failed");
}

export function verifyHeadingRole(docker, container) {
  const restricted = docker(["exec", "--user", "postgres", container, "psql", "-XAtq", "-U", "densemem", "-d", "densemem",
    "-c", "SELECT rolcanlogin AND NOT (rolsuper OR rolbypassrls OR rolcreatedb OR rolcreaterole OR rolreplication) FROM pg_roles WHERE rolname='eval_runtime'"]);
  if (restricted !== "t") throw new Error("Heading runtime role is missing or privileged");
}

// Restore verification must not spend historical attempts. Keep both guards
// through shutdown, then remove the disposable objects before refresh export.
export function guardSeedVerification(docker, container, stopped = false) {
  const sql = stopped
    ? "DROP EVENT TRIGGER IF EXISTS eval_heading_install; DROP SCHEMA eval_guard CASCADE;"
    : readFileSync(new URL("../../../internal/evalharness/heading_guard.sql", import.meta.url), "utf8")
        .replace("GRANT USAGE ON SCHEMA eval_guard TO eval_runtime;", "");
  docker(["exec", "-i", "--user", "postgres", container, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
    "-U", "densemem", "-d", "densemem"], { input: "BEGIN;\n" + sql + "\nCOMMIT;" });
}
