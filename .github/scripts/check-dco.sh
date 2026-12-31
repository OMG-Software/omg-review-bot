#!/bin/bash
# Checks that every commit in a range, merges aside, has a Signed-off-by line
# with its author's or committer's email address (see CONTRIBUTING.md).
#   .github/scripts/check-dco.sh BASE HEAD
set -euo pipefail

if [[ $# -ne 2 ]]; then
    echo "usage: $0 BASE HEAD" >&2
    exit 2
fi

# Assigned first, so that a range git can't read fails the check.
commits=$(git rev-list --reverse --no-merges "$1..$2")
total=0
missing=0
for c in $commits; do
    total=$((total + 1))
    signed=$(git show -s --format=%B "$c" | tr -d '\r' |
        sed -nE 's/^Signed-off-by: .*[^ ].* <([^<>]+)> *$/\1/Ip')
    author=$(git show -s --format=%ae "$c")
    committer=$(git show -s --format=%ce "$c")
    if [[ -n "$signed" ]] && grep -qixF -e "$author" -e "$committer" <<<"$signed"; then
        continue
    fi
    missing=$((missing + 1))
    wanted="<$author>"
    [[ "$committer" = "$author" ]] || wanted+=" or <$committer>"
    found=${signed:+, only from <${signed//$'\n'/>, <}>}
    echo "::error::$(git show -s --format='%h %s' "$c"): no sign-off from $wanted$found"
done

if [[ "$missing" -gt 0 ]]; then
    echo "$missing of $total commits have no matching Signed-off-by line. See CONTRIBUTING.md for how to add it."
    exit 1
fi
echo "All $total commits are signed off."
