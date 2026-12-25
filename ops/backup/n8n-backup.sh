#!/bin/sh
# Nightly encrypted backup of n8n (SQLite) on lead-parser. Cron: /etc/cron.d/n8n-backup at 03:40 Europe/Madrid.
# READ-ONLY on the source: the database is opened with mode=ro and copied with VACUUM INTO, n8n keeps running.
#
# The execution log is removed from the COPY (it holds guest data and is most of the live size), then the copy,
# the n8n config (with the encryption key), its folders and /opt/n8n-files go into one archive encrypted with
# the PUBLIC key in /etc/backup-age-recipient.txt. Kept 7 days on the server, 30 days in R2.
# Freshness is checked on the Arena server by backup-check.sh. Restore: runbook, scenario H.
set -u
umask 077

V=${V:-/var/lib/docker/volumes/lidgen-n8n-4v8qte_n8n_data-lidgen-n8n-4v8qte/_data}
DIR=${DIR:-/var/backups/n8n}
BUCKET=${BUCKET:-r2:arena-platform/n8n-encrypted}
RECIPIENT=${RECIPIENT:-/etc/backup-age-recipient.txt}
FILES=${FILES:-/opt/n8n-files}
LOG=${LOG:-/var/log/n8n-backup.log}
MIN_FREE_KB=${MIN_FREE_KB:-3145728}   # 3 GB
STAMP=$(date -u +%Y%m%d-%H%M%S)
NAME="n8n_${STAMP}.tgz.age"
OUT="$DIR/$NAME"
TMP="$DIR/tmp"

log() { echo "$(date -u +%FT%TZ) $*" >> "$LOG"; }
die() { log "FAILED n8n $*"; exit 1; }

mkdir -p "$DIR" && chmod 700 "$DIR" || die "cannot create $DIR"
exec 9>"$DIR/.lock"
flock -n 9 || die "another run holds the lock"

# only the lock holder gets here, so anything left in tmp belongs to a killed run
cleanup() { rm -rf "${TMP:?}"; rm -f "${OUT:?}.part"; }
cleanup
rm -f "${DIR:?}"/*.part
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
mkdir -p "$TMP" && chmod 700 "$TMP" || die "cannot create $TMP"
# VACUUM writes its own temporary file, keep that plaintext inside tmp too
export SQLITE_TMPDIR="$TMP" TMPDIR="$TMP"

renice -n 19 -p $$ >/dev/null 2>&1 || true
ionice -c3 -p $$ >/dev/null 2>&1 || true

[ -s "$RECIPIENT" ] || die "no recipient key"
[ -f "$V/database.sqlite" ] || die "database not found"
[ -s "$V/config" ] || die "n8n config not found"
FREE=$(df -Pk "$DIR" | awk 'NR==2 {print $4}')
[ "${FREE:-0}" -ge "$MIN_FREE_KB" ] || die "not enough free space: ${FREE:-0} KB"

# 1. snapshot
SNAP="$TMP/database.sqlite"
sqlite3 -bail -cmd '.timeout 60000' "file:$V/database.sqlite?mode=ro" "VACUUM INTO '$SNAP'" >/dev/null 2>>"$LOG" \
  || die "snapshot failed"

TABLES=$(sqlite3 -bail "$SNAP" "select name from sqlite_master where type='table'
  and (name in ('execution_data','execution_metadata','execution_entity') or name glob 'execution_annotation*')") \
  || die "cannot read the snapshot"
SQL="PRAGMA foreign_keys=OFF;"
for t in $TABLES; do SQL="$SQL DELETE FROM \"$t\";"; done
sqlite3 -bail "$SNAP" "$SQL VACUUM;" >/dev/null 2>>"$LOG" || die "cannot remove the execution log from the copy"

# 2. checks
CHECK=$(sqlite3 -bail "$SNAP" 'PRAGMA integrity_check' 2>>"$LOG")
[ "$CHECK" = "ok" ] || die "integrity_check failed"
WF=$(sqlite3 -bail "$SNAP" 'select count(*) from workflow_entity' 2>>"$LOG")
CR=$(sqlite3 -bail "$SNAP" 'select count(*) from credentials_entity' 2>>"$LOG")
[ "${WF:-0}" -gt 0 ] || die "no workflows in the copy"
[ "${CR:-0}" -gt 0 ] || die "no credentials in the copy"

# The key stays in a shell variable and reaches openssl through a file descriptor, never through arguments.
# The decrypted text is only piped into head, it is not printed or stored.
KEY=$(sqlite3 :memory: "select json_extract(cast(readfile('$V/config') as text), '\$.encryptionKey')" 2>/dev/null)
[ -n "$KEY" ] || die "no encryptionKey in the n8n config"
KEYCHECK=$(sqlite3 -bail "$SNAP" "select data from credentials_entity where data like 'U2FsdGVkX1%'" | {
  RES=none
  while read -r d; do
    RES=bad
    first=$(printf '%s' "$d" | openssl enc -d -aes-256-cbc -md md5 -a -A -pass fd:3 2>/dev/null 3<<KEYEOF | head -c 1
$KEY
KEYEOF
    )
    if [ "$first" = "{" ]; then RES=ok; break; fi
  done
  echo "$RES"
})
unset KEY first
case "$KEYCHECK" in
  ok)   ;;
  none) log "KEYCHECK skipped: no credentials in the known format" ;;
  *)    die "the encryption key does not decrypt any credential" ;;
esac

# 3. archive and encrypt
set -- -C "$TMP" database.sqlite -C "$V" config
for d in nodes files ssh git binaryData; do
  [ ! -e "$V/$d" ] || set -- "$@" "$d"
done
[ ! -d "$FILES" ] || set -- "$@" -C "$(dirname "$FILES")" "$(basename "$FILES")"
tar czf "$TMP/n8n.tgz" "$@" 2>>"$LOG"
TRC=$?
[ "$TRC" -le 1 ] || die "tar rc=$TRC"   # 1 = a file changed while n8n was writing it
age -R "$RECIPIENT" -o "$OUT.part" "$TMP/n8n.tgz" 2>>"$LOG" || die "encryption failed"
mv "$OUT.part" "$OUT" || die "cannot rename the archive"
rm -rf "${TMP:?}"
SIZE=$(wc -c < "$OUT" | tr -d ' ')
log "OK     n8n archive=$NAME size=$SIZE workflows=$WF credentials=$CR"

# 4. off-site copy, verification, retention
rclone copy "$OUT" "$BUCKET" --retries 3 >> "$LOG.rclone" 2>&1 || die "upload to R2"
RSIZE=$(rclone lsf "$BUCKET/$NAME" --format s 2>>"$LOG.rclone")
[ "$RSIZE" = "$SIZE" ] || die "R2 size differs: local=$SIZE remote=${RSIZE:-none}"
LMD5=$(md5sum "$OUT" | cut -d' ' -f1)
RMD5=$(rclone md5sum "$BUCKET/$NAME" 2>>"$LOG.rclone" | cut -d' ' -f1)
[ "$RMD5" = "$LMD5" ] || die "R2 md5 differs"
log "OK     n8n uploaded to R2 and verified"

find "$DIR" -maxdepth 1 -name 'n8n_*.tgz.age' -mtime +7 -delete
rclone delete "$BUCKET" --include 'n8n_*' --min-age 30d >> "$LOG.rclone" 2>&1 || log "WARN   n8n R2 retention failed"

tail -n 2000 "$LOG.rclone" > "$LOG.rclone.tmp" 2>/dev/null && mv "$LOG.rclone.tmp" "$LOG.rclone"
exit 0
