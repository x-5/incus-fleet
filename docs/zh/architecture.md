# 架构

[English](../en/architecture.md) | **简体中文**

Incus Fleet 是一个近乎无状态的控制平面，位于两个或更多相互独立的 Incus 集群之前。它通过单一的 UI 和 API 提供清单、健康状态、生命周期操作、共享运维资产、资源监控以及一键跨集群迁移。

## 目标

- 在不把多个集群合并为一个 Incus 集群的前提下，管理相互独立的 Incus 集群。
- 为运维人员提供统一的 UI/API，用于清单、健康状态、生命周期操作和迁移。
- 跨集群管理镜像与 ISO 安装镜像，包括一键分发。
- 将可复用的 SSH 密钥与脚本集中存放，并支持批量应用。
- 在集群之间移动或复制容器与虚拟机，失败时回滚。
- 每次部署只需一个 Go 二进制文件加一个小型 SQLite 数据库。
- 允许随时间推移新增集群，而无需重新设计控制平面。

## 非目标

- 跨站点的 Incus 集群成员关系。
- 集群之间的复制、互为备份或自动故障转移。
- 容器在线迁移。容器在复制文件系统期间会被停止。
- 强制控制平面集群化。单节点部署直接运行在本地 SQLite 文件上，无需外部数据库；通过 rqlite 或 PostgreSQL 实现多实例高可用是可选项。

## 运行时拓扑

```mermaid
flowchart LR
    client["浏览器 / API 客户端"]
    caddy["Caddy<br/>TLS · 负载均衡"]
    client --> caddy

    subgraph apps["应用层 · 单实例或高可用实例"]
        direction TB
        appA["incus-fleet<br/>@ 主机 A<br/>HTTP :8080<br/>SQLite / rqlite / PostgreSQL"]
        appB["incus-fleet<br/>@ 主机 B<br/>HTTP :8080<br/>SQLite / rqlite / PostgreSQL"]
    end

    subgraph clusters["Incus 集群"]
        direction TB
        c1["c1<br/>API :8443 · 存储 /srv"]
        c2["c2<br/>API :8443 · 存储 /srv"]
        c1 ~~~ c2
    end

    caddy --> apps
    apps -->|HTTPS · 客户端证书| clusters
```

