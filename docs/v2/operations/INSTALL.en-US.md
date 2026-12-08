# Monitor V2 Installation and Operations Manual (English)

[简体中文](INSTALL.zh-CN.md)

This manual covers the V2.0 offline release packages (`monitor-v2-<version>-linux-<amd64|arm64>.tar.gz`). The V1 stack (`librenms+grafana/`) and its company deployment runbook are documented elsewhere. No V2 script changes V1 files, the V1 database or the V1 Auto Delete switches, which stay `true / true / true / false`.

> Release status: V2.0 RC still needs Owner acceptance. The 72-hour shadow run and the field acceptance are RC/production gates. Until both pass, **PRODUCTION HOLD** applies and the production entry must not be switched.

## 1. Prerequisites

- Linux on amd64 or arm64 with systemd, `bash`, `sha256sum`, `runuser` and `useradd`. `curl` is used for the readiness check; if it is missing, the check is skipped.
- No Internet access is needed. The binary is static, the frontend is embedded, and installation downloads nothing.
- V2 listens on loopback only (default `127.0.0.1:8080`). Reach it through an SSH tunnel or an approved local reverse proxy.
- When V2 shares Prometheus with V1, `prometheus_url` must be a loopback address.

## 2. Verify and install

```bash
sha256sum -c SHA256SUMS-<version>
tar -xzf monitor-v2-<version>-linux-amd64.tar.gz
cd monitor-v2-<version>-linux-amd64
sudo ./deploy/install.sh
```

The installer:

1. Verifies every file against the package `SHA256SUMS` and stops on any mismatch.
2. Creates the system user `monitor-v2` and these directories:
   - `/opt/monitor-v2/releases/<version>` for programs.
   - `/etc/monitor-v2` for configuration (0750).
   - `/var/lib/monitor-v2` for data (0700).
3. Writes `/etc/monitor-v2/config.json` only if it does not exist. The new configuration turns **shadow mode on**, listens on loopback and sets a 1 s Ping/Players compute interval.
4. Installs the V2 sampling profile `/etc/monitor-v2/v2-scrape.env` (player Ping every 2 s). It is **not applied yet**; see section 7.
5. Migrates the database, installs and starts `monitor-v2.service`, and waits for `/readyz`.

Running the installer again is idempotent: the existing configuration, data and release stay as they are. If another version is installed, the installer tells you to use `upgrade.sh`.

Useful options:

- `--prefix`, `--etc`, `--data` and `--listen` change the locations and listener.
- `--dry-run` prints the actions without running them.

Create the first administrator. The password is read from standard input.

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor user-create -config /etc/monitor-v2/config.json -username admin
```

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor user-grant -config /etc/monitor-v2/config.json -username admin -role admin
```

## 3. Configuration

`/etc/monitor-v2/config.json` is a single JSON object, and unknown fields are rejected. The main fields:

| Field | Meaning |
| --- | --- |
| `shadow_mode` | Default `true`. A hard ban with three parts: **(1)** Feishu deliveries are only recorded as `suppressed_shadow`, and the process holds no HTTP sender. **(2)** Target and data directories must not be in a V1 location (`/etc/prometheus/targets`, `/var/lib/docker/volumes` or `librenms+grafana`). **(3)** `collection_enabled` needs `shadow_collection_approved`, the Owner-approved collection scope. Shadow mode cannot be turned off from the environment. |
| `prometheus_url` | Prometheus on a loopback address. |
| `monitor_enabled` / `infra_enabled` / `collection_enabled` | Runtime switches, all off by default. |
| `monitor_refresh_interval` | Ping/Players compute interval, default 1 s. |
| `notify_interval`, `notify_send_timeout`, `alert_max_rows` | Alert evaluation and delivery tick, timeout of one send, history bound. |

Workspace settings, such as Feishu and the Grafana link, are changed on the web Configuration page through draft, pre-flight and apply. Grafana is a read-only external link: set only `enabled` and `url`. A username, token or password fails pre-flight.

## 4. Import from V1

Both imports only read the V1 files and never write back.

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor import-v1 -config /etc/monitor-v2/config.json -workspace <ID> -name <name> -event-config <V1 event-config.yml>
```

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor import-v1-incidents -config /etc/monitor-v2/config.json -workspace <ID> -file <V1 incident store JSON>
```

The incident import validates the whole file first and writes nothing if any incident is invalid. The limits are:

- at most 1000 incidents;
- at most 64 KiB per incident;
- at most 200 events per incident;
- at most 16 MiB per file.

Importing an unchanged incident again does nothing. A changed incident is added as a new version; earlier versions are never overwritten. Imported incidents never enter the V2 alert events.

## 5. Alerts and Feishu

- **Separate categories.** Alerts fall into four categories: infrastructure, player Ping, AP ICMP and AP controller.
  - Player Ping is off by default and must be enabled explicitly. It never affects infrastructure health.
  - AP ICMP and the controller status never stand for each other.
