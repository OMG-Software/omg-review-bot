#!/bin/bash
# Tests check-dco.sh on commits in a temporary repository.
#   .github/scripts/check-dco_test.sh
script=$(cd "$(dirname "$0")" && pwd)/check-dco.sh
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=Ann GIT_AUTHOR_EMAIL=ann@example.com
export GIT_COMMITTER_NAME=Cat GIT_COMMITTER_EMAIL=cat@example.com
cd "$t" && git init -q -b main . && git commit -q --allow-empty -m "Unsigned, before the range" || exit 1
base=$(git rev-parse HEAD)
fails=0

commit() { git commit -q --allow-empty -m "$1"; }

check() { # check NAME WANTED_STATUS [BASE]
    bash "$script" "${3:-$base}" HEAD >"$t/out.log" 2>&1
    local got=$?
    if [[ "$got" -eq "$2" ]]; then
        echo "ok   $1"
    else
        echo "FAIL $1: exit status $got, want $2"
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
commit "Change"$'\n\n'"$ann"$'\n\n'"Co-authored-by: Bob <bob@example.com>"
check "a co-author after the sign-off" 0
commit "Change"
check "no sign-off" 1
commit "Change"$'\n\n'"Signed-off-by: Bob <bob@example.com>"
check "signed by someone else" 1
commit "Change"$'\n\n'"Signed-off-by: Ann <ann@exampleXcom>"
check "address is not a pattern" 1
commit "Change"$'\n\n'"Signed-off-by: <ann@example.com>"
check "no name" 1
commit "Change"$'\n\n'"Add '$ann' to it"
check "sign-off in the middle of a line" 1
commit "First"
commit "Second"$'\n\n'"$ann"
check "one of two unsigned" 1
git checkout -q -b side
commit "Side"$'\n\n'"$ann"
git checkout -q main
commit "Main"$'\n\n'"$ann"
git merge -q --no-ff -m "Merge side" side
check "unsigned merge commit" 0
commit "Change"$'\n\n'"$ann"
check "unknown base" 128 0000000000000000000000000000000000000001

[[ "$fails" -eq 0 ]] || { echo "$fails failed"; exit 1; }
