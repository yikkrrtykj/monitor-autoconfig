# Monitor V2 Installation and Operations Manual (English)

[简体中文](INSTALL.zh-CN.md)

This manual covers V2.0 offline release packages (`monitor-v2-<version>-linux-<amd64|arm64>.tar.gz`). The V1 stack (`librenms+grafana/`) and its company deployment runbook are separate. No V2 script mutates V1 files, the V1 database, or the V1 Auto Delete switches (which remain `true / true / true / false`).

> Release status: **V2.0 RC OWNER ACCEPTANCE PENDING** and **PRODUCTION HOLD** remain active until the 72-hour stability qualification and Owner acceptance complete. Do not switch production entry points.

## 1. Deployment Modes and Bundled Components

V2 supports two explicit deployment modes:

- **Standalone (`--mode standalone`, recommended for fresh hosts)**: Self-contained full monitoring stack requiring zero V1 directories or Docker. Release packages bundle pinned, SHA-256-verified binaries and configs:
  - `monitor` and `v2soak` (`CGO_ENABLED=0` static Go binaries with embedded web UI)
  - Prometheus `2.53.1` (plus `promtool`, bound to loopback with `--web.enable-lifecycle` and `--web.enable-admin-api`)
  - Blackbox Exporter `0.25.0` (with systemd `CAP_NET_RAW` ICMP capabilities)
  - SNMP Exporter `0.26.0` (loads bundled `snmp/upstream.yml`, `snmp/modules.yml`, and `snmp/auth.yml`)
- **Shadow (default / `--mode shadow`)**: Parallel read-only observation sharing V1's loopback Prometheus. Writes into V1 directories are strictly forbidden and Standalone exporter units are not installed.

## 2. Prerequisites

- Linux `amd64` or `arm64` with `systemd`, `bash`, `sha256sum`, `flock`, `runuser`, `useradd`, and `curl`. Optional `iperf3` enables on-demand operator diagnostics (if missing from `PATH`, install succeeds and iPerf remains cleanly disabled).
- Zero Internet access needed at install time.
- Monitor V2 and all Standalone exporters listen on loopback only (defaults: Monitor `127.0.0.1:8080`, Prometheus `127.0.0.1:19090`, Blackbox `127.0.0.1:19115`, SNMP Exporter `127.0.0.1:19116`). Reach the UI over an SSH tunnel or approved local reverse proxy.

## 3. Verify and Install

```bash
sha256sum -c SHA256SUMS-<version>
tar -xzf monitor-v2-<version>-linux-amd64.tar.gz
cd monitor-v2-<version>-linux-amd64

# Standalone full stack (recommended on fresh hosts):
sudo ./deploy/install.sh --mode standalone

# Shadow parallel observer mode:
# sudo ./deploy/install.sh --mode shadow
```

The installer:

1. Verifies package `SHA256SUMS` and rejects any path traversal.
2. Acquires an exclusive `flock` on `/var/lib/monitor-v2/.deploy.lock` to serialize lifecycle operations.
3. In Standalone mode, enforces that `prometheus`, `blackbox_exporter`, and `snmp_exporter` binaries are present in the package.
4. Creates user `monitor-v2` and directories `/opt/monitor-v2/releases/<version>`, `/etc/monitor-v2` (0750), and `/var/lib/monitor-v2` (0700).
5. Writes initial configuration files only when missing:
   - **Standalone**: `/etc/monitor-v2/config.json` (`deploy_mode: "standalone"`, `shadow_mode: false`, `notifications_enabled: false`, loopback `prometheus_url: "http://127.0.0.1:19090"`, isolated target dirs under `/var/lib/monitor-v2/targets/{custom,players,infra,snmp}`, with **AP auto-publication OFF**); installs `monitor.json`, `infra.json`, `prometheus/prometheus.yml`, `prometheus/monitor-v2.rules.yml`, `blackbox/config.yml`, and `snmp/{upstream.yml,modules.yml,auth.yml}` (`0600` on `auth.yml`); validates config statically with `promtool check rules/config`, `blackbox_exporter --config.check`, and `snmp_exporter --dry-run`.
   - **Shadow**: `/etc/monitor-v2/config.json` (`deploy_mode: "shadow"`, `shadow_mode: true`, `notifications_enabled: false`) and `/etc/monitor-v2/v2-scrape.env`.
6. Migrates SQLite offline, runs read-only `monitor schema-check`, installs systemd unit(s) (4 units in Standalone), waits for loopback HTTP readiness, and logs to `/var/lib/monitor-v2/deploy.log`.

