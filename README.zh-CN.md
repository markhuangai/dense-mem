<h1 align="center">Dense-Mem</h1>

<p align="center">
  <a href="README.md">English</a> · <a href="README.zh-CN.md">简体中文</a>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Dense--Mem-governed_AI_memory-0f766e?style=for-the-badge&logo=github&logoColor=white" alt="Dense-Mem" />
</p>

<p align="center">
  <strong>面向 MCP 的自托管记忆服务：保留精确 Evidence、来源与受治理的检索。</strong>
</p>

<p align="center">
  <a href="https://demo-dense-mem.markhuang.ai"><img src="https://img.shields.io/badge/Try%20Dense--Mem%20live-Open%20hosted%20demo-0f766e?style=for-the-badge" alt="在线体验 Dense-Mem" /></a>
</p>

<p align="center">
  <a href="https://github.com/markhuangai/dense-mem"><img src="https://img.shields.io/github/stars/markhuangai/dense-mem?style=flat-square&logo=github" alt="GitHub stars" /></a>
  <a href="https://github.com/markhuangai/dense-mem/issues"><img src="https://img.shields.io/github/issues/markhuangai/dense-mem?style=flat-square&logo=github" alt="GitHub issues" /></a>
  <a href="https://github.com/markhuangai/dense-mem/blob/main/LICENSE"><img src="https://img.shields.io/badge/License-Apache--2.0-blue?style=flat-square" alt="License: Apache-2.0" /></a>
  <img src="https://img.shields.io/badge/Go-1.26-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.26" />
  <a href="https://github.com/markhuangai/dense-mem/pkgs/container/dense-mem"><img src="https://img.shields.io/badge/Docker-GHCR-2496ED?style=flat-square&logo=docker&logoColor=white" alt="Docker image on GHCR" /></a>
</p>

<p align="center">
  <a href="https://markhuang.ai/docs/dense-mem">交互式文档</a> ·
  <a href="https://markhuang.ai/docs/dense-mem/guides/quick-start">部署指南</a> ·
  <a href="https://markhuang.ai/docs/dense-mem/guides/architecture">工作原理</a>
</p>

Dense-Mem 是使用 Streamable HTTP 的独立 HTTP MCP 记忆服务器。AI 客户端决定
记住什么；Dense-Mem 保存精确的 Evidence、来源和生命周期，并在不同对话中检索
当前调用者有权访问的记忆。

PostgreSQL 与 pgvector 是唯一持久权威。Redis 只负责协调：单节点部署可以使用
进程内协调；多实例部署需要 Redis 或等效的分布式协调实现。

## 在线体验

