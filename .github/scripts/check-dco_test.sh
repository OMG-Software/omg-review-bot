#!/bin/bash
# Tests check-dco.sh on commits in a temporary repository.
#   .github/scripts/check-dco_test.sh
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/check-dco.sh
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=Ann GIT_AUTHOR_EMAIL=ann@example.com
export GIT_COMMITTER_NAME=Cat GIT_COMMITTER_EMAIL=cat@example.com
cd "$t"
git init -q -b main .
git commit -q --allow-empty -m "Unsigned, before the range"
base=$(git rev-parse HEAD)
fails=0

commit() { git commit -q --allow-empty -m "$1"; }

check() { # check NAME WANTED_STATUS [WANTED_OUTPUT [ARGUMENT...]]
    local name=$1 want=$2 output=${3:-} got=0
    shift $(($# < 3 ? $# : 3))
    [[ $# -gt 0 ]] || set -- "$base" HEAD
    bash "$script" "$@" >"$t/out.log" 2>&1 || got=$?
    if [[ "$got" -eq "$want" ]] && grep -qF -e "$output" "$t/out.log"; then
        echo "ok   $name"
    else
        echo "FAIL $name: exit status $got, want $want and output with '$output'"
        sed 's/^/     /' "$t/out.log"
        fails=$((fails + 1))
    fi
    git reset -q --hard "$base"
}

ann="Signed-off-by: Ann <ann@example.com>"

check "no commits" 0
commit "Change"$'\n\n'"$ann"
check "signed by the author" 0
commit "Change"$'\n\n'"Signed-off-by: Cat <cat@example.com>"
check "signed by the committer" 0
commit "Change"$'\n\n'"signed-off-by: Ann <Ann@Example.com>"
check "letter case" 0
commit "Change"$'\n\n'"Signed-off-by: Bob <bob@example.com>"$'\n'"$ann"
check "a matching sign-off after another" 0
commit "Change"$'\n\n'"$ann"$'\n\n'"Co-authored-by: Bob <bob@example.com>"
check "a co-author after the sign-off" 0
commit "Change"
check "no sign-off" 1 "Change: no sign-off from <ann@example.com> or <cat@example.com>"
commit "Change"$'\n\n'"Signed-off-by: Bob <bob@example.com>"
check "signed by someone else" 1 "or <cat@example.com>, only from <bob@example.com>"
commit "Change"$'\n\n'"Signed-off-by: Ann <xann@example.com>"
check "the whole address must match" 1
commit "Change"$'\n\n'"Signed-off-by: Ann <ann@exampleXcom>"
check "address is not a pattern" 1
commit "Change"$'\n\n'"Signed-off-by: <ann@example.com>"
check "no name" 1
commit "Change"$'\n\n'"Add '$ann' to it"
check "sign-off in the middle of a line" 1
commit "First"
commit "Second"$'\n\n'"$ann"
check "one of two unsigned" 1 "1 of 2 commits"
git checkout -q -b side
commit "Side"$'\n\n'"$ann"
git checkout -q main
commit "Main"$'\n\n'"$ann"
git merge -q --no-ff -m "Merge side" side
check "unsigned merge commit" 0
commit "Change"$'\n\n'"$ann"
check "unknown base" 128 "" 0000000000000000000000000000000000000001 HEAD
check "missing argument" 2 "usage:" "$base"

[[ "$fails" -eq 0 ]] || { echo "$fails failed"; exit 1; }