> Note: Fresh Standalone installs ship with a placeholder SNMP community (`CHANGE_ME_SNMP_COMMUNITY` in `/etc/monitor-v2/snmp/auth.yml`) and keep `notifications_enabled: false`. Configure real SNMP credentials and explicitly opt into `notifications_enabled: true` only when authorized.

Common options: `--mode standalone|shadow`, `--prefix`, `--etc`, `--data`, `--listen`, `--prom-listen`, `--blackbox-listen`, `--snmp-listen`, `--dry-run`.

Create the initial admin account (password read from stdin):

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor user-create -config /etc/monitor-v2/config.json -username admin
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor user-grant -config /etc/monitor-v2/config.json -username admin -role admin
```

## 4. Configuration Reference

`/etc/monitor-v2/config.json` rejects unknown fields. Key options:

| Field | Meaning |
| --- | --- |
| `deploy_mode` | `"shadow"` or `"standalone"`. Must align with `shadow_mode` (`shadow` requires `shadow_mode: true`; `standalone` requires `shadow_mode: false`). |
| `shadow_mode` | Hard shadow ban: deliveries record as `suppressed_shadow`, no external Feishu HTTP traffic leaves the process, V1 directories are rejected, and Standalone target dirs stay disabled. |
| `notifications_enabled` | Defaults to `false`. Real Feishu sends stay disabled even in Standalone mode unless explicitly set to `true` (recorded as `suppressed_disabled`). |
| `prometheus_url` | Loopback Prometheus base URL. |
| `monitor_infra_target_dir` / `infra_snmp_target_dir` | Standalone `file_sd` output directories for infrastructure ICMP and SNMP jobs (must be disjoint and non-V1). |
| `infra_ap_target_dir` | Independent AP auto-publication remains OFF (`ap_target_publication_v2: false`); keep unset. |
| `monitor_enabled` / `infra_enabled` / `collection_enabled` | Collector/evaluator toggles. |

## 5. Read-Only V1 Import

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor import-v1 -config /etc/monitor-v2/config.json -workspace <ID> -name <name> -event-config <V1 event-config.yml>
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor import-v1-incidents -config /etc/monitor-v2/config.json -workspace <ID> -file <V1 incident JSON>
```

Both imports strictly read V1 sources and never write back. Incident import enforces all bounds (≤1000 incidents, ≤64 KiB each, ≤200 events each, ≤16 MiB file) atomically.

## 6. Alerts, Feishu Safety Fencing, and Uncertain Deliveries

- Alert categories remain strictly separated: infrastructure, player Ping (notifications off by default), AP ICMP, and AP controller.
- Sustained `sustain` triggers alerts and `recover` clears them; Unknown/Stale never counts as recovery and becomes `withdrawn`.
- **Bounded concurrency & pre-send fencing**: Deliveries use atomic database lease claiming with crash recovery, bounded workers, pre-send Workspace lifecycle state/generation re-checks (`suppressed_lifecycle`), and SHA-256 webhook target fingerprint verification (`suppressed_target_changed`).
- **`uncertain` state**: Send timeouts, cancellations, or malformed HTTP 200 responses after writing the request are classified as `uncertain` and are **never automatically retried** to avoid duplicate Feishu messages; operator acknowledgment clears uncertainty, and post-send persistence retries cleanly across transient DB locks.

## 7. Backup, Complete vs Partial Archives, and Delete Eligibility

- **Instance backups**: Encrypted and authenticated with `/var/lib/monitor-v2/keys` (`backup-create`, `backup-verify -dir <dir>`, `backup-restore -dir <dir> -target <path>`). Off-host backups must also securely store the `keys` directory.
- **Single-Workspace archives (non-active Workspaces only)**:
  - **Complete Archive (Standalone)**: Pass `-prom-data-dir /var/lib/monitor-v2/prometheus` (and optionally `-require-complete`) to capture single-Workspace isolated TSDB blocks via Prometheus `/api/v1/admin/tsdb/snapshot` alongside encrypted SQLite rows (`completeness: complete`, `metrics_included: 1`, `tsdb.tar.gz.enc` + `SHA256SUMS`). Use `archive-restore-drill -id <ID> -target <path> -prom-bin /opt/monitor-v2/current/bin/prometheus` to verify restored PromQL queries against real Prometheus.
  - **Partial Archive (Shadow / shared TSDB)**: Records `completeness: partial`, `metrics_included: 0` when shared V1/Prometheus time series cannot be isolated to one Workspace.
- **Strict `DeleteEligibility`**: Deleting history stays blocked (`archive_partial`, `archive_missing`, `archive_unverified`, `archive_drill_missing`, `archive_stale_generation`, etc.) until a complete verified archive for the current lifecycle generation passes its restore drill. V2 never auto-deletes history.

