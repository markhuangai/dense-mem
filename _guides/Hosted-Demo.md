---
title: "Hosted Demo"
permalink: "/Hosted-Demo/"
legacy_source: "Hosted-Demo.md"
workflows: ["demo", "start"]
---

# Hosted Demo

[Open the hosted demo](https://demo-dense-mem.markhuang.ai) to get a temporary isolated team and key. Check the running demo for your expiry time and quotas. Use disposable test data only. Keep secrets and personal information out of the demo.

## Shared Demo Workspace

```mermaid
%%{init: {"flowchart": {"curve": "linear"}}}%%
flowchart TB
  Browser["Demo page"] --> Provision["Temporary team and credential"]
  Provision --> Key["One bearer key"]
  Key --> A["Client A"]
  Key --> B["Client B"]
  A --> MCP["Hosted MCP"]
  B --> MCP
  MCP --> Team[("Same isolated team")]
  Team --> Expiry["Access expires"]
  Expiry --> Cleanup["Database cleanup can follow later"]
```

Keep the generated key private. Anyone using it shares your trial. Reloading the same tab reuses a valid key.

## When access ends

The standard trial lasts 24 hours. Access ends at the displayed time. In versions with trial cleanup, the demo worker checks for expired teams at startup and every ten minutes. It revokes access first. It can then remove that trial’s private and shared memory and keys from the application database. A hold or failed check can delay removal. Some audit and accounting records remain.

The [source implementation](https://github.com/markhuangai/dense-mem/tree/main/cmd/internal/demo) does not establish which version the hosted demo runs or when any particular copy will disappear. Database cleanup cannot erase copies held by clients, logs outside the database or model providers.

## Test The Current Contract

1. Generate a temporary key and copy the provided MCP endpoint into a client.
2. Inspect authenticated `tools/list`; verify the running demo supports the Evidence-only schema before using these examples.
3. Submit a short exact note to `team_shared`, retaining the complete request and key. Inspect the terminal outcome.
4. Recall the note from a second client using the same credential. Trace its returned Evidence ID when provenance is needed.
5. If testing correction, submit an owned exact replacement through the [supported correction workflow]({{ '/Conflicts-And-Corrections/#replace-owned-evidence' | relative_url }}).

A separately provisioned temporary team should not see the first team's data. Multiple clients sharing one credential share its authorization and private space as well as its team access; that is not a cross-user private-isolation test.

## Interpret The Result

| Observation | Meaning |
| --- | --- |
| Tool hidden or old schema | The demo's deployed version/gates differ; use its discovered contract. |
| Stored result | Required foreground work completed for that operation. |
| Explicit `no_memory` session outcome | No excerpt was selected; not pending work. |
| Empty/degraded recall | Inspect limits, visibility, time view, and degradation before concluding the source is absent. |
| Expired team/key | Stop using the key. Expiry alone does not confirm erasure. |

Continue with [Quick Start]({{ '/Quick-Start/' | relative_url }}) for a durable self-hosted installation.
