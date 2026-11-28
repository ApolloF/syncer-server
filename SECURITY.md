# Security

## Reporting a problem

Please email me@apollof.nl instead of opening a public issue. Say what you found and how to reproduce it. Fixes go into a new release; only the newest one is supported.

## What the server protects, and how

The threat model is in [docs/design.md](docs/design.md) (section Architecture, "Threat model"). In short:

- A PC's token can add and read restore points, never delete them. Deleting for good, unpinning and retention live in the web pages behind a password.
- Each user's library is taken from the credential, never from the request. Files are stored by their hash; a path a PC sends never becomes a path on disk.
- Passwords are hashed with argon2id. Sign-in is limited per address and per user name, and failures are logged in a fixed shape for CrowdSec or fail2ban ([docs/monitoring.md](docs/monitoring.md)).
- Slow clients are cut off: 10 s for the headers, and a body slower than 16 KiB/s after 30 s.
- The server opens no outbound connection: no telemetry, no update check. A test runs the whole server with every dial hooked and fails on the first one.
- Not protected: the saves from whoever runs the server. There is no end-to-end encryption yet.

## Checking a release

Each release has `SHA256SUMS`, signed with this repo's own release key, and build provenance from GitHub Actions for the image and each binary.

The public key is [release-signing-key.pub](release-signing-key.pub) in this repo (OpenSSH's allowed-signers format), fingerprint `SHA256:/VCmbo8EI9VETCfYIE1BqE6Hhoe6cw82VvpyInOT2Yk`. Check the signature, then the files:

```sh
ssh-keygen -Y verify -f release-signing-key.pub -I syncer-server-release -n syncer-server-release \
  -s SHA256SUMS.sig < SHA256SUMS
sha256sum -c SHA256SUMS --ignore-missing
```

Check that a binary or the image was built by this repo's release workflow (needs the GitHub CLI):

```sh
gh attestation verify syncer-server_v0.1.0_linux_amd64 --repo ApolloF/syncer-server
gh attestation verify oci://ghcr.io/apollof/syncer-server:0.1.0 --repo ApolloF/syncer-server
```

The private key exists only as the repository secret `RELEASE_SIGNING_KEY`; only a run for a `v*` tag can read it. If it ever leaks, or a release is signed with a key that is not in this file, the key is replaced, the change is said in the next release's notes, and older signatures stay checkable against the old key in the history of this file.
