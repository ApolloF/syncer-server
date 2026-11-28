# Syncer Server

A backup server you host yourself for [Syncer](https://github.com/ApolloF/syncer), the app that keeps PC game saves in sync between your Windows PCs.

**In development. There is nothing to run yet.** This repository starts with the design; the code follows.

## What it will be

- One container and one data folder, behind your own reverse proxy.
- Syncer backs up to it and restores from it, next to (or instead of) its backup folder.
- Restore points with history. A file that didn't change is stored once, also across your PCs.
- A PC can add restore points and read them, never delete them. Deleting for good happens in the server's web pages, after signing in.
- Several users, each with their own library, quota and PCs. No open sign-up.
- Every file is checked by its SHA-256 on upload, on download and in a weekly scrub.
- No telemetry and no outbound connections.

It is not end-to-end encrypted in the first version: whoever runs the server can read the saves on it. Run it yourself, or use one run by someone you trust.

## Design

[docs/design.md](docs/design.md) has the decisions, the API, the storage layout, the threat model and the build plan. [docs/mock.html](docs/mock.html) has the diagrams and the UI mock (open it in a browser).

Thoughts on the design are welcome in an issue. Security issues: please email me@apollof.nl instead of opening a public issue.

## License

[AGPL-3.0](LICENSE)
