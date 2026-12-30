# Local Turso backup

The local backup job writes a full SQLite snapshot of the remote LiteNotes
database into `local-backups/`. Git ignores that directory. The backup includes
database tables and rows (notes, folders, audit history, users, share records,
and attachment metadata); attachment file bytes remain in R2.

The job runs when installed, at login, and hourly while this Mac is awake and
online. It atomically refreshes `litenotes-latest.sqlite` and keeps one daily
snapshot for 35 days. The backup program checks SQLite integrity and foreign
keys, verifies each copied table's row count, and preserves SQLite's
auto-increment sequence state before publishing a snapshot. Files are mode
`0600`; the containing folder is mode `0700`. FileVault is enabled on the
current Mac.

## Configure

Store only the database URL and a database token outside the repository in
`~/.config/litenotes/backup.env`. A read-only token is preferred for this job:

```sh
TURSO_DATABASE_URL=libsql://example-org.turso.io
TURSO_AUTH_TOKEN='read-only-token'
```

Set the file to mode `0600`, then build and install the job:

```sh
mkdir -p build
go build -o build/litenotes-localbackup ./cmd/localbackup
scripts/install-local-backup-launchd.sh
```

To run a backup manually, use `scripts/backup-turso-local.sh`. Logs are written
to `~/Library/Logs/litenotes-backup.log`; they contain counts and status, never
note content or the database token.

## Restore

`local-backups/litenotes-latest.sqlite` is a normal SQLite database. Check it
before restoring:

```sh
sqlite3 local-backups/litenotes-latest.sqlite 'PRAGMA integrity_check;'
```

For a full restore to Turso, create a replacement database, dump this SQLite
file to SQL, and import the dump with the Turso CLI. Keep the current database
untouched until the restored database has been checked and the application
connects successfully.
