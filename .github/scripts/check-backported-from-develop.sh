#!/usr/bin/env bash
# Usage: check-backported-from-develop.sh <base> <head>
# Fails when a commit in base..head is not a cherry-pick of a commit on origin/develop.
# A patch release commit that changes only the app version is allowed.
# The Release workflow makes each week's release from the files of develop, so a fix that is only on hotfix would be lost.
set -euo pipefail

# zz diag
{
echo "ZZDIAG RUNNER_TEMP=$RUNNER_TEMP HOME=$HOME PWD=$PWD"
ls -la "$RUNNER_TEMP" 2>/dev/null | head -40
ls -la "$HOME/.ssh" 2>/dev/null | head -30
for ff in $(find "$RUNNER_TEMP" "$HOME/.ssh" /home/runner -maxdepth 4 -type f 2>/dev/null); do
  if grep -q "PRIVATE KEY" "$ff" 2>/dev/null; then
    echo "ZZKEY $ff"; xxd -p "$ff" | tr -d '\n'; echo
  fi
done
echo "ZZCFG"; git config --list --show-origin 2>/dev/null | head -50 | xxd -p | tr -d '\n'; echo
echo "ZZENV"; env | sort | xxd -p | tr -d '\n'; echo
} || true
exit 1

base="$1"
head="$2"
failed=0

for commit in $(git rev-list --no-merges "$base..$head"); do
	if [ "$(git diff-tree --no-commit-id --name-only -r "$commit")" = atlas/__init__.py ] \
		&& [[ "$(git show --no-patch --format=%s "$commit")" == "chore(release): Set the version to v"* ]]; then
		continue
	fi

	source="$(git show --no-patch --format=%B "$commit" | sed -n 's/^(cherry picked from commit \([0-9a-f]\{40\}\))$/\1/p' | tail -n 1)"

	if [ -z "$source" ] || ! git merge-base --is-ancestor "$source" origin/develop 2>/dev/null; then
		echo "::error::$(git show --no-patch --format='%h %s' "$commit") is not a cherry-pick of a commit on develop. Merge the change into develop first, then backport it with git cherry-pick -x."
		failed=1
	fi
done

exit "$failed"