[打开在线演示](https://demo-dense-mem.markhuang.ai)，创建临时隔离团队，
用一次性测试数据体验记忆流程，再决定如何自行部署。

<p align="center">
  <a href="https://youtu.be/pmoCIWFI8tg">
    <img src="assets/beta-invite.jpg" width="480" alt="首批内测邀请该发给全部 240 家工作室，还是只发给 12 家？" /><br />
    在 YouTube 观看演示（英语，1 分 01 秒）
  </a>
</p>

## 为什么使用 Dense-Mem

- **保留原文。** 精确 Evidence 保留 occurrence、source revision、来源和只追加的
  生命周期历史。
- **明确访问权限。** 私有记忆与团队共享记忆有显式目标；共享可见性不会授予修改
  其他 owner 的 Evidence 的权限。
- **追踪历史。** Recall 返回有效 Evidence，Trace 解释来源；更正和撤回保留历史链路。
- **组织而不制造事实。** 派生主题帮助发现内容，Evidence 始终是规范记忆。

[Using Dense-Mem](https://markhuang.ai/docs/dense-mem/guides/using-dense-mem)
介绍记忆使用流程；[Architecture](https://markhuang.ai/docs/dense-mem/guides/architecture)
解释系统设计。

## 快速开始

全新安装需要 Docker Compose 和 OpenSSL。请在当前版本的干净源码目录中构建配套镜像，
然后在新的部署目录中创建私有配置文件。每次安装都应使用独立的新目录。

```bash
export DENSE_MEM_IMAGE="dense-mem:$(git rev-parse --short HEAD)"
docker build --target production -t "$DENSE_MEM_IMAGE" .
umask 077
mkdir -m 700 ../dense-mem-local || exit 1
cp examples/docker-compose.config-v2.yml ../dense-mem-local/compose.yaml
cp examples/config.example.yaml ../dense-mem-local/config.yaml
cd ../dense-mem-local
openssl rand -hex 32 > postgres.password
${EDITOR:-vi} config.yaml
```

按 `config.yaml` 中的嵌套结构填写随机生成的高强度 `control.portal_token` 和模型服务的
`ai.embedding.api_key`。检查 `ai.verifier.model`，同时确认嵌入服务地址、模型和向量维度。
请保留数据库密码文件，重启时继续使用同一镜像标签。

容器内的非 root 用户需要读取配置文件。请先参考[权限设置](examples/README.md#yaml-startup-configuration)。
如果读取检查失败，请先修复权限再启动。

```bash
export POSTGRES_PASSWORD="$(cat postgres.password)"
docker compose config --quiet
docker compose run --rm --no-deps --entrypoint sh server -ec 'test -r /etc/dense-mem/config.yaml'
docker compose up -d --wait
curl -fsS http://127.0.0.1:8080/ready
```

服务启动时会执行数据库迁移。修改已有数据库前，请阅读
[Operations Runbook](https://markhuang.ai/docs/dense-mem/guides/operations-runbook)。

## 连接 AI 客户端

1. 使用 `control.portal_token` 打开私有控制门户 `http://127.0.0.1:8090/`，
   创建团队，再创建该团队的第一个 credential。
2. 在本机客户端填写
   `http://127.0.0.1:8080/mcp`，并使用团队 API 密钥作为 Bearer 凭据。

如果部署的版本已将公开地址合并为一个配置项，请在 **Settings → SSO runtime** 中，
将 **Public base URL** 设为客户端可以访问的地址。打开用户门户 `/ui`，
在 **Connect** 中复制 `<base>/mcp`，粘贴到客户端。使用内置 OAuth 时，
在浏览器中输入团队 API 密钥即可选定该团队，也可以通过公司 SSO 登录后选择一个团队。
确认后，浏览器会返回客户端。[MCP 客户端指南](https://markhuang.ai/docs/dense-mem/guides/mcp-clients)

控制监听端口应保持私有。配置的托管模型 provider 可能接收 Evidence 和查询；
如需让这些流量留在自己的基础设施内，请使用自行托管的 provider。外部记忆自动化
统一使用 `/mcp`。

## 文档导航

| 目标 | 指南 |
| --- | --- |
| 了解记忆工作原理 | [记忆流程演示](https://markhuang.ai/docs/dense-mem/learn/atlas) · [Using Dense-Mem](https://markhuang.ai/docs/dense-mem/guides/using-dense-mem) |
| 配置与运维 | [Configuration](https://markhuang.ai/docs/dense-mem/guides/configuration) · [Operations](https://markhuang.ai/docs/dense-mem/guides/operations-runbook) |
| 选择部署示例 | [Examples](examples/README.md) · [Grafana](examples/grafana/README.md) |
| 集成客户端 | [Python / ADK / LangChain](packages/python/README.md) · [stdio MCP proxy](packages/mcp-proxy/README.md) |
| 开发与测试 | [Scripts](scripts/README.md) · [Evaluation](tests/eval/README.md) · [ADRs](adr/) |

文档站提供交互式流程演示和详细参考。与仓库文件配套的操作说明放在对应目录的 README。
行为变更应关联以 `docs-source` 为目标分支的配套 PR，或说明文档站为何无需更新。

Dense-Mem 也是这篇研究预印本的一部分：
[Governed Enterprise AI Memory Beyond RAG: From Vector Retrieval to Permissioned
Knowledge Graphs](https://zenodo.org/records/21403316)。

## License

[Apache-2.0](LICENSE)
