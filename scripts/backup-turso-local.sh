#!/bin/sh
set -eu
umask 077

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
ENV_FILE=${LITENOTES_BACKUP_ENV:-"$HOME/.config/litenotes/backup.env"}

if [ ! -r "$ENV_FILE" ]; then
	printf '%s\n' "Local LiteNotes backup is not configured: $ENV_FILE is missing or unreadable." >&2
	exit 2
fi

set -a
. "$ENV_FILE"
set +a

exec "$REPO_ROOT/build/litenotes-localbackup" -out "$REPO_ROOT/local-backups" -retention-days 35
