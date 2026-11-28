# Backing up and restoring the server

Everything the server has is in its data folder (`SYNCER_DATA`, `/data` in the container). Back that folder up and you can bring the server back.

## Back up

Copy the whole data folder with any file-level tool (your NAS backup, restic, borg, rsync, a snapshot of the volume) while the server runs. There is nothing to stop, dump or export first.

This works while backups are running because of how the server writes:

- Blobs and manifests are written once (temp file, fsync, rename) and never changed, so a copy has each of them whole or not at all.
- Every restore point is written as a manifest file before its database row, so a manifest newer than the database copy in your backup can be added back.
- Once per UTC day (at the first start of the day, or within the hour after midnight) the server writes a consistent copy of its database to `db-backups/`, and keeps 7. A copy that is there is never replaced, so restarting a damaged server later that day keeps the good copy. If the live database in your backup was caught mid-write, that copy is the way back.
- `security.log` records removed PCs, removed users and password changes. It is replayed at every start, so an old database cannot bring back a PC you removed.

The folder must be on a local filesystem, not NFS or SMB (SQLite's locking needs it). `tmp/` holds uploads in progress; you can leave it out of the backup.

## Restore

1. Stop the server: `docker compose stop syncer-server`.
2. Copy the data folder back. In the container the files belong to user 65532 (`nonroot`); keep that owner.
3. Start it: `docker compose start syncer-server`. `/readyz` should answer `{"status":"ok"}`, you can sign in, and the Games page lists your games.
4. Check every blob and restore point (stop the server for this): `docker compose run --rm syncer-server verify`. It ends with "every restore point can be restored", or lists the ones that can't be.

If the server's log says that manifests the index lacks have no row, the database in your copy is older than some restore points: stop the server and run `rebuild-index` (step 7). The server keeps those restore points until then.

If the server does not start, or `verify` reports the database as damaged, use the nightly copy:

5. With the server stopped, move `syncer-server.db`, `syncer-server.db-wal` and `syncer-server.db-shm` out of the data folder.
6. Copy the newest `db-backups/syncer-server-<yyyymmdd>.db` to `syncer-server.db`.
7. `docker compose run --rm syncer-server rebuild-index` adds the restore points whose manifests were written after that copy.
8. `docker compose run --rm syncer-server verify --repair` drops rows whose manifest file is gone and checks everything again.
9. Start the server.

Without Docker, run the same commands as `syncer-server verify` and so on with `SYNCER_DATA` set to the folder.

### What a restore from a copy loses

The restore points in the copy come back. Changes made after the copy are lost: pairings, labels, pins, trash and retention settings. A PC paired after the copy has to be paired again (`rebuild-index` lists its restore points as from a removed PC). Restore points made after the copy are gone too, but each PC's next backup sends its current saves again, because the server no longer has them as that PC's latest.

What can't come back, on purpose: a PC or user removed after the copy stays removed. A user whose password changed after the copy is signed out and can't sign in with either password until you set a new one:

```sh
docker compose exec -it syncer-server /syncer-server user reset-password <name>
```

It asks for the password twice without showing it. To pipe it in instead: `printf '%s\n' "$PASSWORD" | docker compose exec -T syncer-server /syncer-server user reset-password <name>`. The password is never taken from the command line. The command works while the server runs, ends every session of that user and writes the reset to the audit log.

An upload that was half sent when the copy was taken comes back as a pending upload. The PC carries on from where the restored server says it is; the server checks the whole file against its hash before keeping it, so a part that doesn't line up can't get in, and an upload nobody finishes is dropped after 48 hours.

### The first day

No database copy is made while the server has no users, since `rebuild-index` would skip every restore point on such a copy ("the database has no user ..."). The first copy is made within an hour of setting up the admin; there is no need to restart for it.

## The restore drill

Done on 2026-11-28 with the server from this repository at the commit that added this file, on Linux, with the Go client in `client/` as the PC.

1. Started a server on an empty data folder, set up the admin on `/setup`, made a pairing link on the PCs page and paired a PC with it.
2. The PC backed up three games (20 files each) and a second restore point of one of them: 4 restore points, 62 blobs.
3. Restarted the server (so `db-backups/` had a copy with the user in it), then the PC started a 64 MiB file in 16 MiB parts at about 2 MiB/s, and committed a small game while that ran.
4. With the upload about half way (31 of 64 MiB in `tmp/`), copied the data folder with `cp -a` while the server kept running. The upload then finished on the live server.
5. Started a fresh server on the copy. `/readyz` said ok, sign-in worked, and the PC's client listed 5 games and 6 restore points; it fetched all 66 files (69.5 MB) and every hash matched. The half-sent upload was not a restore point, as expected. The PC then backed up a new game to the restored server without trouble.
6. `verify` on the copy: "checked 68 blobs and 7 manifests ... every restore point can be restored", exit 0.
7. On a second copy of the same backup, deleted `syncer-server.db` and its `-wal` and `-shm`, put the nightly copy in its place, and ran `rebuild-index`: "added snapshot ... added 1 restore points" (the game committed after the nightly copy). `verify --repair`: "checked 66 blobs and 6 manifests ... every restore point can be restored". A server on it listed the same 5 games and 6 restore points, and every file fetched with a matching hash.

The first round of the drill, before the restart in step 3, showed why "The first day" above is how it is: the copy itself came back whole (4 restore points, `verify` clean), but `rebuild-index` on the nightly copy from the very first start skipped every manifest because that copy had no users yet. The server at that time copied at every start; it now makes no copy before the first user and never replaces a day's copy.
