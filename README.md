# Syncer Server

A backup server you host yourself for [Syncer](https://github.com/ApolloF/syncer), the app that keeps PC game saves in sync between your Windows PCs.

**In development.** The server starts, sets up its data folder and answers `/healthz`; backups, sign-in and the web pages are not built yet.

## What it will be

- One container and one data folder, behind your own reverse proxy.
- Syncer backs up to it and restores from it, next to (or instead of) its backup folder.
- Restore points with history. A file that didn't change is stored once, also across your PCs.
- A PC can add restore points and read them, never delete them. Deleting for good happens in the server's web pages, after signing in.
- Several users, each with their own library, quota and PCs. No open sign-up.
- Every file is checked by its SHA-256 on upload, on download and in a weekly scrub.
- No telemetry and no outbound connections.

It is not end-to-end encrypted in the first version: whoever runs the server can read the saves on it. Run it yourself, or use one run by someone you trust.

## Run it

```sh
SYNCER_PUBLIC_URL=https://saves.example.com docker compose up -d
```

`SYNCER_PUBLIC_URL` is required: the address people reach the server at, a host name without a path. The server stops at start with a one-line error if it is missing or not a URL. The container runs as a non-root user with a read-only root filesystem; the data lives in the `/data` volume. Check it with `curl http://localhost:8080/healthz`.

Without Docker: `SYNCER_PUBLIC_URL=http://localhost:8080 SYNCER_DATA=./data go run ./cmd/syncer-server`.

On the first start, while there are no users yet, the server prints a setup token to its log; open `<SYNCER_PUBLIC_URL>/setup` and use it to create the admin. A new token is made at every start until then. To pick it yourself, set `SYNCER_SETUP_TOKEN` (at least 20 characters). Once the admin exists, `/setup` is gone. With an `http://` address the session cookie goes without the Secure flag, so put the server behind an HTTPS proxy before you use it over the internet.

## Design

[docs/design.md](docs/design.md) has the decisions, the API, the storage layout, the threat model and the build plan. [docs/mock.html](docs/mock.html) has the diagrams and the UI mock (open it in a browser).

Thoughts on the design are welcome in an issue. Security issues: please email me@apollof.nl instead of opening a public issue.

## License

[AGPL-3.0](LICENSE)
