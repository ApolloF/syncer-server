# Monitoring

What the server tells you: JSON log lines on stdout, health checks, and Prometheus metrics on a port of their own. Nothing leaves the server on its own; you read these, or something you run does.

## Behind a proxy: tell the server which one

Sign-in limits, the log and the ban tools all work on the client's address. Behind a reverse proxy that address is the proxy's, unless the server is told to believe the proxy's `X-Forwarded-For`:

```sh
SYNCER_TRUSTED_PROXIES=172.18.0.0/16
```

A comma or space separated list of addresses and CIDRs: your proxy, nothing wider. Rules:

- The header counts only when the connection comes from one of those networks. From anyone else it is ignored, so nobody can pick the address that ends up in the log.
- The header is read from the right, and the first address that is not itself a trusted proxy is the client. What a client wrote further left is never used.
- Only `X-Forwarded-For` is read, not `X-Real-IP` or `Forwarded`. Make sure your proxy sets it (Caddy, Traefik and Nginx Proxy Manager do).
- Unset trusts no one. A list that trusts every address (`0.0.0.0/0`) stops the start.

If you ban by address and skip this, you ban your own proxy.

## Logs

One JSON object per line on stdout.

A line per request:

```json
{"time":"2026-11-28T12:00:01.2+01:00","level":"INFO","msg":"request","method":"GET","route":"GET /api/v1/games","status":200,"bytes":412,"ms":1.3,"addr":"198.51.100.7","user":"florian","pc":"Desk","request_id":"9f2c4a7b1e0d3a55"}
```

`route` is the matched route pattern, not the path (`GET /api/v1/blobs/{sha256}`), `ms` is the time to answer, `user` and `pc` are empty until a request is signed in. `request_id` is made by the server, also sent back as the `X-Request-Id` header; an id from the client is not used. Paths and query strings are not logged. Server errors (5xx) are logged at level `ERROR`. The container's own healthcheck asks `/healthz` every so often, so expect those lines.

A line per refused credential, and the shape never changes (key order included), so a ban tool can match it exactly:

```json
{"time":"2026-11-28T12:00:02+01:00","level":"WARN","msg":"auth_failed","kind":"login","addr":"198.51.100.7","user":"admin","reason":"bad_password"}
```