每个应用实例都会连接到所有已配置的 Incus 集群。使用本地 SQLite 时，应用实例之间不共享状态，Caddy 将每个浏览器固定到同一个应用实例（参见[粘性会话](#粘性会话)）。使用共享数据库（`rqlite` 或 `PostgreSQL`）时，会话、用户、Token、资产和任务记录在实例之间共享；启用可选的 Raft 中心 mesh（`mesh.enabled`）后，中心实例还会通过 `control_address` 复制 agent 连接归属并中继 agent 任务。

## 组件

| 包 | 职责 |
| --- | --- |
| `cmd/incus-fleet` | 参数解析、配置加载、结构化日志、信号处理 |
| `internal/config` | YAML 解析、环境变量覆盖、默认值、校验、证书文件检查 |
| `internal/clusters` | 连接 Incus 端点、维护使用固定证书的客户端、构建健康摘要、重新连接 |
| `internal/bootstrap` | 签名的 Incus bootstrap spec 与签名校验 |
| `internal/incusbootstrap` | join/init Incus preseed 渲染 |
| `internal/hostops` | 类型化的主机操作接口与后端选择 |
| `internal/nodeaccess` | 为集群成员解析本地、agent 或 SSH 主机操作器 |
| `internal/nodejoin` | 通过 SSH 为新成员安装 Incus 并加入集群 |
| `internal/instances` | 清单、生命周期、镜像、ISO、SPICE、文件、快照以及客户机操作 |
| `internal/console` | 基于 QMP Unix socket 的图形控制台（帧缓冲截图与键鼠输入） |
| `internal/assets` | 共享的 SSH 密钥/脚本库，以及按实例批量执行 |
| `internal/migrations` | 校验迁移请求、持久化任务、执行复制/移动、回滚与客户机 DHCP 续约 |
| `internal/agentgw` | 主机 agent 的 mTLS WebSocket 网关、注册、证书生命周期与任务派发 |
| `internal/telemetry` | 宿主机/cgroup/eBPF 指标的有界内存环形缓冲与 JSON/Prometheus/CSV 导出 |
| `internal/taskrunner` | 基于租约的后台主机任务 dispatcher，支持续租与 owner fencing |
| `internal/mesh` | 可选 Raft 中心 mesh，提供 leader 选举与复制的 agent 连接归属 |
| `internal/plugin` | 插件清单注册表、持久化 wiring 覆写与事件 webhook |
| `internal/plugininstall` | 支持检查点与回滚的插件一键安装编排器 |
| `internal/store` | SQLite、rqlite 与 PostgreSQL 持久化及版本化 schema 迁移 |
| `internal/auth` | 本地 bcrypt 用户、RBAC（`admin`/`operator`/`viewer`）、细粒度 API Token、引导 token 与内存/数据库会话 |
| `internal/httpapi` | REST 路由、会话/RBAC 与作用域 API Token 中间件、同源插件反代、错误映射、安全响应头、SPA 回退 |
| `internal/app` | 依赖装配、HTTP/agent 服务器生命周期、后台循环与优雅关闭 |
| `web` | 内嵌的 Vue 3 SPA |

## 启动顺序

1. 解析 CLI 参数（`-config`、`-version`、`-check`）。
2. 加载 YAML，应用 `INCUS_FLEET_*` 环境变量覆盖与默认值，并执行校验。
3. 确认引用的证书文件存在。
4. 打开数据库（`sqlite`、`rqlite` 或 `postgres`），按版本执行 schema 迁移。
5. 把归属于当前实例（或早期无 owner 记录）的非终态迁移任务标记为失败（`MarkInterrupted`），不影响共享数据库上由其他中心实例持有的在途任务。
6. 使用固定客户端证书连接已配置的 Incus 端点（并恢复运行时注册的集群）；若配置了引导管理员凭据且尚无本地用户，则初始化首个管理员账号；同时恢复已安装插件与已批准的 wiring 覆写。
7. 构建 HTTP handler，提供内嵌的 SPA 与 API，并按需启动 mTLS agent gateway（`agent.listen`）、Raft 中心 mesh（`mesh.enabled`）、HA 任务 dispatcher（`ha.enabled`）以及定期会话清理循环。
8. 收到 `SIGINT`/`SIGTERM` 时，停止接收请求，关闭 HTTP 与 agent 服务器，等待在途迁移 goroutine 结束（`migrations.Wait()`），关闭 remote-write spooler、mesh 与集群连接，最后关闭数据库。

## 集群连接

- 每个集群都有自己的 `tls_cert` + `tls_key` 客户端证书，以及可选的 `tls_server_cert` 用于校验服务端。
- 运行中的服务从不使用信任令牌。证书需提前加入 Incus 信任库（`incus config trust add-certificate`）。
- 端点必须是 `https://` URL；结尾斜杠会被规范化。
- 连接失败不会导致进程退出。该集群会被标记为离线并附带错误信息，`POST /api/v1/clusters/{name}/reconnect` 可重新连接。
- 管理器只向调用方暴露一个精简的客户端接口，内部保留完整的 Incus 客户端供需要它的操作使用（尤其是 `CopyInstance`）。

## 清单

`instances.List` 针对单个集群调用 `GetInstancesFull`，并把每条记录转换为摘要。`ListAll` 遍历已配置的集群，因此目前只要有一个集群离线，整个请求就会失败（集群仪表盘仍会显示各集群的健康状态）。

摘要包含状态、类型、节点、项目、地址、内存、进程数、时间戳、存储池，以及该实例是否支持有状态/在线迁移。详情请求会额外返回客户机操作系统信息、选定的配置、设备和实时状态，同时避免返回无界或敏感的配置映射。

## 生命周期操作

从 HTTP 调用方的角度看，所有生命周期操作都是同步的，并受超时约束：

- **状态变更**：通过 Incus 状态 API 执行启动、停止和重启。停止/重启支持强制标志。
- **创建/克隆/重建**：从本地镜像创建，可选指定 CPU、内存、根磁盘、网络和静态地址；在集群内克隆；用另一个镜像重建已停止实例的根磁盘。重建不会改动数据卷。
- **快照**：创建（可选带状态）、恢复和删除。
- **设备**：挂载磁盘（自定义卷或宿主机路径）与网卡；按设备名卸载。
- **文件**：在客户机内列出、下载、上传、创建目录和删除文件。
- **客户机操作**：运行脚本、设置密码或注入 SSH 密钥。负载通过 stdin 传输，绝不作为进程参数。
- **镜像**：导入本地 tar 包，通过直接的 Incus 传输分发到另一个集群，刷新缓存的镜像，以及删除镜像。
- **ISO 安装镜像**：将 ISO 文件作为自定义卷上传，用它启动空白虚拟机，以及删除该卷。
- **控制台**：exec 与串行终端、基于 QMP Unix socket 的 Web 图形控制台（经宿主机运维通道采集帧缓冲截图并注入键鼠输入，不暴露网络监听）、Incus VGA 控制台，以及按通道划分的 SPICE websocket 桥接。受管的 SPICE 监听仅绑定回环地址（`127.0.0.1`），不再监听集群业务网卡，避免无认证网络暴露。

## 资源监控

宿主机 CPU、内存、存储和实例数量来自 Incus 集群资源 API。单实例指标来自实时实例状态 API：CPU 时间、内存使用量与峰值、各挂载点的磁盘占用，以及各网卡的流量计数。前端每 3 秒采样一次，并通过计数器差值推算速率。

可选主机 agent 每 10 秒上报主机遥测。中心把它保存在有界内存环形缓冲（360 个点，1 小时），并注入 `cluster`、`member`、`agent_id` 标签。`GET /api/v1/metrics/query|snapshot|export` 提供 JSON、Prometheus text 和 CSV；指标不写入控制面数据库。

agent 无需额外权限即可采集 cgroup v2 容器指标（VM 只做宿主侧 cgroup 指标）。可选 eBPF 增加主机
TCP 重传/OOM 计数、按 cgroup 归因的重传/OOM 计数，以及 per-cgroup block 延迟直方图。sockops 在
进程上下文维护 IPv4/IPv6 flow→cgroup 映射，使 softirq 中的重传 tracepoint 仍能找到所属容器。
sockops 使用 `BPF_F_ALLOW_MULTI` 挂载，不会替换已有程序。OOM tracepoint 通过
`bpf_task_from_pid` 和 CO-RE 读取 task/cgroup 路径，精确归因 root 上下文的全局 OOM；没有这些
kfunc 的内核保留 ring-buffer `/proc` 回退。cgroup id
通过每个 cgroup 目录的内核 file handle 解析，包含嵌套 systemd cgroup。对象、BTF 或权限缺失时
记录原因并回退 procfs/cgroup。

启用外部指标后，中心还会通过有界重试队列把标准化后的 series 转发到 Prometheus 或
VictoriaMetrics remote write 端点，并代理 PromQL range 查询供 UI 使用。
`GET /api/v1/sd/agents` 使用独立 token 提供 HTTP 服务发现：默认 `proxy` 模式下 Prometheus 抓取
中心为每个在线 agent 提供的代理端点（`/api/v1/agents/{id}/metrics/prometheus`）；在 `direct`
模式（`metrics.http_sd.mode: direct`）下，agent 通过 `--metrics-listen` 运行带 Bearer 认证的
`/metrics` 监听并在 facts 中上报 `metrics_address`，供 Prometheus 直接抓取。

## 主机操作

主机网络和节点准备操作通过类型化的 `hostops.Operator` 执行，由 resolver 选择后端。
`node_access.mode` 可选 `auto`（默认）、`agent`、`ssh` 或 `local`。fleet 所在主机始终走本地；
远程成员优先使用在线 agent，否则在配置了 SSH 时走 SSH。读操作可以回退 SSH；变更操作只有在
`node_access.ssh_write_fallback=true` 时才回退（对于尚未部署 agent 的旧部署，默认是 true）。

Linux 上 helper 通过原生 netlink 应用链路状态、静态地址和 fleet 路由；非 Linux 开发/测试仍用命令
后端，持久化仍交给检测到的管理器。resolver 对远程成员优先使用在线 agent，因此节点网络页面会
自动走 agent，只有配置允许时才回退 SSH。

每个变更都会持久化为 `host_task`（含状态事件）和一条 `host_audit`，记录 actor、来源 IP、
backend、action、plan hash、result 和时间戳。`unknown` 表示执行器失联，但操作可能已经完成，
不会被当作失败。Wi-Fi 密码、SSH/sudo 密码、Incus join token 和私钥永远不会存储。交互式 HTTP
主机变更同步执行并记录不带租约的 `host_task`（`lease_owner = ''`、`lease_until = 0`）；持久化
异步任务（`POST /api/v1/tasks`、入队的 agent 操作与插件安装）则使用 `queued`、`dispatched` 与
带租约的 `running` 状态，由后台 dispatcher 执行。

`GET /api/v1/tasks`、`POST /api/v1/tasks`、`GET /api/v1/tasks/{id}` 和 `GET /api/v1/audit`
提供任务队列与审计记录查询。

## 主机 agent

可选的 Rust agent 是类型化的主机执行器，不是 Incus 代理。它用一次性 token 注册，从中心 CA
获取客户端证书，并向独立的 agent gateway（`agent.listen`，默认 `:8444`）建立出站 mTLS
WebSocket。浏览器 API 负责创建注册 token，并通过 `GET /api/v1/agents/{id}/snapshot` 派发只读
`nodenet.snapshot` 任务。

协议是 protobuf `incusfleet.agent.v1`（`api/agent/v1/agent.proto`），同时生成 Go 和 Rust 类型。
agent 发送 Hello、Facts 和 Heartbeat；中心发送任务和心跳确认。agent 上报 facts 和基于
`ip -j` 的网络快照，并可经短生命周期特权 helper 执行允许列表内的链路/地址/路由/防火墙/Wi-Fi
变更。helper 校验 JSON 契约，按 task ID 记录回滚快照，并通过检测到的管理器（ifupdown、
systemd-networkd、netplan、wicked 或 NetworkManager）持久化地址。Incus 准备是签名的声明式
spec：中心构建 join 或 init preseed，并用 agent CA 私钥签名；helper 验证签名，按需通过发行版
包管理器安装，执行 `incus admin init --preseed`，等待本地 API，并把幂等步骤记录在
`/var/lib/incus-fleet-helper`。agent 同时负责宿主机与 cgroup v2 遥测采集（含可选 eBPF 探针）
以及可选的直连 `/metrics` 监听，详见[资源监控](#资源监控)。

## 中心 mesh

可选 Raft mesh 为 center 提供 leader 选举、fencing term 和复制的 agent 连接归属。任意 center 都可以
领取持久任务，并通过运维配置的 `control_address` 中继给持有 agent WebSocket 的 center。浏览器会话
保存在共享数据库（`rqlite` 或 `PostgreSQL`）中，leader 切换不会让用户登出。使用 3 个投票节点（支持
2 个 center 加 1 个 witness）；失去 quorum 会停止写入，需要按文档执行强制单机恢复，并让其他节点以
learner 身份重新加入。集群连接也支持有序的 `endpoints` 列表和后台故障切换。

## 高可用与生命周期

持久化主机任务带有 `lease_owner`/`lease_until`，通过单条条件 `UPDATE ... WHERE id = (SELECT ...)`
语句原子领取，从而在 SQLite、rqlite（不支持跨语句 SQL 事务）和 PostgreSQL 上保持一致语义。后台
dispatcher（`ha.enabled`，运行 `taskrunner.Runner`，注册处理 `agent.network`、`agent.bootstrap`、
`agent.snapshot` 和 `plugin.install`）领取 `queued`/`dispatched` 任务以及已过期的带租约 `running`
任务（仅回收 `lease_until > 0` 且已过期任务并递增 `attempt`，绝不误抢无租约的同步 HTTP 任务）。
任务运行期间，worker 在后台续租，续租失败或失去租约时立即中止执行，并在状态切换与终态写回时按
`lease_owner` 做 fencing 校验，防止已失权的旧 worker 覆写新 owner 的状态。

中心可以通过 `agent.install` 提供自包含 Linux 安装器：下载 agent 和 helper、校验 SHA-256、写入
CA/sudoers/systemd 资源、用一次性 token 注册并启动服务。这样 agent-first Add node 流程可以在全新
主机上运行，无需手动复制二进制。

agent 证书由中心 CA 签发。管理员可以为 agent 现有公钥签发替换证书，或吊销 agent；gateway 在
连接时检查吊销状态并校验存储的证书指纹。agent 在离过期 30 天内通过 mTLS 自动续期。agent
升级使用 detached Ed25519 签名、`.prev` 备份、`--version` 健康检查，失败时恢复旧二进制，并可
自动重启 systemd 服务。审计记录可导出为 JSONL 或 CSV。

## 共享资产与批量操作

资产库把 SSH 公钥和脚本存放在控制平面数据库中。密钥按内容去重。批量操作复用与单实例维护操作相同的 `instances.RunOps` 路径，因此密钥注入、脚本执行和电源操作在单个或多个实例上表现一致。目标按顺序独立执行；一个失败不会中止其余目标。

## 插件系统

外部服务通过清单规范（`internal/plugin`）与支持检查点和回滚的安装编排器（`internal/plugininstall`）接入，并以受管 Incus 实例的方式部署。经批准的 wiring 覆写（如指标 remote-write/查询后端、日志查询后端、通知接收端等）会持久化到控制平面数据库并在重启后自动恢复。插件 UI 通过 `/plugin-ui/` 同源反向代理提供，服务端强制校验声明的访问角色并执行路径段边界匹配；插件使用细粒度作用域 API Token 访问 Fleet API，并接收签名事件 Webhook。完整规范见 [plugins.md](plugins.md)。

## 迁移流程

迁移请求指定源集群、目标集群、实例、模式（`move` 或 `copy`）、是否包含快照，以及是否启动目标（`auto_start`，默认 `true`）。

### 预检（同步）

`Submit` 会在创建任务之前拒绝无效请求：

- 源与目标必须不同，且已知/已连接；
- 实例必须存在于源集群，且不存在于目标集群；
- 模式必须是 `move` 或 `copy`；
- `live` 要求 `mode=move`；
- 在线模式要求虚拟机正在运行且 `migration.stateful=true`；
- 源根磁盘所在的存储池必须存在于目标集群。

进程内的按实例锁（`source/instance`）配合数据库查询（`FindActiveMigration`），可在共享数据库的多个中心实例之间防止对同一实例并发发起迁移。

### 执行（异步，默认超时 6 小时）

1. `preflight` —— 状态持久化为已校验。
2. 若源正在运行且迁移不是在线迁移：`stopping` —— 停止源，超时 300 秒。
3. `transferring` —— 目标使用源的完整 Incus 客户端以 `pull` 模式调用 `CopyInstance`，然后等待远程操作完成。在线虚拟机在运行状态下传输内存与状态。
4. `verifying` —— 在线迁移会在启动目标之前停止源。
5. `starting` —— 当迁移为在线迁移，或源原本在运行且 `auto_start` 为 true 时，启动目标。
6. 对于 `move`，删除源实例（`verifying` / "removing source"），随后尽力在客户机内执行 DHCP 租约续约（`NetworkFixer`，支持 `dhclient`、`udhcpc`、`systemd-networkd` 和 `NetworkManager`），让跨子网移动的客户机立即获取目标子网地址；若客户机使用静态地址或缺少受支持的 DHCP 工具，则仅记录日志而不令迁移失败。对于 `copy`，若源原本已停止，则重新启动它。
7. `done` —— 进度为 "complete"。

```mermaid
stateDiagram-v2
    [*] --> pending
    pending --> preflight
    preflight --> stopping: 源在运行且非在线迁移
    preflight --> transferring: 在线迁移或源已停止
    stopping --> transferring
    transferring --> verifying
    verifying --> starting: 需要启动目标
    verifying --> done: 无需启动
    starting --> done
    preflight --> failed
    stopping --> failed
    transferring --> failed
    verifying --> failed
    starting --> failed
    preflight --> canceled
    stopping --> canceled
    transferring --> canceled
    verifying --> canceled
    starting --> canceled
    failed --> [*]
    canceled --> [*]
    done --> [*]
```

`stopping` 与 `starting` 是条件阶段；`progress` 保存人类可读的阶段名，成功 `move` 后的源删除与客户机网络恢复也包含在内。

### 回滚规则

- 若源原本已停止且复制失败（或在复制完成前被取消），则重新启动源。
- 若 `move` 在复制完成之后、删除源之前失败，则不会重启源（目标端副本已存在；保留哪一份由运维人员决定）。
- 若复制成功但删除源失败，迁移会被标记为失败，但两份副本都会保留；源不会被重启。
- 进程崩溃会使任务停留在非终态；该所属实例下次启动时会把归属于自己的中断任务标记为失败（`MarkInterrupted` 按 `owner` 过滤）。系统不会尝试自动清理。
- 终态（`done`、`failed`、`canceled`）在存储层具有单调性保护（`UpdateMigration` 拒绝覆写已终态记录），避免迟到的异步进度回调复活已结束的任务。

### 状态值

`pending`、`preflight`、`stopping`、`transferring`、`starting`、`verifying`、`done`、`failed`、`canceled`。进度文本是一个简短的阶段标签；当 Incus 提供时还会附带传输元数据。

## 持久化

三种数据库驱动共用同一套 `SQLStore` API（`internal/store`）和版本化 `schema_migrations`：`sqlite`（默认）、`rqlite`（基于 HTTP/Raft 的分布式 SQLite）与 `postgres`（`pgx`）。

持久化表包括：

- **运维与资产**：`migrations`（含 `owner`）、`keystones`、`scripts`、`answer_profiles`、`registered_clusters`、`cluster_display_names`、`overlay_networks`。
- **认证与会话**：`users`、`sessions`（用于 `rqlite`/`postgres` 或启用 mesh 时）、`api_tokens`。
- **主机 agent 与任务**：`agents`、`enrollment_tokens`、`agent_certs`、`host_tasks`、`host_task_events`、`host_audit`。
- **插件**：`installed_plugins`、`plugin_wiring`、`plugin_config`、`plugin_events`、`plugin_health`。

集群摘要、实例清单和 1 小时遥测环形缓冲保存在内存中；浏览器会话仅在单节点 SQLite 部署中保存在内存中。

- SQLite 使用 WAL 和单连接，使内存测试数据库保持一致。
- rqlite 通过 HTTP 执行 SQLite SQL，不支持跨语句 SQL 事务；原子任务领取使用单条条件语句。
- PostgreSQL 使用 `pgx`，并把 `?` 占位符重绑为 `$n`。
- 时间戳以 Unix 纳秒存储。
- 相同的公钥使用由内容派生的 id，因此重复存储同一个密钥是空操作。

迁移历史属于运维数据，而不是集群状态的权威来源。丢失它不会丢失实例。本地账号、API Token、运行时注册集群、插件状态以及密钥/脚本/应答模板库应纳入数据库备份。

## 认证与会话

- **本地账号与 RBAC**：本地用户持久化在 `users` 表中，密码使用 bcrypt 哈希（至少 8 位），支持 `admin`、`operator`、`viewer` 三种角色。登录实施按 IP 限流、连续失败临时锁定（默认 5 次失败锁定 15 分钟），并对不存在的用户名执行虚拟哈希校验以避免时间侧信道泄漏。
- **引导初始化**：全新部署可通过 `INCUS_FLEET_BOOTSTRAP_ADMIN_USERNAME` 与 `INCUS_FLEET_BOOTSTRAP_ADMIN_PASSWORD` 在启动时自动创建首个本地管理员，或使用可选的共享引导 token（`server.auth_token` / `INCUS_FLEET_AUTH_TOKEN`，恒定时间比对）登录。一旦存在任意本地账号，共享引导 token 会自动失效。
- **浏览器会话**：`POST /api/v1/auth/login` 创建随机的 32 字节会话 ID（TTL 为 12 小时）并下发 `incus_fleet_session` Cookie（`HttpOnly`、`SameSite=Lax`，路径 `/`）。当请求使用 TLS 或来自回环/私有网段反向代理的 `X-Forwarded-Proto: https` 时标记为 `Secure`，既能识别 Caddy 终止 TLS，也不影响纯 HTTP 内网测试。登出会删除会话并令 Cookie 过期；`GET /api/v1/auth/sessions` 可查看当前活跃会话，管理员可通过 `POST /api/v1/users/{id}/sessions/revoke` 吊销指定用户的全部会话。
- **会话存储**：单节点 SQLite 将会话保存在进程内存中；共享数据库（`rqlite` 或 `PostgreSQL`）与 mesh 部署将会话持久化在 `sessions` 表中，并每 10 分钟清理一次过期会话。
- **细粒度作用域 API Token**：自动化客户端和已安装插件通过 `Authorization: Bearer <token>` 使用作用域 API Token（`internal/auth/tokens.go`，落盘仅存 SHA-256 哈希，明文仅在创建时返回一次）。Token 携带细粒度资源作用域（如 `read:clusters`、`write:instances`、`read:metrics`、`manage:plugins`，其中 `write:<resource>` 隐含 `read:<resource>`），并在核心 API 路由上强制校验。非管理员账号仅可查看、签发与吊销归属自己的 Token，且不能签发超出自身权限的作用域。
- **插件 UI 反向代理**：`/plugin-ui/` 路由在服务端同时校验 `read:plugins` 与插件声明的最低访问角色（`viewer`/`operator`/`admin`），并执行路径段边界匹配。

### 粘性会话

仅单节点 SQLite 部署把会话保存在单进程内存中，需要 Caddy 使用粘性会话（`lb_policy cookie`）。当多个中心实例共享 `rqlite` 或 `PostgreSQL`（或启用中心 mesh）时，浏览器会话存于共享数据库，任意实例都能响应浏览器请求，故障切换不会导致用户登出。使用 Bearer API Token 的 API 客户端从不需要粘性。

## 前端

- Vue 3 composition API、TypeScript strict mode、Vite、Pinia、Element Plus。
- `createFleetRouter(history)` 是一个工厂函数，便于测试使用 memory history；默认导出使用 `createWebHistory`。
- 路由在初始化时建立一次会话，并守护受保护的路由，同时把请求的路径保留在 `?redirect=` 中。
- API 客户端是 `fetch` 的类型化封装，带有 `ApiError` 信封解析器，以及用于清除认证状态的未授权钩子。
- 视图仅在任务处于活动状态时轮询迁移状态。实例监控标签页在打开期间每 3 秒采样一次实时指标。
- UI 通过 `vue-i18n` 支持双语（英语与简体中文）；选择保存在浏览器中并立即生效。
- 生产资源通过 `//go:embed all:dist` 内嵌；handler 从 `dist` 提供文件，对带哈希的资源使用不可变缓存，并对 SPA 路由回退到 `index.html`。

## 安全响应头

HTTP handler 设置 `X-Content-Type-Options: nosniff`、`X-Frame-Options: SAMEORIGIN`（允许同源插件 UI iframe 嵌入，同时禁止跨源嵌入）、`Referrer-Policy: same-origin`、`Strict-Transport-Security: max-age=31536000; includeSubDomains` 以及带 `frame-ancestors 'self'` 的严格 CSP。JSON 错误响应绝不包含堆栈信息。对于 5xx 响应，底层错误文本会返回给调用方，同时完整错误与请求上下文也会记录在服务端日志中。

## 扩展与横向扩容

- 要新增集群，添加包含端点与证书的配置项（或通过 UI/API 在运行时注册），在该集群上信任证书并按需重连即可，无需建立跨站点的 Incus 集群成员关系。
- 要向 Incus 集群新增节点，使用常规 Incus 集群加入流程（或 agent-first 新增节点流程），控制平面无需改动。
- 要新增应用实例，在另一台主机上部署相同的二进制/配置形态并将其加入 Caddy 上游池。使用 SQLite 时各实例保持独立；将多个实例指向共享的 `rqlite` 集群或 `PostgreSQL` 数据库即可共享用户、会话、API Token、资产、插件状态、主机任务租约与迁移记录（还可启用可选 Raft mesh 以复制 agent 归属并中继任务）。
- 迁移去重由进程内锁（`source/instance`）加数据库 `FindActiveMigration` 共同完成，可在共享数据库的多个中心之间阻止重复迁移（Incus 自身也会拒绝冲突操作）。迁移任务仍在提交它的中心进程内执行，崩溃后不会自动续传；重启时 `MarkInterrupted` 仅将归属于该实例的任务标为失败。

## 可观测性

- 通过 `log/slog` 向 stdout 输出结构化 JSON 日志。
- 请求日志包含方法、路径、状态码、字节数和耗时；非 GET 或失败的请求以 info 级别记录，成功的 GET 以 debug 级别记录。
- `GET /api/v1/healthz`（无需认证）返回状态、版本和时间，供负载均衡器使用。
- `GET /api/v1/version` 返回构建版本。
