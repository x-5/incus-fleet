# Incus Fleet

[![CI](https://github.com/mickeyzzc/incus-fleet/actions/workflows/ci.yml/badge.svg)](https://github.com/mickeyzzc/incus-fleet/actions/workflows/ci.yml)
[![Release](https://github.com/mickeyzzc/incus-fleet/actions/workflows/release.yml/badge.svg)](https://github.com/mickeyzzc/incus-fleet/actions/workflows/release.yml)
[![Latest release](https://img.shields.io/github/v/release/mickeyzzc/incus-fleet)](https://github.com/mickeyzzc/incus-fleet/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/mickeyzzc/incus-fleet.svg)](https://pkg.go.dev/github.com/mickeyzzc/incus-fleet)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go)](https://go.dev/)
[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](CONTRIBUTING.md)

**English** | [简体中文](docs/zh/README.zh-CN.md)

Self-hosted control plane for managing multiple independent [Incus](https://linuxcontainers.org/incus/)
clusters from one UI and API. Instances can be copied or moved between clusters with one click,
including live migration for stateful virtual machines.

![Incus Fleet dashboard with two clusters and host resource utilization](docs/en/images/05-dashboard-resources.png)

*Dashboard in the English UI; the interface is bilingual and Simplified Chinese is available
from the language switcher.*

## Features

- Fleet dashboard with per-cluster health, membership, storage, host CPU/memory, and instance counts
- Container and VM inventory with detail drawers and live resource monitoring
- Cross-cluster `move` and `copy` migrations, with optional snapshots
- Live migration for running VMs with `migration.stateful=true`
- Automatic source restart when a migration fails or is interrupted
- Image import, one-click distribution to other clusters, and cached-image refresh
- ISO installer upload and blank-VM launch for manual OS installation
- Browser-based exec terminals, serial consoles, QMP-backed web graphical consoles, and SPICE
  remote desktops
- Guest file management, device mounting, snapshots, clone, rebuild, and password/key injection
- Shared SSH key and script library with batch execution across clusters
- SQLite by default; rqlite and PostgreSQL selectable for multi-instance deployments
- Single Go binary with the Vue UI embedded
- Local user management (bcrypt), RBAC (`admin`/`operator`/`viewer`), scoped API tokens, and
  HttpOnly session management (in memory on single-node SQLite; database-backed on rqlite,
  PostgreSQL, or mesh deployments)
- Cluster connections pinned to per-deployment client certificates
- Plugin system with a manifest-based catalog, one-click Incus instance deployment, durable wiring
  overrides, same-origin reverse proxy, scoped API tokens, and event webhooks
- Optional Rust host agent (alpha): one-time enrollment, mTLS WebSocket, facts/heartbeats, and
  allowlisted host network changes and signed Incus bootstrap through a short-lived privileged
  helper
- Agent host and cgroup v2 instance metrics, optional eBPF counters, a one-hour center buffer,
  JSON/Prometheus/CSV export, Prometheus/VictoriaMetrics remote write and query proxy, HTTP SD,
  database task leases, certificate rotation/revocation, signed agent upgrade, audit export,
  native netlink writes, agent-backed node network routing, agent-first onboarding with a
  one-command installer, an HA task dispatcher with an optional Raft center mesh, automatic
  certificate renewal, and direct agent metrics scraping

> Live migration preserves guest network state. After a cross-cluster move, Incus Fleet attempts
> best-effort DHCP renewal inside the guest; if clusters use different subnets and the guest has
> no supported DHCP client (or uses a static address), update guest networking after the move or
> use matching subnets.

## Architecture at a glance

```mermaid
flowchart LR
    client["Browser / API client"]
    caddy["Caddy<br/>TLS · sticky sessions"]
    appA["incus-fleet<br/>server A"]
    appB["incus-fleet<br/>server B"]
    c1["Incus cluster c1"]
    c2["Incus cluster c2"]

    client --> caddy
    caddy --> appA
    caddy --> appB
    appA --> c1
    appA --> c2
    appB --> c1
    appB --> c2
```

The two app instances are independent. Each one connects to both Incus clusters over the
network and drives migrations through the Incus API. There is no application-level cluster
membership, shared database, or mutual backup relationship between `c1` and `c2`.

See [docs/en/architecture.md](docs/en/architecture.md) for components, migration flow, and failure
semantics.

## Requirements

- Go 1.27 or newer
- Bun 1.4 or newer (frontend)
- Rust 1.99 or newer (optional host agent)
- Two or more Incus clusters reachable over HTTPS
- A client certificate trusted by each cluster
- SQLite (default), rqlite, or PostgreSQL

## Quick start

```bash
make deps
make build
./bin/incus-fleet -version
```

Generate a client certificate, trust it on every cluster, and write a config:

```bash
scripts/gen-client-cert.sh incus-fleet ~/.config/incus-fleet/certs
incus config trust add-certificate ~/.config/incus-fleet/certs/incus-fleet.crt --name incus-fleet
install -m 600 deploy/examples/config.sqlite.yaml config.local.yaml
$EDITOR config.local.yaml
INCUS_FLEET_AUTH_TOKEN="$(openssl rand -hex 32)" ./bin/incus-fleet -config config.local.yaml -check
INCUS_FLEET_AUTH_TOKEN="..." ./bin/incus-fleet -config config.local.yaml
```

Open `http://127.0.0.1:8080` and sign in with the bootstrap token to create your first local admin
account (or set `INCUS_FLEET_BOOTSTRAP_ADMIN_USERNAME` and `INCUS_FLEET_BOOTSTRAP_ADMIN_PASSWORD`
to seed it at startup). The bootstrap token retires automatically once any local account exists.

The config reference and full deployment steps are in [docs/en/deployment.md](docs/en/deployment.md).
The HTTP API is documented in [docs/en/api.md](docs/en/api.md). End-user workflows are covered in the
[user guide](docs/en/user-guide.md).

## Screenshots

Cluster detail shows host capacity, storage pools, and instance state:

![Cluster resource utilization](docs/en/images/06-cluster-resources.png)

The instance drawer monitors CPU, memory, disk, and network every 3 seconds:

![Instance monitoring panel](docs/en/images/07-metrics-panel.png)

## Documentation

| Document | English | 简体中文 |
| --- | --- | --- |
| User guide | [docs/en/user-guide.md](docs/en/user-guide.md) | [docs/zh/user-guide.md](docs/zh/user-guide.md) |
| Debian test VM walkthrough | [docs/en/debian-vm-oldpc.md](docs/en/debian-vm-oldpc.md) | [docs/zh/debian-vm-oldpc.md](docs/zh/debian-vm-oldpc.md) |
| Plugin system | [docs/en/plugins.md](docs/en/plugins.md) | [docs/zh/plugins.md](docs/zh/plugins.md) |
| One-click plugin install | [docs/en/plugins-one-click.md](docs/en/plugins-one-click.md) | [docs/zh/plugins-one-click.md](docs/zh/plugins-one-click.md) |
| Plugin specification | [docs/en/plugin-spec.md](docs/en/plugin-spec.md) | [docs/zh/plugin-spec.md](docs/zh/plugin-spec.md) |
| Gitea Actions runner case study | [docs/en/case-study-gitea-runner.md](docs/en/case-study-gitea-runner.md) | [docs/zh/case-study-gitea-runner.md](docs/zh/case-study-gitea-runner.md) |
| Architecture | [docs/en/architecture.md](docs/en/architecture.md) | [docs/zh/architecture.md](docs/zh/architecture.md) |
| Deployment | [docs/en/deployment.md](docs/en/deployment.md) | [docs/zh/deployment.md](docs/zh/deployment.md) |
| HTTP API | [docs/en/api.md](docs/en/api.md) | [docs/zh/api.md](docs/zh/api.md) |
| Roadmap | [docs/en/roadmap.md](docs/en/roadmap.md) | [docs/zh/roadmap.md](docs/zh/roadmap.md) |
| Engineering standards | [docs/en/standards.md](docs/en/standards.md) | [docs/zh/standards.md](docs/zh/standards.md) |
| Secret handling | [docs/en/security.md](docs/en/security.md) | [docs/zh/security.md](docs/zh/security.md) |
| Contributing | [CONTRIBUTING.md](CONTRIBUTING.md) | [docs/zh/CONTRIBUTING.zh-CN.md](docs/zh/CONTRIBUTING.zh-CN.md) |
| Security policy | [SECURITY.md](SECURITY.md) | [docs/zh/SECURITY.zh-CN.md](docs/zh/SECURITY.zh-CN.md) |
| Code of conduct | [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) | [docs/zh/CODE_OF_CONDUCT.zh-CN.md](docs/zh/CODE_OF_CONDUCT.zh-CN.md) |
| Changelog | [CHANGELOG.md](CHANGELOG.md) | [docs/zh/CHANGELOG.zh-CN.md](docs/zh/CHANGELOG.zh-CN.md) |

The English files are canonical. Chinese files mirror them and should be updated in the same
change whenever behavior or instructions change.

## Development

```bash
make test        # Go + frontend tests
make coverage    # Go >= 90% gate, frontend 90/90/90/85 thresholds
make lint        # go vet, golangci-lint, ESLint
make check       # format check, vet, lint, tests
```

Frontend development runs Vite with an API proxy to `127.0.0.1:8080`:

```bash
cd web && bun run dev
```

Coding conventions and the TDD contract are in [docs/en/standards.md](docs/en/standards.md).

## Repository layout

```
cmd/incus-fleet         center process entry point
cmd/incus-fleet-helper  short-lived privileged host helper
api/                    protobuf definitions (host agent, Prometheus remote write)
internal/app            service wiring and HTTP lifecycle
internal/assets         shared SSH key/script library and batch operations
internal/auth           bootstrap token, bcrypt users, RBAC, scoped API tokens, and sessions
internal/clusters       Incus connection manager and summaries
internal/config         YAML config loading and validation
internal/console        QMP Unix-socket graphical console
internal/httpapi        REST API, plugin proxy, and embedded SPA handler
internal/instances      instance inventory, operations, images, ISO, SPICE
internal/migrations     migration orchestration and rollback
internal/plugin         plugin manifest registry, wiring, and event webhooks
internal/plugininstall  one-click plugin install orchestrator
internal/store          SQLite/rqlite/PostgreSQL persistence
internal/testutil       test doubles for the Incus API
agent/                  optional Rust host agent and eBPF probes
plugins/                example plugin manifests and install hooks
scripts/                client-cert generation, packaging, and secret scanning
deploy/                 systemd, Caddy, and example configs
docs/
  en/                   English docs + images/ (canonical)
  zh/                   Simplified Chinese docs + images/ + zh-CN mirrors
  local/                local-only, gitignored (real IPs, credentials, notes)
web/                    Vue 3 + TypeScript + Vite + Element Plus UI
```

## Security

- Treat the bootstrap token, user passwords, API tokens, client private keys, and database
  credentials as secrets.
- The example configuration files contain placeholders only.
- Cluster endpoints must use HTTPS and pinned client certificates; trust tokens are not used.
- The UI stores no credentials in browser storage. Sign-in exchanges local account credentials
  (or the initial bootstrap token, which retires once a local account exists) for an HttpOnly
  session cookie; automation and plugins authenticate with scoped Bearer API tokens (SHA-256
  hashed at rest).
- Web graphical consoles use a per-VM QMP Unix socket (over the host operator path) or the Incus
  VGA console, exposing no network listener. Managed SPICE listeners bind only to loopback
  (`127.0.0.1`) rather than cluster network interfaces and are accessed through authenticated
  WebSocket endpoints.
- Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) and
[docs/en/standards.md](docs/en/standards.md) before you start. All participants must follow the
[Code of Conduct](CODE_OF_CONDUCT.md).

## License

Copyright (C) 2026 mickeyzzc and contributors.

This project is licensed under the **GNU Affero General Public License v3.0** (AGPL-3.0). See
[LICENSE](LICENSE) for the full text.

AGPL-3.0 is a strong copyleft license: if you modify Incus Fleet and make it available to
users over a network, you must offer those users the corresponding source code. This keeps
the project open while preventing closed-source hosted derivatives.
