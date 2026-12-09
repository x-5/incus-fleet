# Architecture

**English** | [简体中文](../zh/architecture.md)

Incus Fleet is a stateless-ish control plane that sits in front of two or more independent
Incus clusters. It provides inventory, health, lifecycle operations, shared operational assets,
resource monitoring, and single-click cross-cluster migration behind one UI and API.

## Goals

- Operate independent Incus clusters without joining them into one Incus cluster.
- Give operators one UI/API for inventory, health, lifecycle operations, and migration.
- Manage images and ISO installers across clusters, including one-click distribution.
- Keep reusable SSH keys and scripts in one place and apply them in batches.
- Move or copy containers and VMs between clusters, with rollback on failure.
- Keep each deployment a single Go binary plus a small SQLite database.
- Allow clusters to be added over time without redesigning the control plane.

## Non-goals

- Incus cluster membership across sites.
- Replication, mutual backup, or automatic failover between clusters.
- Container live migration. Containers are stopped while their filesystem is copied.
- Mandatory control-plane clustering. Single-node deployments run on a local SQLite file with no
  external database; multi-instance HA via rqlite or PostgreSQL is optional.

## Runtime topology

```mermaid
flowchart LR
    client["Browser / API client"]
    caddy["Caddy<br/>TLS · load balancer"]
    client --> caddy

    subgraph apps["App tier · single or HA instances"]
        direction TB
        appA["incus-fleet<br/>@ host A<br/>HTTP :8080<br/>SQLite / rqlite / PostgreSQL"]
        appB["incus-fleet<br/>@ host B<br/>HTTP :8080<br/>SQLite / rqlite / PostgreSQL"]
    end

    subgraph clusters["Incus clusters"]
        direction TB
        c1["c1<br/>API :8443 · storage /srv"]
        c2["c2<br/>API :8443 · storage /srv"]
        c1 ~~~ c2
    end

    caddy --> apps
    apps -->|HTTPS · client cert| clusters
```

