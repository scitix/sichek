#!/bin/bash

# Tests for scripts/assert-version.sh. Run: bash scripts/assert-version_test.sh
set -u

HERE=$(cd "$(dirname "$0")" && pwd)
GUARD="$HERE/assert-version.sh"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
passes=0

# fake_bin <name> <stdout-payload> — writes an executable that prints the payload
# and ignores its arguments (the guard calls it as `sichek version`).
fake_bin() {
  local path="$TMP/$1" payload="$2"
  printf '#!/bin/bash\ncat <<%s\n%s\n%s\n' "'EOF'" "$payload" "EOF" > "$path"
  chmod +x "$path"
  echo "$path"
}

check() {
  local name="$1" want_rc="$2" got_rc="$3" want_pattern="$4" output="$5"
  local ok=1
  [ "$got_rc" -eq "$want_rc" ] || ok=0
  if [ -n "$want_pattern" ] && ! printf '%s' "$output" | grep -q "$want_pattern"; then
    ok=0
  fi
  if [ "$ok" -eq 1 ]; then
    passes=$((passes + 1))
    echo "PASS  $name"
  else
    fails=$((fails + 1))
    echo "FAIL  $name (rc=$got_rc want=$want_rc pattern='$want_pattern')"
    printf '%s\n' "$output" | sed 's/^/      | /'
  fi
}

# 1. matching expected version -> pass
bin=$(fake_bin ok $'Version: v0.8.5\nGit Commit: ef20e61\nGo Version: go1.23.3\nBuildTime: 2026-12-08T08:10:27Z')
out=$(bash "$GUARD" "$bin" v0.8.5 2>&1); rc=$?
check "matching version" 0 "$rc" "Version: v0.8.5" "$out"

# 2. no expected version, real tag -> pass
out=$(bash "$GUARD" "$bin" 2>&1); rc=$?
check "no expectation, tagged" 0 "$rc" "OK" "$out"

# 3. mismatch -> fail, message names both versions
bin2=$(fake_bin badtag $'Version: v0.8.4\nGit Commit: abc1234')
out=$(bash "$GUARD" "$bin2" v0.8.5 2>&1); rc=$?
check "mismatched version" 1 "$rc" "expected: v0.8.5" "$out"
printf '%s' "$out" | grep -q "got:      v0.8.4" \
  && { passes=$((passes + 1)); echo "PASS  mismatch reports actual"; } \
  || { fails=$((fails + 1)); echo "FAIL  mismatch reports actual"; }

# 4. the v0.8.5 incident: v0.0.0 with an expectation -> fail
bin3=$(fake_bin zero $'Version: v0.0.0\nGit Commit: ef20e61')
out=$(bash "$GUARD" "$bin3" v0.8.5 2>&1); rc=$?
check "v0.0.0 with expectation" 1 "$rc" "fell back to v0.0.0" "$out"

# 5. v0.0.0 without expectation (dev image from untagged commit) -> warn, pass
out=$(bash "$GUARD" "$bin3" 2>&1); rc=$?
check "v0.0.0 dev build warns" 0 "$rc" "WARNING" "$out"

# 6. missing binary -> fail
out=$(bash "$GUARD" "$TMP/does-not-exist" v0.8.5 2>&1); rc=$?
check "missing binary" 1 "$rc" "binary missing" "$out"

# 7. binary that prints no Version line -> fail
bin4=$(fake_bin noversion $'Git Commit: ef20e61')
out=$(bash "$GUARD" "$bin4" 2>&1); rc=$?
check "no Version line" 1 "$rc" "printed no 'Version:' line" "$out"

# 8. no arguments at all -> fail
out=$(bash "$GUARD" 2>&1); rc=$?
check "no arguments" 1 "$rc" "binary missing" "$out"

# 9. real `sichek version` writes through cobra Printf -> stderr, not stdout.
#    The guard must still see the version line.
bin5="$TMP/stderr-only"
printf '#!/bin/bash\nprintf "%%s\\n" "Version: v0.8.5" "Git Commit: ef20e61" >&2\n' > "$bin5"
chmod +x "$bin5"
echo "stdout probe: [$(bash "$bin5" version 2>/dev/null)]"
out=$(bash "$GUARD" "$bin5" v0.8.5 2>&1); rc=$?
check "version printed on stderr" 0 "$rc" "Version: v0.8.5" "$out"

echo "----"
echo "passed: $passes  failed: $fails"
[ "$fails" -eq 0 ]
