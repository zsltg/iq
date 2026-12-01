#!/usr/bin/env bash
# Release automation. Computes the next semantic version from Conventional
# Commits (svu) and regenerates CHANGELOG.md (git-chglog). main accepts only
# squash-merged pull requests, so a release has two steps. The first step
# commits the changelog on a release branch. After the pull request of that
# branch is squash-merged, the second step tags the merged commit on main.
# Local: it never pushes.
#
#   (no args)          on a clean chore/release branch, started from the latest
#                      main in its own worktree: regenerate CHANGELOG.md and
#                      commit it
#   --tag              on clean main, after the squash merge: tag HEAD when HEAD
#                      is the release commit of the next version
#   --dry-run          preview the next version and CHANGELOG.md diff; no changes
#   --changelog-only   regenerate CHANGELOG.md in place; no commit, tag, or checks
#
# Tools: svu and git-chglog run through `go run` at the versions in
# scripts/tool-versions.env. The first run needs network access to the module proxy.
set -euo pipefail

MODE=release
for arg in "$@"; do
  case "$arg" in
    --dry-run) MODE=dry-run ;;
    --changelog-only) MODE=changelog-only ;;
    --tag) MODE=tag ;;
    *) echo "release: unknown argument: $arg" >&2; exit 2 ;;
  esac
done

cd "$(git rev-parse --show-toplevel)"

# The pinned versions of svu and git-chglog.
. scripts/tool-versions.env
svu() { go run "github.com/caarlos0/svu/v3@$SVU_VERSION" "$@"; }
git-chglog() { go run "github.com/git-chglog/git-chglog/cmd/git-chglog@$GIT_CHGLOG_VERSION" "$@"; }

current="$(svu current)"
# --v0 keeps a breaking change on 0.x as a minor bump. Without it, svu v3 would
# make the next release v1.0.0. Going to 1.0 is a separate decision.
next="$(svu next --v0)"

# regen writes the changelog to $1. It generates into a temp file and moves it
# into place only on success, so a git-chglog failure never truncates the target.
# It passes --next-tag only for a genuinely new version: a pending bump whose tag
# does not yet exist. git-chglog rejects a bare run when no tag exists yet, and
# rejects a --next-tag that duplicates an existing tag (which happens when the
# checkout sits behind a published tag, so svu's "next" equals that tag); this
# picks the form that works and degrades to a plain run instead of erroring.
regen() {
  local out="$1" tmp rc=0
  tmp="$(mktemp)"
  if [[ "$next" != "$current" ]] && ! git rev-parse -q --verify "refs/tags/$next" >/dev/null; then
    git-chglog --next-tag "$next" -o "$tmp" || rc=$?
  else
    git-chglog -o "$tmp" || rc=$?
  fi
  if [[ "$rc" -ne 0 ]]; then
    rm -f "$tmp"
    echo "release: git-chglog failed (exit $rc)" >&2
    exit 1
  fi
  if ! keeps_old_sections CHANGELOG.md "$tmp"; then
    rm -f "$tmp"
    echo "release: the new CHANGELOG.md removes or changes old release sections" >&2
    echo "release: this clone likely lacks the older tags, which are not on GitHub" >&2
    echo "release: fetch them from a full checkout, never push them:" >&2
    echo "release:   git fetch <path-to-full-checkout> 'refs/tags/*:refs/tags/*'" >&2
    echo "release: CHANGELOG.md is unchanged" >&2
    exit 1
  fi
  mv "$tmp" "$out"
}

# keeps_old_sections succeeds when the changelog $2 keeps the changelog $1 intact:
# the same header, then at most one new "## " section, then every old
# section byte for byte. git-chglog rebuilds the whole file from the tags in this
# clone, so a missing old tag shows up here as a changed or removed old section.
# It succeeds when $1 does not exist or has no section yet.
keeps_old_sections() {
  local old="$1" new="$2" head old_size new_size tail_size
  [[ -f "$old" ]] || return 0
  # head is the byte count of the header: the bytes before the first heading.
  head="$(grep -b -m1 '^## ' "$old" | cut -d: -f1)"
  [[ -n "$head" ]] || return 0
  old_size="$(wc -c <"$old")"
  new_size="$(wc -c <"$new")"
  tail_size=$((old_size - head))
  [[ "$new_size" -ge "$old_size" ]] || return 1
  cmp -s <(head -c "$head" "$old") <(head -c "$head" "$new") || return 1
  cmp -s <(tail -c "$tail_size" "$old") <(tail -c "$tail_size" "$new") || return 1
  # The added bytes, if any, form one section: they start with a "## " heading,
  # end with a newline, and no other line among them is a "## " heading.
  [[ "$new_size" -eq "$old_size" ]] && return 0
  local added
  added="$(tail -c "+$((head + 1))" "$new" | head -c "$((new_size - old_size))"; echo x)"
  [[ "$added" == *$'\n'x ]] || return 1
  printf '%s' "${added%x}" | awk 'NR == 1 && !/^## / { exit 1 } NR > 1 && /^## / { exit 1 }'
}