## 8. Scrape Profiles

- **Standalone**: Owns `/etc/monitor-v2/prometheus/prometheus.yml` directly (ISP 1s, infra/custom/player Ping 2s, AP 5s, SNMP 10s–600s) without `--v1-dir` or Docker:
  ```bash
  sudo /opt/monitor-v2/current/deploy/scrape-profile.sh plan
  sudo /opt/monitor-v2/current/deploy/scrape-profile.sh apply
  ```
  `apply` runs `promtool check rules/config` and triggers Prometheus `/-/reload`. `revert` applies only to V1 overrides and is rejected in Standalone mode.
- **Shadow**: Keeps `--v1-dir <V1 dir>` `plan` / `apply --confirm-cutover` (requiring `shadow_mode: false`) / `revert`.

## 9. Upgrade, Pre-Stop Validation, and Tiered Rollback

Both `upgrade.sh` and `rollback.sh` hold `.deploy.lock`, execute all pre-stop validation **before** calling `systemctl stop`, and probe `/readyz` against `effective_listen` from `config.json`:

```bash
# Run from extracted new release directory:
sudo ./deploy/upgrade.sh
```

1. **Pre-stop check & online backup**: Runs read-only `monitor schema-check` with the new binary (never creating WAL/SHM/DB files), then runs online `backup-create` + `backup-verify`. Failures leave the live service running untouched.
2. Stops unit(s), switches `previous`/`current`, migrates SQLite, refreshes Standalone rules/modules + unit files, starts unit(s), and verifies `effective_listen/readyz`.

Tiered rollback:

```bash
sudo /opt/monitor-v2/current/deploy/rollback.sh --level program
sudo /opt/monitor-v2/current/deploy/rollback.sh --level data --backup <backup dir> --with-program
```

- `--level program` runs read-only `schema-check` with the target binary **before stopping services** and refuses if active schema exceeds target binary support.
- `--level data` verifies the backup, stages an isolated restore in a sibling temp directory outside `DATA_DIR` on the same filesystem, and runs read-only `schema-check` on the staged copy **before stopping services**. After stopping, it preserves existing `monitor.db*` files inside `/var/lib/monitor-v2/pre-rollback-<timestamp>/` (never deleting them) before promoting the restored DB.

## 10. Uninstall

```bash
# Default: removes binaries and all 4 systemd units; preserves data, keys, config, archives:
sudo /opt/monitor-v2/current/deploy/uninstall.sh

# Full purge (requires verified external backup outside DATA_DIR + hostname confirmation; exports .keys first):
sudo /opt/monitor-v2/current/deploy/uninstall.sh --purge-data --backup <external verified backup> --confirm-host "$(hostname)"
```

## 11. Stability Acceptance (`v2soak`)

`v2soak` is **fail-closed**: missing required evidence, missing auth/Prom credentials for live modes, sampling gaps, DB read errors, or unexpected process restarts yield `incomplete_evidence` or failure with a non-zero exit status.

```bash
MONITOR_SOAK_PASS='...' /opt/monitor-v2/current/bin/v2soak \
  -mode standalone \
  -url http://127.0.0.1:8080 \
  -prom-url http://127.0.0.1:19090 \
  -config /etc/monitor-v2/config.json \
  -data-dir /var/lib/monitor-v2 \
  -workspace <WorkspaceID> \
  -username admin \
  -password-env MONITOR_SOAK_PASS \
  -pid "$(systemctl show -p MainPID --value monitor-v2)" \
  -duration 72h \
  -out <new output dir>
```

Key checks:

- `/proc/<pid>/stat` start-time and cmdline tracking (`pid_restarts`), `max_sample_gap_seconds`, explicit `db_read_errors`;
- Authenticated `/live`, `/stream` SSE, and Prometheus probes (plus `-v1-parity-file` verification in `-mode shadow`);
- `passed_72h` requires full 72-hour evidence with zero threshold or shadow violations; use `-mode self-test` for synthetic smoke tests.

## 12. Troubleshooting

- Read-only schema check (creates no WAL/SHM): `/opt/monitor-v2/current/bin/monitor schema-check -config /etc/monitor-v2/config.json`
- Service logs: `journalctl -u monitor-v2 -u monitor-v2-prometheus -u monitor-v2-blackbox -u monitor-v2-snmp-exporter`
- Readiness & recovery: `curl -s http://127.0.0.1:8080/readyz`, `monitor recovery-status`, `monitor wal-status`, `/var/lib/monitor-v2/deploy.log`.
