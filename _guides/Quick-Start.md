---
title: "Quick Start"
permalink: "/Quick-Start/"
legacy_source: "Quick-Start.md"
workflows: ["start"]
---

# Quick Start

Start one local server with a private [YAML configuration]({{ '/Configuration/#yaml-startup-configuration' | relative_url }}), connect a client and verify an Evidence workflow.

## Kubernetes path

Use the [cloud reference stages]({{ '/Cloud-Deployment-References/#install-in-stages' | relative_url }}) with a private cluster, real PostgreSQL and authenticated Redis. Pin chart and image separately. Start one pod with ingress disabled and bootstrap through a loopback Control tunnel. Verify readiness, identity and database state before adding replicas or exposing HTTPS. This path still needs live installation and recovery evidence.

## Local Shape

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart LR
  Client["MCP client"] --> Server["Server :8080"]
  Browser["User /ui"] --> Server
  Server --> PG[("Private PostgreSQL + pgvector")]
  Server --> Models["Configured model providers"]
  Operator["Local operator"] --> Control["Private control :8090"]
```

Redis is optional for this one-process setup. [Public HTTPS And Redis]({{ '/Public-HTTPS-And-Redis/' | relative_url }}) covers public access and replicas.

## 1. Pin Deployment Inputs

Use Git, Docker with Compose, and OpenSSL. Build the image from the same source revision as the YAML loader and Compose file. Older published images may ignore the file. Start in a new directory and stop if any command fails.

```bash
git clone https://github.com/markhuangai/dense-mem.git dense-mem-source
cd dense-mem-source
git checkout --detach 82d5f65c3799c8967b75e0abf2d5b83ad854a44b
export DENSE_MEM_IMAGE="dense-mem:$(git rev-parse --short HEAD)"
docker build --target production -t "$DENSE_MEM_IMAGE" .
umask 077
mkdir -m 700 ../dense-mem-local || exit 1
cp examples/docker-compose.config-v2.yml ../dense-mem-local/compose.yaml
cd ../dense-mem-local
openssl rand -hex 32 > postgres.password
${EDITOR:-vi} config.yaml
```

The pinned checkout predates guided setup. Use the ordinary team and credential screens there. Check which controls and tools your deployed build includes before following the [current connection guide]({{ '/MCP-Clients/' | relative_url }}).

Keep the same image tag and private password file for subsequent starts. Compose provisions the database and mounts the configuration read-only. Only generate the database password once.

## 2. Configure And Start

Save this as your private `config.yaml`. Replace both empty strings with a strong random control token and your provider key. Check that the endpoint, models and embedding dimensions match your provider. The bundled database connection comes from Compose.

```yaml
version: 2
logging:
  level: info
control:
  portal_token: ""
ai:
  embedding:
    api_key: ""
    api_url: https://api.openai.com/v1
    model: text-embedding-3-large
    dimensions: 3072
  verifier:
    model: gpt-4.1-mini
    max_concurrency: 3
```

For both model roles on a host-run Ollama instance, replace the entire `ai` section using [Local Ollama For A First Memory]({{ '/Configuration/#local-ollama-for-a-first-memory' | relative_url }}) before starting.

On Linux with ordinary Docker UID mapping, install the ACL tools and grant the service user read access as shown below. For another platform or user namespace, use the equivalent host permissions in place of the UID and ACL commands. Stop if the read check fails.

```bash
chmod 600 config.yaml postgres.password
export POSTGRES_PASSWORD="$(cat postgres.password)"
docker compose config --quiet
uid=$(docker compose run --rm --no-deps --entrypoint id server -u)
setfacl -m "u:$uid:r" config.yaml
docker compose run --rm --no-deps --entrypoint sh server -ec 'test -r /etc/dense-mem/config.yaml'
docker compose up -d --wait
curl -fsS http://127.0.0.1:8080/health
curl -fsS http://127.0.0.1:8080/ready
```

Startup applies pending migrations and verifies required dependencies before readiness. Existing databases need the backup/compatibility checks in [Operations Runbook]({{ '/Operations-Runbook/#destructive-migration-boundary' | relative_url }}).

## 3. Create A Credential And Connect

1. Open the private Control portal at `http://127.0.0.1:8090/` and sign in with the Control token. A fresh database can be ready with zero teams and keys. In a guided build, **All teams → Guided setup** shows what is missing. If you dismissed the checklist, select **Show guided setup**. [Check provider compatibility]({{ '/Configuration/#check-provider-compatibility' | relative_url }}) before spending time on a client. A green `/ready` cannot verify the model.
2. Use the team directory to create a team. Select it and use **Credentials** to create an ordinary member key. Save the raw key when it is shown; never use the Control token in a client. One person can use a private space without setting up employee SSO or granting shared writes.
3. Sign in to `http://127.0.0.1:8080/ui` with that key and open **Connect**. For local direct-key use, the default endpoint is `http://127.0.0.1:8080/mcp`. For company sign-in, an operator must configure the public URL and identity policy first. See [portal roles]({{ '/Portals-And-API-Keys/#guided-setup-by-role' | relative_url }}) and [Streamable HTTP setup]({{ '/MCP-Clients/' | relative_url }}).

## 4. Discover And Test Memory

Follow the [read-only connection check]({{ '/MCP-Clients/#verify-the-connection' | relative_url }}). Older builds may offer tool discovery without private inventory.

**Optional private write.** If you intend to store a test note and have permission, ask your client to do the following.

```text
Remember the exact note “This project uses PostgreSQL” in my private memory.
Retain the complete request and operation key for recovery.
```

Inspect the terminal Evidence outcome. Ask which database the project uses, then trace a returned Evidence ID. For a guided client, see [verify a private round trip]({{ '/Using-Dense-Mem/#verify-a-private-round-trip' | relative_url }}). Relevant accepted Evidence can be recalled directly; no graph proposal is required. Read degradations and trace omissions before claiming a complete result.

To withdraw the smoke source, retract its owned Evidence ID with a reason and a fresh retained key. This retains provenance. See [Using Dense-Mem]({{ '/Using-Dense-Mem/' | relative_url }}).

## Stop And Restart

```bash
docker compose stop
docker compose start
```

These preserve the named PostgreSQL volume. Verify readiness after restart. Backup and restore procedures belong to [Operations Runbook]({{ '/Operations-Runbook/#backup' | relative_url }}).
