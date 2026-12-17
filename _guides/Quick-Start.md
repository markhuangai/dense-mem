---
title: "Quick Start"
permalink: "/Quick-Start/"
legacy_source: "Quick-Start.md"
workflows: ["start"]
---

# Quick Start

Start one local server with a private [YAML configuration]({{ '/Configuration/#yaml-startup-configuration' | relative_url }}), connect a client and verify an Evidence workflow.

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
git checkout --detach 0700859da378961a24c1f03200e090eb2f8d7f44
export DENSE_MEM_IMAGE="dense-mem:$(git rev-parse --short HEAD)"
docker build --target production -t "$DENSE_MEM_IMAGE" .
umask 077
mkdir -m 700 ../dense-mem-local || exit 1
cp examples/docker-compose.config-v2.yml ../dense-mem-local/compose.yaml
cd ../dense-mem-local
openssl rand -hex 32 > postgres.password
${EDITOR:-vi} config.yaml
```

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

Open `http://127.0.0.1:8090/` privately with the control token. Create a team and credential, saving the one-time raw key. For a shared smoke test, grant read/write.

Connect a local client to `http://127.0.0.1:8080/mcp` with the team key. For browser sign-in, configure **Settings → SSO runtime → Public base URL** and copy the MCP address from **Connect** in the user portal. Configure the host using [MCP Clients]({{ '/MCP-Clients/' | relative_url }}), or use [Framework Integrations]({{ '/Framework-Integrations/' | relative_url }}) for Python/ADK/LangChain.

## 4. Discover And Test Memory

Confirm authenticated `tools/list` exposes Evidence-only inputs. Then ask:

```text
Remember the exact note “This project uses PostgreSQL” in team-shared memory.
Retain the complete request and operation key for recovery.
```

Inspect the terminal Evidence outcome. Ask which database the project uses, then trace a returned Evidence ID. Relevant accepted Evidence can be recalled directly; no graph proposal is required. Read degradations and trace omissions before claiming a complete result.

To withdraw the smoke source, retract its owned Evidence ID with a reason and a fresh retained key. This retains provenance. See [Using Dense-Mem]({{ '/Using-Dense-Mem/' | relative_url }}).

## Stop And Restart

```bash
docker compose stop
docker compose start
```

These preserve the named PostgreSQL volume. Verify readiness after restart. Backup and restore procedures belong to [Operations Runbook]({{ '/Operations-Runbook/#backup' | relative_url }}).
