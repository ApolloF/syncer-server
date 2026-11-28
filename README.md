# Syncer Server

A backup server you host yourself for [Syncer](https://github.com/ApolloF/syncer), the app that keeps PC game saves in sync between your Windows PCs.

**Not released yet.** The server itself is built: backups, restore points, users, PCs and the web pages work. The Syncer side that backs up to it is still being written.

## What it is

- One container and one data folder, behind your own reverse proxy.
- Syncer backs up to it and restores from it, next to (or instead of) its backup folder.
- Restore points with history. A file that didn't change is stored once, also across your PCs.
- A PC can add restore points and read them, never delete them. Deleting for good happens in the server's web pages, after signing in.
- Several users, each with their own library, quota and PCs. No open sign-up.
- Every file is checked by its SHA-256 on upload, on download and in a weekly scrub.
- No telemetry, no update check, no outbound connections at all (a test makes sure of it).

It is not end-to-end encrypted: whoever runs the server can read the saves on it, and the file paths in them, which often contain Windows user names. Run it yourself, or use one run by someone you trust.

## Run it

A compose file (the one in this repo also builds the image from source):

```yaml
services:
  syncer-server:
    image: ghcr.io/apollof/syncer-server:latest
    restart: unless-stopped
    ports:
      - "8080:8080"
    environment:
      SYNCER_PUBLIC_URL: https://saves.example.com
    volumes:
      - syncer-data:/data
    read_only: true
    user: "65532:65532"
    cap_drop: [ALL]
    security_opt:
      - no-new-privileges:true

volumes:
  syncer-data:
```

```sh
SYNCER_PUBLIC_URL=https://saves.example.com docker compose up -d
```

On the first start, while there are no users yet, the server prints a setup token to its log (`docker compose logs syncer-server`). Open `<SYNCER_PUBLIC_URL>/setup` and use it to create the admin. A new token is made at every start until then; to pick it yourself, set `SYNCER_SETUP_TOKEN` (at least 20 characters). Once the admin exists, `/setup` is gone. Add more people on the Users page, and pair a PC on the PCs page: it shows a link to paste into Syncer.

Without Docker: `SYNCER_PUBLIC_URL=http://localhost:8080 SYNCER_DATA=./data go run ./cmd/syncer-server`.

### Settings

| Variable | Default | |
|---|---|---|
| `SYNCER_PUBLIC_URL` | (required) | The address people reach the server at: `https://` and a host name, no path. Pairing links and the sign-in cookie use it. The server won't start without it. |
| `SYNCER_DATA` | `/data` | The data folder. A local filesystem, not NFS or SMB. |
| `SYNCER_LISTEN` | `:8080` | Where the server listens, in plain HTTP for the proxy. |
| `SYNCER_TRUSTED_PROXIES` | (none) | Your proxy's addresses or CIDRs, whose `X-Forwarded-For` is believed. See [docs/monitoring.md](docs/monitoring.md). |
| `SYNCER_MIN_FREE_GIB` | `2` | Below this much free disk every upload is refused. |
| `SYNCER_METRICS_LISTEN` | (off) | An address of its own for Prometheus metrics, like `:9090`. |
| `SYNCER_SETUP_TOKEN` | (printed) | The setup token, if you want to choose it. |
| `SYNCER_SCRUB_MBPS` | `50` | How fast the weekly scrub reads, in MB/s. |

Everything else (quotas, how long restore points are kept) is set in the web pages.

With an `http://` address the session cookie goes without the Secure flag and the server says so in its log. That's fine on your own network; use HTTPS before you put it on the internet.

### Behind a reverse proxy

The server does no TLS; your proxy does. A PC sends files in parts of up to 16 MiB, so the proxy must accept request bodies of at least 32 MiB and must not cut a slow upload short: a 16 MiB part over a slow line can take a few minutes. (16 MiB parts also fit Cloudflare Tunnel's 100 MB limit.) Set `SYNCER_TRUSTED_PROXIES` to the proxy's network so sign-in limits and logs see the real addresses.

Caddy:

```
saves.example.com {
	request_body {
		max_size 32MB
	}
	reverse_proxy syncer-server:8080
}
```

Traefik, as labels on the service (Traefik 3 cuts requests after 60 s by default, so raise `readTimeout` on the entry point, for example `--entryPoints.websecure.transport.respondingTimeouts.readTimeout=600s`):

```yaml
    labels:
      - traefik.enable=true
      - traefik.http.routers.syncer.rule=Host(`saves.example.com`)
      - traefik.http.routers.syncer.entrypoints=websecure
      - traefik.http.routers.syncer.tls.certresolver=letsencrypt
      - traefik.http.services.syncer.loadbalancer.server.port=8080
```

Nginx Proxy Manager: a proxy host for `syncer-server` port 8080 with SSL on, and in its Advanced tab:

```
client_max_body_size 32m;
proxy_read_timeout 600s;
proxy_send_timeout 600s;
```

The server has its own limits too: 10 s to send the request headers, 120 s for an idle connection, and a request body slower than 16 KiB/s on average after its first 30 s is cut off.

## Running it

- Health: `/healthz` (the process is up) and `/readyz` (database, data folder, disk, clock). Logs, metrics and ban-tool examples: [docs/monitoring.md](docs/monitoring.md).
- Backups of the server and how to restore them: [docs/backup-and-restore.md](docs/backup-and-restore.md). Short version: copy the data folder with any tool while it runs.
- Commands, with `docker compose exec syncer-server /syncer-server <command>` or `docker compose run --rm syncer-server <command>`:
  - `verify` checks every blob and restore point (`--repair` also drops rows whose manifest is gone). Run it with the server stopped.
  - `rebuild-index` adds restore points written after the database copy you restored. Server stopped.
  - `user reset-password <name>` sets a new password; it asks for it, or reads it from stdin. It signs that user out everywhere.
  - `version`.

## Releases

A release has the image `ghcr.io/apollof/syncer-server:<version>` for amd64 and arm64, Linux binaries, a `SHA256SUMS` file signed with this repo's release key, and build provenance for the image and each binary. [SECURITY.md](SECURITY.md) says how to check them.

## Design

[docs/design.md](docs/design.md) has the decisions, the API, the storage layout, the threat model and the build plan. [docs/mock.html](docs/mock.html) has the diagrams and the UI mock (open it in a browser).

Thoughts on the design are welcome in an issue. Security issues: see [SECURITY.md](SECURITY.md).

## License

[AGPL-3.0](LICENSE)