Each app instance connects to every configured Incus cluster. With local SQLite, app instances
share no state and Caddy pins each browser to one instance (see
[Sticky sessions](#sticky-sessions)). With a shared database (`rqlite` or `PostgreSQL`), sessions,
users, tokens, assets, and task records are shared across instances; when the optional Raft center
mesh (`mesh.enabled`) is enabled, center instances also replicate agent-connection ownership and
relay agent tasks over `control_address`.

## Components

| Package | Responsibility |
| --- | --- |
| `cmd/incus-fleet` | Flags, config loading, structured logging, signal handling |
| `internal/config` | YAML parsing, environment overrides, defaults, validation, cert file checks |
| `internal/clusters` | Dials Incus endpoints, holds pinned-cert clients, builds health summaries, reconnect |
| `internal/bootstrap` | Signed Incus bootstrap spec and signature verification |
| `internal/incusbootstrap` | Join/init Incus preseed rendering |
| `internal/hostops` | Typed host operation interface and backend selection |
| `internal/nodeaccess` | Resolves the local, agent, or SSH host operator for a cluster member |
| `internal/nodejoin` | SSH-based Incus installation and cluster join for new members |
| `internal/instances` | Inventory, lifecycle, images, ISO, SPICE, files, snapshots, and guest operations |
| `internal/console` | QMP Unix-socket graphical console (framebuffer screenshots and keyboard/pointer input) |
| `internal/assets` | Shared SSH key/script library and per-instance batch execution |
| `internal/migrations` | Validates migration requests, persists tasks, runs copy/move, rollback, guest DHCP renewal |
| `internal/agentgw` | mTLS WebSocket gateway for host agents, enrollment, certificate lifecycle, task dispatch |
| `internal/telemetry` | Bounded in-memory ring buffer for host/cgroup/eBPF metrics and JSON/Prometheus/CSV export |
| `internal/taskrunner` | Leased background host task dispatcher with lease renewal and owner fencing |
| `internal/mesh` | Optional Raft center mesh for leader election and replicated agent ownership |
| `internal/plugin` | Plugin manifest registry, durable wiring overrides, and event webhooks |
| `internal/plugininstall` | Checkpointed one-click plugin install orchestrator |
| `internal/store` | SQLite, rqlite, and PostgreSQL persistence with versioned schema migrations |
| `internal/auth` | Local bcrypt users, RBAC (`admin`/`operator`/`viewer`), scoped API tokens, bootstrap token, and memory/database sessions |
| `internal/httpapi` | REST routes, session/RBAC and scoped API token middleware, same-origin plugin proxy, error mapping, security headers, SPA fallback |
| `internal/app` | Dependency wiring, HTTP/agent server lifecycle, background loops, graceful shutdown |
| `web` | Embedded Vue 3 SPA |

## Startup sequence

1. Parse CLI flags (`-config`, `-version`, `-check`).
2. Load YAML, apply `INCUS_FLEET_*` environment overrides and defaults, validate.
3. Verify referenced certificate files exist.
4. Open the database (`sqlite`, `rqlite`, or `postgres`) and apply versioned schema migrations.
5. Mark non-final migrations owned by this instance (or legacy unowned rows) as failed
   (`MarkInterrupted`). Tasks owned by other center instances sharing the database are left alone.
6. Dial configured Incus endpoints (and restore clusters registered at runtime) with pinned client
   certificates, seed the initial local admin if bootstrap credentials were supplied and no users
   exist, and restore installed plugins and approved wiring overrides.
7. Build the HTTP handler and serve the embedded SPA and API, along with the optional mTLS agent
   gateway (`agent.listen`), Raft center mesh (`mesh.enabled`), HA task dispatcher (`ha.enabled`),
   and periodic session cleanup loop.
8. On `SIGINT`/`SIGTERM`, stop accepting requests, shut down the HTTP and agent servers, wait for
   in-flight migration goroutines (`migrations.Wait()`), close the remote-write spooler, mesh, and
   cluster connections, and close the database.

## Cluster connections

- Every cluster has its own `tls_cert` + `tls_key` client certificate and an optional
  `tls_server_cert` for server verification.
- Trust tokens are never used by the running service. The certificate is added to the Incus
  trust store ahead of time (`incus config trust add-certificate`).
- Endpoints must be `https://` URLs; trailing slashes are normalized.
- A dial failure does not stop the process. The cluster is marked offline with an error, and
  `POST /api/v1/clusters/{name}/reconnect` re-dials it.
- The manager exposes a narrow client interface to callers and retains the full Incus client
  internally for operations that need it (notably `CopyInstance`).

## Inventory

`instances.List` calls `GetInstancesFull` for one cluster and converts each record into a
summary. `ListAll` iterates configured clusters, so one offline cluster currently fails the
whole request (the cluster dashboard still shows per-cluster health).

Summaries include status, type, node, project, addresses, memory, process count, timestamps,
storage pool, and whether the instance supports stateful/live migration. Detail requests add
guest OS information, selected configuration, devices, and live state, while avoiding
unbounded or sensitive config maps.

## Lifecycle operations

All lifecycle work is synchronous from the HTTP caller's perspective and bounded by timeouts:

- **State changes**: start, stop, and restart through the Incus state API. Stop/restart accept
  a force flag.
- **Create/clone/rebuild**: create from a local image with optional CPU, memory, root disk,
  network, and static addresses; clone within a cluster; rebuild a stopped instance's root
  disk from another image. Rebuild leaves data volumes untouched.
- **Snapshots**: create (optionally stateful), restore, and delete.
- **Devices**: attach disks (custom volume or host path) and NICs; detach by device name.
- **Files**: list, download, upload, create directories, and delete files inside the guest.
- **Guest actions**: run a script, set a password, or inject an SSH key. Payloads travel over
  stdin, never as process arguments.
- **Images**: import a local tarball, distribute it to another cluster with a direct Incus
  transfer, refresh a cached image, and delete images.
- **ISO installers**: upload ISO files as custom volumes, launch a blank VM from one, and
  delete the volume.
- **Consoles**: exec and serial terminals, a QMP Unix-socket graphical console (framebuffer
  screenshots and keyboard/pointer input driven over the host operator path, with no network
  listener), the Incus VGA console, and a per-channel SPICE websocket bridge. Managed SPICE
  listeners bind only to loopback (`127.0.0.1`) rather than cluster network interfaces, preventing
  unauthenticated network exposure.

## Resource monitoring

Host CPU, memory, storage, and instance counts come from the Incus cluster resources API.
Per-instance metrics come from the live instance state API: CPU time, memory usage and peak,
per-mountpoint disk usage, and per-interface network counters. The frontend samples instances every
3 seconds and derives rates from counter deltas.

The optional host agent adds host telemetry every 10 seconds. The center stores it in a bounded
in-memory ring buffer (360 points, one hour) with center-injected `cluster`, `member`, and
`agent_id` labels. `GET /api/v1/metrics/query|snapshot|export` exposes JSON, Prometheus text, and
CSV; metrics are not written to the control-plane database.

The agent collects cgroup v2 metrics for containers (and host-side cgroup metrics for VMs) without
extra privileges. Optional eBPF adds host TCP retransmit/OOM counters, cgroup-attributed retransmit
and OOM counters, and a per-cgroup block-latency histogram. A sockops program maps IPv4/IPv6
flow→cgroup in process context so retransmit tracepoints resolve the owning container even when the
timer runs in softirq context. Sockops is attached with `BPF_F_ALLOW_MULTI` and never replaces an
existing program. The OOM tracepoint resolves the victim task's cgroup with `bpf_task_from_pid` and a
CO-RE read of the task/cgroup path, so root-context global OOM is attributed exactly; kernels without
these kfuncs keep the ring-buffer `/proc` fallback. Cgroup ids are resolved through each
cgroup directory's kernel file handle, including nested systemd cgroups. When the object, BTF, or
capabilities are missing it logs the reason and falls back to procfs/cgroup.

When external metrics are enabled, the center also forwards normalized series to a Prometheus or
VictoriaMetrics remote-write endpoint through a bounded retry queue, and proxies PromQL range
queries for the UI. `GET /api/v1/sd/agents` provides HTTP service discovery using a separate token:
in the default `proxy` mode Prometheus scrapes a center-proxied endpoint
(`/api/v1/agents/{id}/metrics/prometheus`) for each online agent; in `direct` mode
(`metrics.http_sd.mode: direct`), agents run a bearer-authenticated `/metrics` listener
(`--metrics-listen`) and advertise `metrics_address` in their facts for direct Prometheus scraping.

## Host operations

Host network and node provisioning operations go through a typed
`hostops.Operator` selected by a resolver. `node_access.mode` is `auto` (default), `agent`, `ssh`,
or `local`. The fleet app host is always local; remote members use an online agent when available,
otherwise SSH when configured. Reads may fall back to SSH; mutating operations fall back only when
`node_access.ssh_write_fallback` is true (the default for deployments that predate the agent).

On Linux the helper applies link state, static addresses, and fleet routes through native netlink;
the command backend remains for non-Linux development/tests, and persistence still goes through
the detected manager. The resolver prefers an online agent for remote members, so the node network
page uses the agent automatically and falls back to SSH only when configured.

Every mutation is persisted as a `host_task` with state transitions and a `host_audit` entry
containing actor, source IP, backend, action, plan hash, result, and timestamps. `unknown` means
the executor disconnected while the operation may have completed; it is not treated as a failure.
Wi-Fi passwords, SSH/sudo passwords, Incus join tokens, and private keys are never stored.
Interactive HTTP host mutations execute synchronously while recording an unleased `host_task`
(`lease_owner = ''`, `lease_until = 0`), whereas durable async tasks (`POST /api/v1/tasks`, queued
agent operations, and plugin installs) use `queued`, `dispatched`, and leased `running` states
executed by the background dispatcher.

`GET /api/v1/tasks`, `POST /api/v1/tasks`, `GET /api/v1/tasks/{id}`, and `GET /api/v1/audit`
expose the task queue and audit trail.

## Host agent

The optional Rust agent is a typed host actuator, not an Incus proxy. It enrolls with a one-time
token, receives a client certificate from the center CA, and opens an outbound mTLS WebSocket to
the separate agent gateway (`agent.listen`, default `:8444`). The browser API creates enrollment
tokens and dispatches read-only `nodenet.snapshot` tasks through `GET /api/v1/agents/{id}/snapshot`.

The protocol is protobuf `incusfleet.agent.v1` (`api/agent/v1/agent.proto`), with generated Go and
Rust types. The agent sends Hello, Facts, and Heartbeat frames; the center sends task dispatches
and heartbeat acknowledgements. The agent reports facts and `ip -j` based network snapshots, and
can apply allowlisted link/address/route/firewall/Wi-Fi changes through a short-lived privileged
helper. The helper validates the JSON contract, records a rollback snapshot keyed by task ID, and
persists addresses through the detected manager (ifupdown, systemd-networkd, netplan, wicked, or
NetworkManager). Incus provisioning is a signed declarative spec: the center builds a join or init
preseed and signs it with the agent CA key; the helper verifies the signature, installs through the
host package manager when requested, runs `incus admin init --preseed`, waits for the local API,
and records idempotent steps under `/var/lib/incus-fleet-helper`. The agent also collects host and
cgroup v2 telemetry (with optional eBPF probes) and can expose a direct `/metrics` listener; see
[Resource monitoring](#resource-monitoring).

## Center mesh

The optional Raft mesh gives centers leader election, a fencing term, and replicated agent-connection
ownership. Any center can claim a durable host task, then relay it to the center holding the agent
WebSocket through the operator-configured `control_address`. Browser sessions live in the shared
database (`rqlite` or `PostgreSQL`), so leader failover does not log users out. Use three voters
(two centers plus one witness is supported); losing quorum stops writes until an operator performs
the documented forced-single recovery and rejoins the other nodes as learners. Cluster connections
also support an ordered `endpoints` list with background failover.

## High availability and lifecycle

Durable host tasks carry `lease_owner`/`lease_until` and are claimed atomically via a single
conditional `UPDATE ... WHERE id = (SELECT ...)` statement so SQLite, rqlite (which has no
cross-statement SQL transactions), and PostgreSQL behave identically. A background dispatcher
(`ha.enabled`, running `taskrunner.Runner` for `agent.network`, `agent.bootstrap`, `agent.snapshot`,
and `plugin.install`) claims `queued`/`dispatched` tasks as well as expired leased `running` tasks
(`lease_until > 0` and expired, incrementing `attempt` while never touching unleased synchronous
HTTP tasks). While a task executes, the worker renews its lease in the background, cancels
execution immediately if lease renewal fails, and fences state and terminal writes by
`lease_owner` so a displaced worker cannot overwrite a newer owner's progress.

The center can serve a self-contained Linux installer (`agent.install`) that downloads the agent and
helper, verifies their checksums, writes the CA/sudoers/systemd assets, enrolls with a one-time token,
and starts the service. This makes the agent-first Add node flow work on a fresh host without a manual
binary copy.

Agent certificates are issued by the center CA. Admins can sign a replacement certificate for an
existing agent public key or revoke an agent; the gateway checks revocation on connect and verifies
the stored certificate fingerprint. The agent renews itself over mTLS within 30 days of expiry.
Agent upgrades use a detached Ed25519 signature, a `.prev` backup, a `--version` health check that
restores the previous binary on failure, and an optional systemd restart. Audit records can be
exported as JSONL or CSV.

## Shared assets and batch operations

The asset library stores SSH public keys and scripts in the control-plane database. Keys are
de-duplicated by content. Batch operations resolve the same `instances.RunOps` path used by
single-instance maintenance actions, so key injection, script execution, and power operations
behave consistently across one or many instances. Targets run sequentially and independently;
one failure does not abort the rest.

## Plugin system

External services integrate through a manifest specification (`internal/plugin`) and a checkpointed,
rollback-capable install orchestrator (`internal/plugininstall`) that deploys each plugin as a
managed Incus instance. Approved wiring overrides (such as metrics remote-write/query backends,
log query backends, or notification sinks) are persisted in the control-plane database and restored
on restart. Plugin UIs are served through a same-origin reverse proxy under `/plugin-ui/` with
server-side role checks and segment-boundary path matching, and plugins authenticate back to fleet
with scoped API tokens and receive signed event webhooks. See [plugins.md](plugins.md) for the
full specification.

## Migration flow

A migration request names a source cluster, target cluster, instance, mode (`move` or `copy`),
whether to include snapshots, and whether to start the target (`auto_start`, default `true`).

### Preflight (synchronous)

`Submit` rejects invalid requests before creating a task:

- source and target must differ and be known/connected;
- the instance must exist on the source and not on the target;
- the mode must be `move` or `copy`;
- `live` requires `mode=move`;
- live mode requires a running VM with `migration.stateful=true`;
- the source root disk's storage pool must exist on the target.

An in-process per-instance lock (`source/instance`) plus a database check (`FindActiveMigration`)
prevents concurrent migrations of the same instance across centers sharing a database.

### Execution (asynchronous, 6h default timeout)

1. `preflight` — status persisted as validated.
2. If the source is running and the migration is not live: `stopping` — stop the source with a
   300s timeout.
3. `transferring` — the target calls `CopyInstance` in `pull` mode using the source's full
   Incus client, then waits for the remote operation. Live VMs transfer memory and state while
   running.
4. `verifying` — live moves stop the source before target startup.
5. `starting` — start the target when the migration is live, or when the source was running and
   `auto_start` is true.
6. For `move`, delete the source instance (`verifying` / "removing source"), then run a
   best-effort guest DHCP lease renewal (`NetworkFixer`, supporting `dhclient`, `udhcpc`,
   `systemd-networkd`, and `NetworkManager`) so a moved guest on a different cluster subnet picks
   up a target-subnet address immediately. Guests with static addresses or without supported DHCP
   tooling are logged without failing the migration. For `copy`, restart the source if it was
   stopped.
7. `done` — progress "complete".

```mermaid
stateDiagram-v2
    [*] --> pending
    pending --> preflight
    preflight --> stopping: source running, not live
    preflight --> transferring: live or source stopped
    stopping --> transferring
    transferring --> verifying
    verifying --> starting: target start needed
    verifying --> done: no start needed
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

`stopping` and `starting` are conditional; `progress` carries the human-readable stage,
including source removal and guest network restoration after a successful `move`.

### Rollback rules

- If the source was stopped and the copy fails (or is canceled before the copy completes), the
  source is restarted.
- If a move fails after the copy completed but before the source deletion, the source is not
  restarted (the target copy exists; the operator decides what to keep).
- If the source deletion fails after a successful copy, the migration is marked failed but both
  copies remain; the source is not restarted.
- A process crash leaves the task non-final; the next startup of that owning instance marks its
  own interrupted tasks failed (`MarkInterrupted` scoped by `owner`). Automatic cleanup is not
  attempted.
- Terminal states (`done`, `failed`, `canceled`) are monotonic in the store (`UpdateMigration`
  rejects overwrites of terminal rows), so late progress callbacks cannot resurrect a finished
  migration.

### Status values

`pending`, `preflight`, `stopping`, `transferring`, `starting`, `verifying`, `done`, `failed`,
`canceled`. Progress text is a short stage label plus transfer metadata when Incus reports it.

## Persistence

Three database drivers share one `SQLStore` API (`internal/store`) and versioned `schema_migrations`:
`sqlite` (default), `rqlite` (distributed SQLite over HTTP/Raft), and `postgres` (`pgx`).

Persisted tables include:

- **Operations & assets**: `migrations` (with `owner`), `keystones`, `scripts`, `answer_profiles`,
  `registered_clusters`, `cluster_display_names`, `overlay_networks`.
- **Auth & sessions**: `users`, `sessions` (used on `rqlite`/`postgres` or when mesh is enabled),
  `api_tokens`.
- **Host agents & tasks**: `agents`, `enrollment_tokens`, `agent_certs`, `host_tasks`,
  `host_task_events`, `host_audit`.
- **Plugins**: `installed_plugins`, `plugin_wiring`, `plugin_config`, `plugin_events`,
  `plugin_health`.

Cluster summaries, instance inventory, and the 1-hour telemetry ring buffer live in memory; browser
sessions live in memory only on single-node SQLite deployments.

- SQLite uses WAL and a single connection so in-memory test databases stay coherent.
- rqlite speaks SQLite SQL over HTTP without cross-statement SQL transactions; atomic claims use
  single conditional statements.
- PostgreSQL uses `pgx` with `?` placeholders rebound to `$n`.
- Timestamps are stored as Unix nanoseconds.
- Identical public keys share a content-derived id, so storing the same key twice is a no-op.

Migration history is operational data, not a source of truth for cluster state. Losing it does
not lose instances. Local accounts, API tokens, registered clusters, plugin state, and the
key/script/profile library should be included in database backups.

## Authentication and sessions

- **Local accounts and RBAC**: Local users are persisted in `users` with bcrypt password hashes
  (8-character minimum policy) and roles `admin`, `operator`, and `viewer`. Sign-in enforces per-IP
  rate limiting, temporary account lockout (5 failed attempts / 15-minute window by default), and
  dummy-hash verification for unknown usernames to avoid timing leaks.
- **Bootstrap path**: Fresh deployments can seed the first local admin via
  `INCUS_FLEET_BOOTSTRAP_ADMIN_USERNAME` and `INCUS_FLEET_BOOTSTRAP_ADMIN_PASSWORD`, or sign in
  using the optional shared bootstrap token (`server.auth_token` / `INCUS_FLEET_AUTH_TOKEN`,
  compared in constant time). Once any local account exists, the shared bootstrap token is
  automatically retired.
- **Browser sessions**: `POST /api/v1/auth/login` creates a random 32-byte session ID with a
  12-hour TTL and sets `incus_fleet_session` (`HttpOnly`, `SameSite=Lax`, path `/`). It is marked
  `Secure` when the request is TLS or carries `X-Forwarded-Proto: https` from a loopback/private
  reverse proxy, so Caddy TLS termination is detected while plain-HTTP LAN testing still works.
  Logout removes the session and expires the cookie; `GET /api/v1/auth/sessions` lists active
  sessions and administrators can revoke all sessions for a user via
  `POST /api/v1/users/{id}/sessions/revoke`.
- **Session storage**: Single-node SQLite keeps sessions in process memory. Shared-database
  (`rqlite` or `PostgreSQL`) and mesh deployments persist sessions in the `sessions` table with
  periodic cleanup every 10 minutes.
- **Scoped API tokens**: Machine clients and installed plugins authenticate with
  `Authorization: Bearer <token>` using scoped API tokens (`internal/auth/tokens.go`, stored as
  SHA-256 hashes; the plaintext secret is shown once at creation). Tokens carry granular scopes
  (such as `read:clusters`, `write:instances`, `read:metrics`, `manage:plugins`, where
  `write:<resource>` implies `read:<resource>`) enforced across core API routes. Non-admin callers
  can list, create, and revoke only their own tokens and cannot mint scopes exceeding their own.
- **Plugin UI proxy**: `/plugin-ui/` routes enforce `read:plugins` plus the plugin's declared
  required role (`viewer`/`operator`/`admin`) server-side, with segment-boundary path matching.

### Sticky sessions

Only single-node SQLite deployments keep sessions in process memory and need Caddy sticky sessions
(`lb_policy cookie`). When multiple center instances share `rqlite` or `PostgreSQL` (or run with
the center mesh), browser sessions live in the shared database so any instance can serve any
browser without logging users out on failover. API clients using Bearer API tokens never need
stickiness.

## Frontend

- Vue 3 composition API, TypeScript strict mode, Vite, Pinia, Element Plus.
- `createFleetRouter(history)` is a factory so tests can use memory history; the default export
  uses `createWebHistory`.
- The router initializes the session once and guards protected routes, preserving the requested
  path in `?redirect=`.
- The API client is a typed wrapper over `fetch` with an `ApiError` envelope parser and an
  unauthorized hook that clears auth state.
- Views poll migration state only while tasks are active. The instance monitoring tab samples
  live metrics every 3 seconds while it is open.
- The UI is bilingual (English and Simplified Chinese) via `vue-i18n`; the choice is stored in
  the browser and applies immediately.
- Production assets are embedded with `//go:embed all:dist`; the handler serves files from
  `dist`, caches hashed assets immutably, and falls back to `index.html` for SPA routes.

## Security headers

The HTTP handler sets `X-Content-Type-Options: nosniff`, `X-Frame-Options: SAMEORIGIN` (allowing
same-origin plugin UI iframes while blocking cross-origin framing), `Referrer-Policy: same-origin`,
`Strict-Transport-Security: max-age=31536000; includeSubDomains`, and a restrictive CSP with
`frame-ancestors 'self'`. JSON error responses never include stack traces. Underlying error text
is returned to the caller for 5xx responses while the full error and request context are also
logged server-side.

## Scaling and expansion

- To add a cluster, add a config entry with its endpoint and certificate (or register it at runtime
  through the UI/API), trust the certificate on that cluster, and reconnect if needed. No Incus
  cluster membership across sites is required.
- To add a node to an Incus cluster, use normal Incus cluster join procedures (or the agent-first
  Add node flow); no control-plane redesign is needed.
- To add an app instance, deploy the same binary/config shape on another host and add it to the
  Caddy upstream pool. With SQLite each instance stays independent; pointing instances at a shared
  `rqlite` cluster or `PostgreSQL` database shares users, sessions, API tokens, assets, plugin
  state, host task leases, and migration records (with the optional Raft mesh for replicated agent
  ownership and task relay).
- Migration deduplication uses an in-process lock (`source/instance`) plus `FindActiveMigration`
  against the database, preventing duplicate migrations across centers sharing a database (Incus
  itself also rejects conflicting operations). Each migration still executes in the submitting
  center's process and is not auto-resumed after a crash; on restart, `MarkInterrupted` only fails
  tasks owned by that instance.

## Observability

- Structured JSON logs via `log/slog` to stdout.
- Request logs include method, path, status, bytes, and duration; non-GET or failing requests log
  at info, successful GETs at debug.
- `GET /api/v1/healthz` (unauthenticated) returns status, version, and time for load balancers.
- `GET /api/v1/version` returns the build version.