- `kind`: `login`, `setup`, `pair`, `invite`, `password` or `token` (a PC's token that the server does not know, for example a PC that was removed).
- `reason`: `bad_password`, `bad_name`, `bad_code`, `bad_token`, `locked` or `rate_limited`.
- `user` is what the caller typed, so it can hold anything: a ban rule must not read it.

Every refusal is one line. A person who mistypes a password once is not a problem; five in a minute are.

`/healthz` answers 200 while the process runs. `/readyz` answers 200 or 503 and names what is wrong (database, retention).

## Metrics

Set `SYNCER_METRICS_LISTEN` to an address, for example `:9090`, and `GET /metrics` answers in the Prometheus text format on that address and only there. The public port has no `/metrics`, and the metrics port serves nothing else. It is off while the variable is empty. There is no sign-in on it: bind it to a network only your scraper is on, and do not publish it through the proxy or to the internet. With Docker, leave it out of `ports` and let Prometheus reach `syncer-server:9090` over a shared network.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `syncer_http_requests_total` | counter | `route`, `code` | Requests since the start. A path no route matches counts under the web pages' catch-all route `/`, never under its own path. |
| `syncer_auth_failures_total` | counter | `kind` | The `auth_failed` lines since the start. |
| `syncer_library_bytes` | gauge | `user` | Bytes a library uses against its quota: files, manifests and unfinished uploads, trash and expired points included. |
| `syncer_library_quota_bytes` | gauge | `user` | The library's quota. |
| `syncer_snapshots` | gauge | `user` | Restore points, expired ones not counted. |
| `syncer_pc_last_backup_timestamp_seconds` | gauge | `user`, `pc` | The PC's last commit. A PC that never backed up has no sample; removed PCs and copies made from another PC's history do not count. Two PCs of one user with the same name show as one, the newer. |
| `syncer_scrub_last_success_timestamp_seconds` | gauge | | When the last scrub finished; 0 if none has. |
| `syncer_corrupt_blobs` | gauge | | Files the scrub found damaged that no PC has uploaded again yet. |
| `syncer_retention_last_run_timestamp_seconds` | gauge | | When the last retention run finished; 0 if none has. |
| `syncer_disk_free_bytes` | gauge | | Free space on the data folder's disk (left out where the system cannot tell). |
| `syncer_build_info` | gauge | `version` | Always 1. |

The gauges are read from the database at every scrape; a scrape that cannot read one answers 500, so `up` goes to 0 instead of a number going quietly stale. The check the tests run is `promtool check metrics`.

Prometheus:

```yaml
scrape_configs:
  - job_name: syncer-server
    static_configs:
      - targets: ["syncer-server:9090"]
```

Alerts worth having:

```yaml
- alert: SyncerNoBackup
  expr: time() - syncer_pc_last_backup_timestamp_seconds > 3 * 86400
- alert: SyncerScrubOverdue
  expr: time() - syncer_scrub_last_success_timestamp_seconds > 9 * 86400
- alert: SyncerCorruptBlobs
  expr: syncer_corrupt_blobs > 0
  for: 2d
- alert: SyncerDiskLow
  expr: syncer_disk_free_bytes < 5 * 1024^3
- alert: SyncerLibraryNearQuota
  expr: syncer_library_bytes / syncer_library_quota_bytes > 0.9
```

## Banning addresses that keep failing

Both examples ban an address that fails five times in a minute. They match only `login`, `setup`, `pair`, `invite` and `password`, not `token`: a PC token is 256 random bits and cannot be guessed, while a PC you removed keeps calling with its old token and would get its home address banned.

The ban has to act where the real address is visible. For traffic that comes through your proxy, the server's host firewall only sees the proxy, so ban at the proxy (CrowdSec has bouncers for Caddy, Traefik and Nginx, and for Cloudflare) or use a firewall chain that sees the client, such as `DOCKER-USER` when the proxy is a container with a published port.

### fail2ban

`/etc/fail2ban/filter.d/syncer-server.conf`:

```ini
[Definition]
# The container's own stdout, and Docker's json-file log of it (quotes escaped).
# Both start at the beginning of the line and run through the fixed keys up to
# addr: what comes after (`user`) is typed by the caller and must never be matched.
failregex = ^\{"time":"[^"]+","level":"WARN","msg":"auth_failed","kind":"(?:login|setup|pair|invite|password)","addr":"<HOST>"
            ^\{"log":"\{\\"time\\":\\"[^"\\]+\\",\\"level\\":\\"WARN\\",\\"msg\\":\\"auth_failed\\",\\"kind\\":\\"(?:login|setup|pair|invite|password)\\",\\"addr\\":\\"<HOST>\\"
ignoreregex =
```

`/etc/fail2ban/jail.d/syncer-server.local`:

```ini
[syncer-server]
enabled  = true
filter   = syncer-server
logpath  = /var/lib/docker/containers/*/*-json.log
maxretry = 5
findtime = 1m
bantime  = 1h
# banaction = iptables-multiport[chain=DOCKER-USER]   # when the proxy is a published container
```

With `logging: driver: journald` use `backend = systemd` and `journalmatch = CONTAINER_NAME=syncer-server` instead of `logpath`. Test the filter with `fail2ban-regex /path/to/a/log /etc/fail2ban/filter.d/syncer-server.conf`.

### CrowdSec

Read the container's output (`/etc/crowdsec/acquis.d/syncer-server.yaml`):

```yaml
source: docker
container_name:
  - syncer-server
labels:
  type: syncer-server
```

Parser, `/etc/crowdsec/parsers/s01-parse/syncer-server.yaml`:

```yaml
name: local/syncer-server
description: syncer-server JSON log lines
filter: "evt.Line.Labels.type == 'syncer-server'"
onsuccess: next_stage
nodes:
  - filter: "JsonExtract(evt.Line.Raw, 'msg') == 'auth_failed'"
    statics:
      - meta: log_type
        value: syncer_auth_failed
      - meta: service
        value: syncer-server
      - meta: source_ip
        expression: "JsonExtract(evt.Line.Raw, 'addr')"
      - meta: kind
        expression: "JsonExtract(evt.Line.Raw, 'kind')"
```

Scenario, `/etc/crowdsec/scenarios/syncer-server-bf.yaml`:

```yaml
type: leaky
name: local/syncer-server-bf
description: "Repeated failed sign-ins on syncer-server"
filter: "evt.Meta.log_type == 'syncer_auth_failed' && evt.Meta.kind in ['login', 'setup', 'pair', 'invite', 'password']"
groupby: evt.Meta.source_ip
capacity: 5
leakspeed: 12s
blackhole: 5m
labels:
  service: syncer-server
  type: bruteforce
  remediation: true
```

Check it with `cscli explain --file <a log file> --type syncer-server`, and see the decisions with `cscli decisions list`.
