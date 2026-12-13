#!/bin/bash
# Tests ops/backup/secrets-backup.sh on a COPY with all paths rewritten into a temp dir.
# age, rclone (and tar, for failure cases) are stubs earlier in PATH. Nothing real is touched.
HERE=$(cd "$(dirname "$0")" && pwd)
SRC="$HERE/../secrets-backup.sh"
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT

FAKEROOT="$W/root"
mkdir -p "$FAKEROOT/fake" "$W/bin" "$W/real"
head -c 3000 /dev/urandom > "$FAKEROOT/fake/a.txt"
head -c 3000 /dev/urandom > "$FAKEROOT/fake/b.txt"
echo "age-recipient-placeholder" > "$W/recipient.txt"

# Rewritten copy of the script.
sed \
  -e "s|^DIR=.*|DIR=\"$W/out\"|" \
  -e "s|^LOG=.*|LOG=\"$W/log.txt\"|" \
  -e "s|^RECIPIENT=.*|RECIPIENT=\"$W/recipient.txt\"|" \
  -e "s|-C / |-C \"$FAKEROOT\" |" \
  -e 's|\[ -e "/\$f" \]|[ -e "'"$FAKEROOT"'/$f" ]|' \
  -e '/^FILES="$/,/^"$/c\
FILES="\
fake/a.txt\
fake/b.txt\
"' \
  "$SRC" > "$W/script.sh"

grep -q "$FAKEROOT" "$W/script.sh" || { echo "FAIL rewrite did not apply"; exit 1; }

# Stubs.
cat > "$W/bin/age" <<'EOF'
#!/bin/sh
out=""
while [ $# -gt 0 ]; do [ "$1" = "-o" ] && out="$2"; shift; done
if [ "${AGE_FAIL:-0}" = 1 ]; then cat >/dev/null; exit 1; fi
cat > "$out"
EOF
printf '#!/bin/sh\nexit 0\n' > "$W/bin/rclone"
# tar stub: TAR_RC=<n> emits some bytes and exits n; otherwise the real tar.
REALTAR=$(command -v tar)
cat > "$W/bin/tar" <<EOF
#!/bin/sh
if [ -n "\${TAR_RC:-}" ]; then
  head -c 2000 /dev/zero | tr '\0' 'x'
  echo "tar: stub warning" >&2
  exit "\$TAR_RC"
fi
exec "$REALTAR" "\$@"
EOF
chmod +x "$W/bin/"*

fails=0
run_case() { # name shell expect_rc expect_log_regex expect_age(1/0) [env...]
  local name=$1 sh=$2 want_rc=$3 re=$4 want_age=$5; shift 5
  rm -rf "$W/out" "$W/log.txt" "$W/log.txt.rclone"
  env PATH="$W/bin:$PATH" "$@" "$sh" "$W/script.sh" >/dev/null 2>&1
  local rc=$?
  local ok=1 why=""
  [ "$rc" -eq "$want_rc" ] || { ok=0; why="$why rc=$rc(want $want_rc)"; }
  ls "$W/out"/*.part >/dev/null 2>&1 && { ok=0; why="$why part-left"; }
  local n; n=$(ls "$W/out"/*.age 2>/dev/null | wc -l)
  if [ "$want_age" = 1 ]; then [ "$n" -ge 1 ] || { ok=0; why="$why no-age"; }
  else [ "$n" -eq 0 ] || { ok=0; why="$why age-created"; }; fi
  grep -Eq "$re" "$W/log.txt" 2>/dev/null || { ok=0; why="$why log-missing[$re]"; }
  if [ $ok = 1 ]; then echo "PASS $name ($sh)"; else echo "FAIL $name ($sh):$why"; fails=$((fails+1)); fi
}

SHELLS="sh"
command -v dash >/dev/null 2>&1 && SHELLS="sh dash"
for s in $SHELLS; do
  run_case "1 normal"            "$s" 0 ' OK ' 1
  run_case "2 tar exit 2"        "$s" 1 'FAILED archive tar=2' 0 TAR_RC=2
  run_case "3 age fails"         "$s" 1 'FAILED archive' 0 AGE_FAIL=1
  run_case "4 tar exit 1 warning" "$s" 0 ' OK ' 1 TAR_RC=1
done

[ $fails -eq 0 ] && echo "ALL PASS" || echo "$fails FAILED"
exit $fails
