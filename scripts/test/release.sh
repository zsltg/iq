#!/usr/bin/env bash
# Test the changelog guard of scripts/release.sh with a simulated Go command.
#
#   bash scripts/test/release.sh
#
# Each case runs `release.sh --changelog-only` in a temporary repository. The
# simulated Go prints fixed versions for svu and writes a fixture changelog for
# git-chglog. The test needs no network and finishes in seconds.
# scripts/check.sh (make check) runs it.
set -uo pipefail

root=$(git rev-parse --show-toplevel) || exit 1
work=$(mktemp -d) || exit 1
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin" "$work/repo/scripts" || exit 1
cp "$root/scripts/release.sh" "$root/scripts/tool-versions.env" "$work/repo/scripts/" || exit 1
git -C "$work/repo" init -q || exit 1

cat >"$work/bin/go" <<'GO'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  *caarlos0/svu*' current') echo v0.2.0 ;;
  *caarlos0/svu*' next --v0') echo v0.3.0 ;;
  *git-chglog*' --next-tag v0.3.0 -o '*) cp "$TEST_CHGLOG" "${@: -1}" ;;
  *) echo "unexpected Go command: $*" >&2; exit 1 ;;
esac
GO
chmod +x "$work/bin/go" || exit 1
export PATH="$work/bin:$PATH"

header='# CHANGELOG

All notable changes are documented here.
'
v2='## v0.2.0 - 2026-02-01
### Bug Fixes
- fix two (bbb)
'
v1='## v0.1.0 - 2026-01-01
### Features
- feature one (aaa)
'
v3='## v0.3.0 - 2026-03-01
### Features
- feature three (ccc)
'
old="$header
$v2
$v1"

failures=0

# expect <name> <want status> <output text> <generated changelog>: run the
# release script when git-chglog generates that changelog. On success
# CHANGELOG.md must equal the generated text; on failure it must be unchanged.
expect() {
  local got want_file old="${5:-$old}"
  printf '%s' "$old" >"$work/repo/CHANGELOG.md"
  printf '%s' "$4" >"$work/generated"
  (cd "$work/repo" && TEST_CHGLOG="$work/generated" bash scripts/release.sh --changelog-only) >"$work/out" 2>&1
  got=$?
  want_file="$work/generated"
  if [[ "$2" -ne 0 ]]; then
    printf '%s' "$old" >"$work/old"
    want_file="$work/old"
  fi
  if [[ "$got" -eq "$2" ]] && grep -Fq -- "$3" "$work/out" && cmp -s "$want_file" "$work/repo/CHANGELOG.md"; then
    echo "PASS $1"
  else
    echo "FAIL $1: exit $got, want $2, or wrong output or CHANGELOG.md"
    sed 's/^/  /' "$work/out"
    failures=$((failures + 1))
  fi
}

expect new-section 0 'regenerated CHANGELOG.md' "$header
$v3
$v2
$v1"

expect no-change 0 'regenerated CHANGELOG.md' "$old"

expect missing-tags 1 "git fetch <path-to-full-checkout> 'refs/tags/*:refs/tags/*'" "$header
$v3
## v0.2.0 - 2026-02-01
### Bug Fixes
- fix two (bbb)
- feature one (aaa)
"

expect changed-old-line 1 'removes or changes old release sections' "$header
$v3
$v2
${v1/one/uno}"

expect two-new-sections 1 'removes or changes old release sections' "$header
$v3
## v0.2.1 - 2026-02-15
$v2
$v1"

expect changed-header 1 'removes or changes old release sections' "# Changes
$v3
$v2
$v1"

# An old file without a final newline: a changed version heading must not pass.
expect no-final-newline 1 'removes or changes old release sections' "$header
## v0.9.0
body" "$header
## v0.2.0
body"

if [[ "$failures" -ne 0 ]]; then
  echo "release tests: $failures failed" >&2
  exit 1
fi
echo "release tests: passed"
