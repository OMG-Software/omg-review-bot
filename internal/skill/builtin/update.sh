#!/usr/bin/env bash
# Refreshes the bot's built-in review skill from its upstream repository.
#
#   internal/skill/builtin/update.sh [ref]
#
# ref is a branch, tag or commit of OMG-Software/skills (default: main). The
# code-change-review-bot skill's SKILL.md and reference files replace
# code-change-review-bot/, and UPSTREAM records the commit they came from.
# Scripts, tests and evaluations are left out: the bot sends only SKILL.md and
# its .md/.markdown/.txt files. Review the diff, then commit it; the next
# build embeds it.
#
# The new copy is built in full before anything here changes, then swapped
# in; if that fails, the old copy is put back. A failed refresh leaves the
# skill, LICENSE and UPSTREAM as they were.
#
# SKILLS_REPO=<path or URL> fetches from another clone, such as a local one
# with a commit not yet pushed. UPSTREAM still names the GitHub repository, so
# push that commit before committing the refreshed copy.
set -euo pipefail

repo="https://github.com/OMG-Software/skills"
source_repo="${SKILLS_REPO:-$repo}"
name="code-change-review-bot"
subdir="$name-skill/skill/$name"
ref="${1:-main}"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
[[ -n "$here" && -f "$here/update.sh" ]] || {
  echo "can't find the builtin folder" >&2
  exit 1
}
work="$(mktemp -d)"
# Next to builtin/ so the swap is a rename on one file system. A dot folder:
# go:embed skips it if one is ever left behind.
stage="$(mktemp -d "$here/.update.XXXXXX")"
trap 'rm -rf "$work" "$stage"' EXIT

# Cloning (not init + fetch) picks up the repository's object format.
git clone -q --depth 1 --no-checkout "$source_repo" "$work"
git -C "$work" fetch -q --depth 1 origin "$ref"
git -C "$work" checkout -q FETCH_HEAD
commit="$(git -C "$work" rev-parse HEAD)"
src="$work/$subdir"

# A symlink there would be followed below, and copy whatever it points to on
# this computer. No part of the path to the files may be one either.
links="$(git -C "$work" ls-files -s -- LICENSE "${subdir%%/*}" | grep '^120000' || true)"
if [[ -n "$links" ]]; then
  echo "refusing symlinks in $source_repo@$ref:" >&2
  echo "$links" >&2
  exit 1
fi
if [[ ! -f "$src/SKILL.md" ]]; then
  echo "no SKILL.md at $subdir in $source_repo@$ref" >&2
  exit 1
fi
if [[ ! -f "$work/LICENSE" ]]; then
  echo "no LICENSE in $source_repo@$ref" >&2
  exit 1
fi

# Build the new copy in the staging folder.
new="$stage/new"
mkdir -p "$new/$name"
cp "$src/SKILL.md" "$new/$name/SKILL.md"
(
  cd "$src"
  find . -type f \( -name '*.md' -o -name '*.markdown' -o -name '*.txt' \) ! -path './SKILL.md' ! -path '*/.*' -print0 |
    while IFS= read -r -d '' f; do
      mkdir -p "$new/$name/$(dirname "$f")"
      cp "$f" "$new/$name/$f"
    done
)
cp "$work/LICENSE" "$new/LICENSE"
printf 'repository: %s\npath: %s\ncommit: %s\n' "$repo" "$subdir" "$commit" >"$new/UPSTREAM"

# builtin/ holds one skill: move the old copy aside (with any skill embedded
# before under another name), move the new one in, and put the old one back
# if that fails.
old="$stage/old"
mkdir -p "$old"

# Puts back everything moved aside so far; fails if any of it can't go back.
restore() {
  local f ok=0
  for f in "$old"/*; do
    if [[ -e "$f" ]]; then
      mv "$f" "$here/" || ok=1
    fi
  done
  return "$ok"
}
# Called when a step fails: undo it, or keep the old copy for the user if
# that fails too, and stop.
give_up() {
  if restore; then
    echo "$1; the old copy is back in place" >&2
  else
    trap 'rm -rf "$work"' EXIT
    echo "$1, and the old copy couldn't all be put back: it is in $old" >&2
  fi
  exit 1
}

for f in "$here"/*/ "$here/LICENSE" "$here/UPSTREAM"; do
  if [[ -e "$f" ]] && ! mv "${f%/}" "$old/"; then
    give_up "couldn't move the old copy aside"
  fi
done
if ! mv "$new"/* "$here/"; then
  rm -rf "${here:?}/$name" "${here:?}/LICENSE" "${here:?}/UPSTREAM" || true
  give_up "couldn't install the new copy"
fi

echo "Updated the built-in skill to $repo@$commit"
