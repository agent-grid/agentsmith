#!/bin/sh
# Tests release-ref.sh in a scratch repository, cloned as actions/checkout does.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
failed=0

origin=$tmp/origin
git init -q -b main "$origin"
cd "$origin"
commit() { git commit -q --allow-empty -m "$1" && git rev-parse HEAD; }
base=$(commit base)
on_main=$(commit main)
# branch NAME: a branch with one commit of its own, off base.
branch() { git checkout -q -b "$1" "$base" && commit "$1"; }
on_other=$(branch other)
on_longer=$(branch release/v0.10)
on_prefixed=$(branch x/release/v0.1)
on_disguised=$(branch origin/main)
on_release=$(branch release/v0.1)
git checkout -q main

git tag -a v1-main -m x "$on_main"
git tag -a v1-release -m x "$on_release"
git tag -a v1-other -m x "$on_other"
git tag -a v1-longer -m x "$on_longer"
git tag -a v1-prefixed -m x "$on_prefixed"
git tag -a v1-disguised -m x "$on_disguised"
git tag v1-light "$on_main"
git tag -a x1 -m x "$on_main"
git update-ref refs/tags/v1-renamed "$(git rev-parse refs/tags/v1-main)"
git tag -a v1-tree -m x "$on_main^{tree}"
# Refs that git would pick first if a short name were used.
git tag -a origin/main -m x "$on_other"
git tag -a origin/release/v0.1 -m x "$on_other"
git tag -a release/v0.1 -m x "$on_other"
git tag -a main -m x "$on_other"
git branch v1-other "$on_main"
git branch v1-branch "$on_main"

# expect ok|fail NAME TAG COMMIT [PUBLISH]
expect() {
	rc=0
	RELEASE_TAG=$3 RELEASE_COMMIT=$4 PUBLISH=${5:-true} sh "$here/release-ref.sh" >"$tmp/out" 2>&1 || rc=$?
	if { [ "$1" = ok ] && [ "$rc" = 0 ]; } || { [ "$1" = fail ] && [ "$rc" != 0 ]; }; then
		echo "ok   $2: $(tail -1 "$tmp/out")"
	else
		echo "FAIL $2 (exit $rc)" >&2
		cat "$tmp/out" >&2
		failed=1
	fi
}
clone() {
	cd "$tmp"
	rm -rf "$tmp/work"
	git clone -q "$origin" "$tmp/work" 2>/dev/null
	cd "$tmp/work"
	git fetch -q --tags --force
}

clone
expect ok main v1-main "$on_main"
expect ok main-not-publishing v1-main "$on_main" false
expect ok release-branch v1-release "$on_release"
expect fail other-branch v1-other "$on_other"
expect fail longer-branch-name v1-longer "$on_longer"
expect fail prefixed-branch-name v1-prefixed "$on_prefixed"
expect fail branch-named-origin-main v1-disguised "$on_disguised"
expect fail lightweight v1-light "$on_main"
expect fail not-a-v-tag x1 "$on_main"
expect fail other-name-inside v1-renamed "$on_main"
expect fail not-a-commit v1-tree "$(git rev-parse "$on_main^{tree}")"
expect fail branch-not-tag v1-branch "$on_main"
expect fail missing-tag v1-none "$on_main"
expect fail wrong-commit v1-main "$on_release"
expect fail short-commit v1-main "$(printf %.12s "$on_main")"
expect fail upper-case-commit v1-main "A$(printf %.39s "$on_main")"
expect fail two-line-commit v1-main "$on_main
$on_main"
expect fail no-commit v1-main ''
expect fail no-tag '' "$on_main"
expect fail tag-syntax 'v1-main^{}' "$on_main"
expect fail shell-in-tag "v1-main; touch $tmp/ran" "$on_main"
[ ! -e "$tmp/ran" ] || { echo "FAIL the tag was run" >&2; failed=1; }
expect ok validate-main '' '' false
expect fail publish-nothing '' '' true
expect fail publish-unset-nothing '' '' ''

# Without the release branch nothing on it is allowed, and main still is.
git -C "$origin" branch -q -D release/v0.1
clone
expect fail release-branch-missing v1-release "$on_release"
expect ok release-branch-missing-main v1-main "$on_main"
# No remote branch at all, as in a shallow checkout of one ref.
git remote remove origin
expect fail no-branches v1-main "$on_main"

[ "$failed" = 0 ] || exit 1
echo "all passed"
