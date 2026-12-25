#!/bin/sh
# Full run of n8n-backup.sh on a fake database and key, with a temporary age key pair and a stub rclone.
# Needs sqlite3, age, openssl: docker run --rm -v <repo>/ops/backup:/w ubuntu:24.04 (install them, sh /w/test_n8n_backup.sh)
set -u
SCRIPT="$(cd "$(dirname "$0")" && pwd)/n8n-backup.sh"
T=$(mktemp -d) || exit 1
trap 'rm -rf "${T:?}"' EXIT
PASSED=0; FAILED=0
ok()    { PASSED=$((PASSED+1)); echo "ok   $1"; }
bad()   { FAILED=$((FAILED+1)); echo "FAIL $1"; }
check() { d=$1; shift; if "$@" >/dev/null 2>&1; then ok "$d"; else bad "$d"; fi; }

mkdir -p "$T/bin" "$T/remote" "$T/v/nodes" "$T/v/ssh" "$T/n8n-files"
cat > "$T/bin/rclone" <<'STUB'
#!/bin/sh
p() { echo "$FAKE_REMOTE/${1#r2:arena-platform/n8n-encrypted}"; }
case "$1" in
  copy)   cp "$2" "$FAKE_REMOTE/" ; [ -z "${FAKE_CORRUPT:-}" ] || printf x >> "$FAKE_REMOTE/$(basename "$2")" ;;
  lsf)    wc -c < "$(p "$2")" | tr -d ' ' ;;
  md5sum) md5sum "$(p "$2")" ;;
  delete) : ;;
  *)      exit 2 ;;
esac
STUB
chmod +x "$T/bin/rclone"

age-keygen -o "$T/identity" 2>/dev/null
age-keygen -y "$T/identity" > "$T/recipient"

FAKEKEY='fake/Key+0123456789abcdefABCDEF'
printf '{\n\t"encryptionKey": "%s"\n}\n' "$FAKEKEY" > "$T/v/config"
CRED=$(printf '{"token":"fake-secret"}' | openssl enc -aes-256-cbc -md md5 -salt -a -A -pass "pass:$FAKEKEY" 2>/dev/null)
sqlite3 "$T/v/database.sqlite" "PRAGMA journal_mode=WAL;
  create table workflow_entity(id text, name text); insert into workflow_entity values('1','wf');
  create table credentials_entity(id text, data text); insert into credentials_entity values('1','$CRED');
  create table execution_entity(id integer);    insert into execution_entity values(1);
  create table execution_data(data text);       insert into execution_data values('GUEST-PERSONAL-DATA');
  create table execution_metadata(v text);      insert into execution_metadata values('x');
  create table execution_annotations(v text);   insert into execution_annotations values('x');
  create table execution_annotation_tags(v text); insert into execution_annotation_tags values('x');" >/dev/null
echo node > "$T/v/nodes/n.txt"; echo ssh > "$T/v/ssh/k"; echo up > "$T/n8n-files/f.txt"

run() { # case name; extra env comes from the caller
  D="$T/$1"; L="$T/$1.log"
  PATH="$T/bin:$PATH" FAKE_REMOTE="$T/remote" V="$T/v" DIR="$D" LOG="$L" FILES="$T/n8n-files" \
    RECIPIENT="$T/recipient" MIN_FREE_KB="${MIN_FREE_KB:-1024}" sh "$SCRIPT"
}
no_plaintext() { [ -z "$(find "$1" -type f ! -name '*.age' ! -name .lock)" ] && [ ! -e "$1/tmp" ]; }

# 1. good run
SUM=$(sha256sum "$T/v/database.sqlite")
run good; RC=$?
check "good run exits 0" [ "$RC" -eq 0 ]
check "log says uploaded and verified" grep -q 'OK     n8n uploaded to R2 and verified' "$T/good.log"
check "no FAILED or KEYCHECK lines" sh -c "! grep -qE 'FAILED|KEYCHECK' '$T/good.log'"
check "source database unchanged" [ "$SUM" = "$(sha256sum "$T/v/database.sqlite")" ]
check "no plaintext left" no_plaintext "$T/good"
check "key not in the log" sh -c "! grep -qF '$FAKEKEY' '$T/good.log'"
A=$(ls "$T/remote"/n8n_*.tgz.age 2>/dev/null | head -1)
mkdir "$T/x"
check "archive decrypts and unpacks" sh -c "age -d -i '$T/identity' -o '$T/x.tgz' '$A' && tar xzf '$T/x.tgz' -C '$T/x'"
for f in database.sqlite config nodes/n.txt ssh/k n8n-files/f.txt; do check "archive has $f" [ -f "$T/x/$f" ]; done
q() { sqlite3 "$T/x/database.sqlite" "$1"; }
check "workflows kept" [ "$(q 'select count(*) from workflow_entity')" = 1 ]
check "credentials kept" [ "$(q 'select data from credentials_entity')" = "$CRED" ]
for t in execution_entity execution_data execution_metadata execution_annotations execution_annotation_tags; do
  check "$t is empty" [ "$(q "select count(*) from $t")" = 0 ]
done
check "guest data not in the copy file" sh -c "! grep -qa GUEST-PERSONAL-DATA '$T/x/database.sqlite'"

# 2. wrong key
cp "$T/v/config" "$T/config.good"
echo '{"encryptionKey":"wrong-key"}' > "$T/v/config"
run badkey; RC=$?
check "bad key exits 1" [ "$RC" -eq 1 ]
check "bad key logs FAILED" grep -q 'FAILED n8n the encryption key' "$T/badkey.log"
check "bad key leaves no archive" [ -z "$(find "$T/badkey" -name '*.age*')" ]
check "bad key leaves no plaintext" no_plaintext "$T/badkey"
cp "$T/config.good" "$T/v/config"

# 3. upload that does not match
FAKE_CORRUPT=1; export FAKE_CORRUPT
run corrupt; RC=$?
unset FAKE_CORRUPT
check "corrupted upload exits 1" [ "$RC" -eq 1 ]
check "corrupted upload logs FAILED" grep -q 'FAILED n8n R2 size differs' "$T/corrupt.log"

# 4. not enough space
MIN_FREE_KB=999999999999; run nospace; RC=$?; unset MIN_FREE_KB
check "no space exits 1" [ "$RC" -eq 1 ]
check "no space logs FAILED" grep -q 'FAILED n8n not enough free space' "$T/nospace.log"

# 5. second run while the lock is held
mkdir -p "$T/locked"
( flock 9; run locked 9>&- ) 9>"$T/locked/.lock"; RC=$?
check "locked run exits 1" [ "$RC" -eq 1 ]
check "locked run logs FAILED" grep -q 'FAILED n8n another run' "$T/locked.log"

# 6. no credentials in the old format: the copy is still good
sqlite3 "$T/v/database.sqlite" "update credentials_entity set data='other-format'"
run skipped; RC=$?
check "unknown format exits 0" [ "$RC" -eq 0 ]
check "unknown format logs KEYCHECK skipped" grep -q 'KEYCHECK skipped' "$T/skipped.log"

echo "$PASSED passed, $FAILED failed"
[ "$FAILED" -eq 0 ]
