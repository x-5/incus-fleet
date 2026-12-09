# Incus Fleet

[![CI](https://github.com/mickeyzzc/incus-fleet/actions/workflows/ci.yml/badge.svg)](https://github.com/mickeyzzc/incus-fleet/actions/workflows/ci.yml)
[![Release](https://github.com/mickeyzzc/incus-fleet/actions/workflows/release.yml/badge.svg)](https://github.com/mickeyzzc/incus-fleet/actions/workflows/release.yml)
[![Latest release](https://img.shields.io/github/v/release/mickeyzzc/incus-fleet)](https://github.com/mickeyzzc/incus-fleet/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/mickeyzzc/incus-fleet.svg)](https://pkg.go.dev/github.com/mickeyzzc/incus-fleet)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go)](https://go.dev/)
[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](../../LICENSE)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](CONTRIBUTING.zh-CN.md)

[English](../../README.md) | **简体中文**

自托管的控制平面：用一个 UI 和一套 API 管理多个相互独立的
[Incus](https://linuxcontainers.org/incus/) 集群。实例可在集群之间一键复制或迁移，
有状态虚拟机支持在线迁移。

![Incus Fleet 仪表盘：两个集群与宿主机资源利用率](images/05-dashboard-resources.png)

*截图为简体中文界面；界面支持中英双语，可在语言切换器中切换。*

## 功能

- 集群总览：在线状态、成员、存储、宿主机 CPU/内存与实例数量
- 容器与虚拟机清单，详情抽屉与实时资源监控
- 跨集群 `move` / `copy` 迁移，可选携带快照
- 运行中虚拟机在线迁移（要求 `migration.stateful=true`）
- 迁移失败或中断时自动恢复源实例运行
- 镜像导入、一键分发到其他集群、缓存镜像刷新
- ISO 安装镜像上传与空白虚拟机启动，用于手动安装系统
- 浏览器内的 Exec 终端、串行控制台、基于 QMP 的 Web 图形控制台与 SPICE 远程桌面
- 客户机文件管理、设备挂载、快照、克隆、重建、密码/密钥注入
- 共享 SSH 公钥与脚本库，支持跨集群批量执行
- 默认 SQLite；多实例部署可选 rqlite 或 PostgreSQL
- 单个 Go 二进制，内嵌 Vue UI
- 本地用户管理（bcrypt）、RBAC（`admin`/`operator`/`viewer`）、细粒度作用域 API Token 与
  HttpOnly 会话管理（单节点 SQLite 存于内存，rqlite/PostgreSQL 或 mesh 部署存于数据库）
- 每个部署使用独立客户端证书连接集群
- 插件系统：支持基于清单的插件目录、一键部署为 Incus 实例、持久化 wiring 覆写、同源反向代理、
  细粒度 API Token 与事件 Webhook
- 可选 Rust 主机 agent（alpha）：一次性注册、mTLS WebSocket、facts/心跳，并可通过短生命周期特权 helper 执行允许列表内的主机网络变更和签名 Incus 引导
- Agent 主机与 cgroup v2 实例指标、可选 eBPF 计数器、中心 1 小时缓冲、JSON/Prometheus/CSV 导出、Prometheus/VictoriaMetrics remote write 与查询代理、HTTP SD、数据库任务 lease、证书轮换/吊销、签名 agent 升级、审计导出、原生 netlink 写入、
agent 后端节点网络路由、一条命令完成 agent 安装的 agent-first 上线、带可选 Raft mesh 的 HA 任务 dispatcher、
证书自动续期和 agent 指标直连抓取

> 在线迁移会保留客户机网络状态。跨集群移动后，Incus Fleet 会尽力在客户机内自动续约
> DHCP；若两个集群使用不同网段且客户机缺少受支持的 DHCP 客户端（或使用静态地址），请
> 在迁移后更新客户机网络配置（或让两个集群使用相同网段）。

## 架构概览

```mermaid
flowchart LR
    client["浏览器 / API 客户端"]
    caddy["Caddy<br/>TLS · 会话粘滞"]
    appA["incus-fleet<br/>服务器 A"]
    appB["incus-fleet<br/>服务器 B"]
    c1["Incus 集群 c1"]
    c2["Incus 集群 c2"]

    client --> caddy
    caddy --> appA
    caddy --> appB
    appA --> c1
    appA --> c2
    appB --> c1
    appB --> c2
```

两个应用实例彼此独立。每个实例都通过网络连接两个 Incus 集群，并通过 Incus API
驱动迁移。`c1` 与 `c2` 之间不存在应用层集群成员关系、共享数据库或互为备份关系。

组件、迁移流程和失败语义见 [docs/zh/architecture.md](architecture.md)。

## 环境要求

- Go 1.27 或更新版本
- Bun 1.4 或更新版本（前端）
- Rust 1.99 或更新版本（可选主机 agent）
- 两个或更多可通过 HTTPS 访问的 Incus 集群
- 被每个集群信任的客户端证书
- SQLite（默认）、rqlite 或 PostgreSQL

## 快速开始

```bash
make deps
make build
./bin/incus-fleet -version
```

生成客户端证书，在每个集群上信任它，然后写入配置：

```bash
scripts/gen-client-cert.sh incus-fleet ~/.config/incus-fleet/certs
incus config trust add-certificate ~/.config/incus-fleet/certs/incus-fleet.crt --name incus-fleet
install -m 600 deploy/examples/config.sqlite.yaml config.local.yaml
$EDITOR config.local.yaml
INCUS_FLEET_AUTH_TOKEN="$(openssl rand -hex 32)" ./bin/incus-fleet -config config.local.yaml -check
INCUS_FLEET_AUTH_TOKEN="..." ./bin/incus-fleet -config config.local.yaml
```

打开 `http://127.0.0.1:8080`，使用引导 token 登录以创建首个本地管理员账号（也可通过设置
`INCUS_FLEET_BOOTSTRAP_ADMIN_USERNAME` 与 `INCUS_FLEET_BOOTSTRAP_ADMIN_PASSWORD` 在启动时自动
初始化）。首个本地账号创建后，引导 token 会自动失效。

配置参考与完整部署步骤见 [docs/zh/deployment.md](deployment.md)。
HTTP API 见 [docs/zh/api.md](api.md)，日常操作见
[用户手册](user-guide.md)。

## 界面截图

集群详情展示宿主机容量、存储池与实例状态:

![集群资源利用率](images/06-cluster-resources.png)

实例抽屉每 3 秒刷新一次 CPU、内存、磁盘与网络监控:

![实例监控面板](images/07-metrics-panel.png)

## 文档

| 文档 | English | 简体中文 |
| --- | --- | --- |
| 用户手册 | [docs/en/user-guide.md](../en/user-guide.md) | [docs/zh/user-guide.md](user-guide.md) |
| Debian 测试机部署实战 | [docs/en/debian-vm-oldpc.md](../en/debian-vm-oldpc.md) | [docs/zh/debian-vm-oldpc.md](debian-vm-oldpc.md) |
| 插件系统 | [docs/en/plugins.md](../en/plugins.md) | [docs/zh/plugins.md](plugins.md) |
| 插件一键接入与默认模板 | [docs/en/plugins-one-click.md](../en/plugins-one-click.md) | [docs/zh/plugins-one-click.md](plugins-one-click.md) |
| 服务插件规范与打包 | [docs/en/plugin-spec.md](../en/plugin-spec.md) | [docs/zh/plugin-spec.md](plugin-spec.md) |
| Gitea Actions runner 实战 | [docs/en/case-study-gitea-runner.md](../en/case-study-gitea-runner.md) | [docs/zh/case-study-gitea-runner.md](case-study-gitea-runner.md) |
| 架构 | [docs/en/architecture.md](../en/architecture.md) | [docs/zh/architecture.md](architecture.md) |
| 部署 | [docs/en/deployment.md](../en/deployment.md) | [docs/zh/deployment.md](deployment.md) |
| HTTP API | [docs/en/api.md](../en/api.md) | [docs/zh/api.md](api.md) |
| 路线图 | [docs/en/roadmap.md](../en/roadmap.md) | [docs/zh/roadmap.md](roadmap.md) |
| 工程规范 | [docs/en/standards.md](../en/standards.md) | [docs/zh/standards.md](standards.md) |
| 机密信息处置 | [docs/en/security.md](../en/security.md) | [docs/zh/security.md](security.md) |
| 贡献指南 | [CONTRIBUTING.md](../../CONTRIBUTING.md) | [CONTRIBUTING.zh-CN.md](CONTRIBUTING.zh-CN.md) |
| 安全策略 | [SECURITY.md](../../SECURITY.md) | [SECURITY.zh-CN.md](SECURITY.zh-CN.md) |
| 行为准则 | [CODE_OF_CONDUCT.md](../../CODE_OF_CONDUCT.md) | [CODE_OF_CONDUCT.zh-CN.md](CODE_OF_CONDUCT.zh-CN.md) |
| 变更日志 | [CHANGELOG.md](../../CHANGELOG.md) | [CHANGELOG.zh-CN.md](CHANGELOG.zh-CN.md) |

英文文档为基准版本。中文文档与其镜像对应；行为或操作说明变化时，应在同一次
变更中同步更新两种语言。

## 开发

```bash
make test        # Go + 前端测试
make coverage    # Go >= 90% 门槛，前端 90/90/90/85 门槛
make lint        # go vet、golangci-lint、ESLint
make check       # 格式检查、vet、lint、测试
```

前端开发使用 Vite，API 代理到 `127.0.0.1:8080`：

```bash
cd web && bun run dev
```

编码规范与 TDD 约定见 [docs/zh/standards.md](standards.md)。

## 仓库结构

```
cmd/incus-fleet        中心服务进程入口
cmd/incus-fleet-helper 短生命周期特权主机 helper
api/                   protobuf 定义（主机 agent、Prometheus remote write）
internal/app           服务装配与 HTTP 生命周期
internal/assets        共享公钥/脚本库与批量操作
internal/auth          引导 token、bcrypt 用户、RBAC、细粒度 API token 与会话
internal/clusters      Incus 连接管理与集群摘要
internal/config        YAML 配置加载与校验
internal/console       基于 QMP Unix socket 的图形控制台
internal/httpapi       REST API、插件反代与内嵌 SPA 处理
internal/instances     实例清单、运维、镜像、ISO、SPICE
internal/migrations    迁移编排与回滚
internal/plugin        插件清单注册表、wiring 与事件 webhook
internal/plugininstall 插件一键安装编排器
internal/store         SQLite/rqlite/PostgreSQL 持久化
internal/testutil      Incus API 测试替身
agent/                 可选 Rust 主机 agent 与 eBPF 探针
plugins/               示例插件清单与安装钩子
scripts/               客户端证书生成、打包与私密信息扫描
deploy/                systemd、Caddy 与示例配置
docs/
  en/                  英文文档 + images/（权威版本）
  zh/                  简体中文文档 + images/ + zh-CN 镜像
  local/               仅本地，git 忽略（真实 IP、凭据、笔记）
web/                   Vue 3 + TypeScript + Vite + Element Plus UI
```

## 安全

- 引导 token、用户密码、API token、客户端私钥和数据库凭据都应按机密信息保管。
- 示例配置只包含占位符。
- 集群地址必须使用 HTTPS 和固定客户端证书；不使用信任 token。
- UI 不在浏览器存储中保存凭据；登录通过本地账号凭据（或首个本地账号创建前的引导 token）
  换取 HttpOnly 会话 Cookie，自动化脚本与插件使用细粒度作用域 Bearer API Token 认证
  （落盘仅保存 SHA-256 哈希）。
- Web 图形控制台使用每台虚拟机的 QMP Unix socket（经宿主机运维通道）或 Incus VGA 控制台，
  不暴露网络监听端口；受管的 SPICE 监听已收敛为仅绑定回环地址（`127.0.0.1`），不再监听集群
  业务网卡，并通过经认证的 WebSocket 端点访问。
- 漏洞请按 [SECURITY.zh-CN.md](SECURITY.zh-CN.md) 私下报告。

## 贡献

欢迎提交 Issue 和 Pull Request。开始前请阅读
[CONTRIBUTING.zh-CN.md](CONTRIBUTING.zh-CN.md) 与
[docs/zh/standards.md](standards.md)。所有参与者必须遵守
[行为准则](CODE_OF_CONDUCT.zh-CN.md)。

## 许可证

Copyright (C) 2026 mickeyzzc 及贡献者。

本项目采用 **GNU Affero 通用公共许可证第 3 版**（AGPL-3.0），完整文本见
[LICENSE](../../LICENSE)。

AGPL-3.0 是强著佐权许可证：如果你修改了 Incus Fleet 并通过网络向用户提供服务，
必须向这些用户提供对应的源代码。这样既保持项目开源，也避免闭源的托管衍生版本。