- **Timing and deduplication.**
  - A problem must last `sustain` seconds before it fires.
  - A recovery needs `recover` seconds of OK. Unknown or stale periods never count towards a recovery.
  - A long Unknown period is recorded as withdrawn, not as recovered.
  - One problem is notified once, including across restarts.
- **Retries and audit.** Failed deliveries are retried with backoff, up to 5 attempts within 10 minutes. Every test notification is audited.
- **Testing.** **Never test with a production Feishu group.** In shadow mode a test is only recorded as `suppressed_shadow`.
- **Webhook security.** The webhook accepts only an https URL on the official Feishu/Lark hosts, or a bot token. Tokens never appear in logs or pages.

## 6. Backup, archive and restore

**Instance backups** are encrypted and authenticated.

- Create one with `monitor backup-create`.
- Verify one with `monitor backup-verify -dir <dir>`.
- Restore one to an isolated path with `monitor backup-restore -dir <dir> -target <new path>`.

Backups need `/var/lib/monitor-v2/keys`. When you keep backups on another host, store the key directory securely with them.

**Workspace archives** cover one Workspace that is not active.

1. Create the archive with `archive-create -workspace <ID>`.
2. Check it with `archive-verify -id <archive id>`.
3. Run an isolated restore drill with `archive-restore-drill -id <archive id> -target <new path>`.

An archive holds only that Workspace's rows. Credentials are stripped, and the archive is encrypted and signed. Prometheus time series are shared by all Workspaces, so they are not included; the manifest states why.

An archive removes `archive_missing` from the delete eligibility only when all of these hold:

- it was verified;
- its isolated restore drill passed;
- it belongs to the current lifecycle generation.

V2 never deletes history automatically.

## 7. Sampling profile (after cut-over)

V1 keeps its default player Ping sampling of 5 s. The V2 2 s profile is applied explicitly, and only after the Owner signs the cut-over.

```bash
sudo /opt/monitor-v2/current/deploy/scrape-profile.sh plan --v1-dir <V1 directory>
```

```bash
sudo /opt/monitor-v2/current/deploy/scrape-profile.sh apply --v1-dir <V1 directory> --confirm-cutover
```

- `apply` is refused in shadow mode.
- `apply` loads the V2 profile with `--env-file` after the V1 `.env` and recreates the Prometheus and Bigscreen services. It never edits V1 files.
- `revert` restores the V1 values.

## 8. Upgrade and tiered rollback

To upgrade, run this from the extracted new version:

```bash
sudo ./deploy/upgrade.sh
```

The upgrade runs these steps:

1. Verify the package.
2. Take an authenticated backup online with the old version.
3. Install the new release. The old one is kept as `previous`.
4. Stop the service, migrate, start it, and check readiness.

If the new version fails before it changes the schema, the program is rolled back automatically. If it fails after a schema change, the service stays stopped and the upgrade prints the data rollback command for an Owner decision.

```bash
sudo /opt/monitor-v2/current/deploy/rollback.sh --level program
```

```bash
sudo /opt/monitor-v2/current/deploy/rollback.sh --level data --backup <backup dir> --with-program
```

- **Program rollback** is refused when the previous release cannot open the current schema.
- **Data rollback** takes these steps:
  1. Verify the backup.
  2. Restore it to an isolated path.
  3. Move the current database to `pre-rollback-<time>/`, where it is kept and never deleted.
  4. Promote the restored copy.

Every action is logged in `/var/lib/monitor-v2/deploy.log`.

## 9. Uninstall

```bash
sudo /opt/monitor-v2/current/deploy/uninstall.sh
```

By default only the service and the program are removed. The configuration, database, keys, backups, archives and logs stay.

A full purge needs all three of these options:

- `--purge-data`;
- `--backup <dir>`, a backup kept outside the data directory that verifies;
- `--confirm-host <hostname>`.

Before anything is removed, the purge copies the keys next to the backup.

## 10. 72-hour stability acceptance

```bash
/opt/monitor-v2/current/bin/v2soak -url http://127.0.0.1:8080 -pid "$(systemctl show -p MainPID --value monitor-v2)" -data-dir /var/lib/monitor-v2 -duration 72h -out <new dir>
```

The tool only reads. It samples:

- `/readyz`;
- process memory, threads and open files;
- database and WAL size;
- the number of sent notifications.

It writes `samples.jsonl` and `report.json`.

The verdict is `passed_72h` only if at least 72 hours were actually sampled and every threshold held. A shorter run is at most `short_run_passed` and never replaces the 72-hour gate. In shadow mode, any sent notification fails the run.

## 11. Troubleshooting

- Service log: `journalctl -u monitor-v2`. Readiness: `curl -s http://127.0.0.1:8080/readyz`.
- Recovery operations without a finished record: `monitor recovery-status`.
- WAL state: `monitor wal-status`.
