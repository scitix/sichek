#!/bin/bash

# Build-time guard: fail the image/package build when the freshly built sichek
# binary carries a wrong or missing version stamp.
#
# Why this exists: `.goreleaser.yaml` used to inject
# `-X .../command.Version={{ .Tag }}`, and goreleaser resolves `.Tag` from the git
# repository inside the build context. With no tag on HEAD — or a `.git` that did
# not make it into the image (worktree, `git archive` export, .dockerignore) — it
# falls back to `v0.0.0`, and the shipped binary reports `Version: v0.0.0` while
# the artifact is named after the real release. v0.8.5 shipped exactly like that.
#
# Usage:
#   assert-version.sh <sichek-binary> [expected-version]
#
#   expected-version  vX.Y.Z that the build must produce (release builds pass it).
#                     When given, any mismatch fails the build.
#                     When empty, only `v0.0.0` earns a warning, so dev/image
#                     builds from untagged commits still work.
set -u

BIN=${1:-}
EXPECT=${2:-}

if [ -z "$BIN" ] || [ ! -f "$BIN" ] || [ ! -x "$BIN" ]; then
  echo "FATAL: assert-version: binary missing or not executable: '${BIN}'" >&2
  exit 1
fi

# `sichek version` prints through cobra's Printf, which writes to *stderr*
# (OutOrStderr), not stdout — capture both or the version line is lost.
out=$("$BIN" version 2>&1 || true)
got=$(printf '%s\n' "$out" | sed -n 's/^Version: //p' | head -n1)
commit=$(printf '%s\n' "$out" | sed -n 's/^Git Commit: //p' | head -n1)

if [ -z "$got" ]; then
  echo "FATAL: assert-version: '$BIN version' printed no 'Version:' line" >&2
  printf '%s\n' "$out" >&2
  exit 1
fi

if [ -n "$EXPECT" ]; then
  if [ "$got" != "$EXPECT" ]; then
    {
      echo "FATAL: assert-version: wrong version stamp in the built binary."
      echo "  expected: $EXPECT"
      echo "  got:      $got  (Git Commit: ${commit:-<empty>})"
      echo "  cause:    goreleaser resolved {{ .Tag }} from git and found no tag on HEAD"
      echo "            in the build context, so it fell back to v0.0.0."
      echo "  fix:      pass --build-arg SICHEK_VERSION=$EXPECT (and EXPECT_VERSION=$EXPECT),"
      echo "            and make sure the build context really contains .git (full clone, not"
      echo "            a worktree or an archive export)."
    } >&2
    exit 1
  fi
else
  case "$got" in
    v0.0.0)
      echo "WARNING: assert-version: binary is stamped v0.0.0 — goreleaser saw no git tag" >&2
      echo "WARNING: assert-version: pass --build-arg SICHEK_VERSION=vX.Y.Z EXPECT_VERSION=vX.Y.Z to pin it" >&2
      ;;
  esac
fi

echo "assert-version: OK  Version: $got  Git Commit: ${commit:-<empty>}"