if [[ "$MODE" == "changelog-only" ]]; then
  regen CHANGELOG.md
  echo "release: regenerated CHANGELOG.md (current $current, next $next)"
  exit 0
fi

if [[ "$next" == "$current" ]]; then
  echo "release: no releasable commits since $current" >&2
  exit 1
fi

if [[ "$MODE" == "dry-run" ]]; then
  tmp="$(mktemp)"
  trap 'rm -f "$tmp"' EXIT
  regen "$tmp"
  echo "release: $current -> $next (dry run)"
  echo "--- CHANGELOG.md diff ---"
  base=/dev/null
  [[ -f CHANGELOG.md ]] && base=CHANGELOG.md
  diff -u "$base" "$tmp" || true
  exit 0
fi

branch="$(git symbolic-ref --short HEAD)"
if [[ -n "$(git status --porcelain --untracked-files=no)" ]]; then
  echo "release: tracked changes present; commit or stash first" >&2
  exit 1
fi

if [[ "$MODE" == "tag" ]]; then
  if [[ "$branch" != "main" ]]; then
    echo "release: --tag must run on main, on '$branch'" >&2
    exit 1
  fi
  # The squash merge gives the release commit the pull request title, with the
  # pull request number appended. Tag only that commit, and only for the
  # version that svu computes, so a tag never lands on another commit.
  subject="$(git log -1 --format=%s)"
  if [[ ! "$subject" =~ ^chore\(release\):\ (v[0-9]+\.[0-9]+\.[0-9]+)(\ \(#[0-9]+\))?$ ]]; then
    echo "release: HEAD is not a release commit: $subject" >&2
    echo "release: pull the squash merge of the release pull request first" >&2
    exit 1
  fi
  if [[ "${BASH_REMATCH[1]}" != "$next" ]]; then
    echo "release: HEAD releases ${BASH_REMATCH[1]}, but the next version is $next" >&2
    exit 1
  fi
  if git rev-parse -q --verify "refs/tags/$next" >/dev/null; then
    echo "release: tag $next exists already" >&2
    exit 1
  fi
  # Tag only a commit that GitHub has, so the tag push starts the release of
  # the merged commit and not of a local one.
  git fetch -q github main
  if ! git merge-base --is-ancestor HEAD github/main; then
    echo "release: HEAD is not on github/main; pull the squash merge first" >&2
    exit 1
  fi
  git tag -a "$next" -m "$next"
  echo "release: tagged $next on $(git rev-parse --short HEAD)"
  echo "push only this tag: git push github $next && git push origin $next"
  exit 0
fi

# The release commit goes through a pull request like every other change, so it
# is made on a release branch, never on main. Start the branch from the latest
# main, in its own worktree.
if [[ "$branch" != chore/release* ]]; then
  echo "release: run on a chore/release branch started from the latest main, on '$branch'" >&2
  echo "release: git worktree add -b chore/release-$next .claude/worktrees/release github/main" >&2
  exit 1
fi
# A branch behind the published main misses commits in its changelog.
git fetch -q github main
if ! git merge-base --is-ancestor github/main HEAD; then
  echo "release: $branch is behind github/main; start it again from the latest main" >&2
  exit 1
fi
regen CHANGELOG.md
git add CHANGELOG.md
git commit -s -m "chore(release): $next"

echo "release: committed CHANGELOG.md for $next on $branch"
echo "next: git push github $branch, then open a pull request titled 'chore(release): $next'"
echo "after the squash merge, in the main checkout: git pull --ff-only github main && make release-tag"
