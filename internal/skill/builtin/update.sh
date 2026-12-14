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
dest="$here/$name"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# Cloning (not init + fetch) picks up the repository's object format.
git clone -q --depth 1 --no-checkout "$source_repo" "$work"
git -C "$work" fetch -q --depth 1 origin "$ref"
git -C "$work" checkout -q FETCH_HEAD
commit="$(git -C "$work" rev-parse HEAD)"
src="$work/$subdir"

if [[ ! -f "$src/SKILL.md" ]]; then
  echo "no SKILL.md at $subdir in $source_repo@$ref" >&2
  exit 1
fi

# builtin/ holds one skill: drop the old copy, and any skill embedded before
# under another name.
for old in "$here"/*/; do
  rm -rf "$old"
done
mkdir -p "$dest"
cp "$src/SKILL.md" "$dest/SKILL.md"
(
  cd "$src"
  find . -type f \( -name '*.md' -o -name '*.markdown' -o -name '*.txt' \) ! -path './SKILL.md' ! -path '*/.*' -print0 |
    while IFS= read -r -d '' f; do
      mkdir -p "$dest/$(dirname "$f")"
      cp "$f" "$dest/$f"
    done
)
cp "$work/LICENSE" "$here/LICENSE"

cat >"$here/UPSTREAM" <<EOF
repository: $repo
path: $subdir
commit: $commit
EOF

echo "Updated the built-in skill to $repo@$commit"
