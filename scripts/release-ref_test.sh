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
# branch NAME: a branch with one commit of its own, off base.
branch() { git checkout -q -b "$1" "$base" && commit "$1"; }
on_main=$(commit main)
on_other=$(branch other)
on_longer=$(branch release/v0.10)
on_prefixed=$(branch x/release/v0.1)
on_disguised=$(branch origin/main)
on_line=$(branch release/v0.1)
git checkout -q main

tag() { git tag -a "$1" -m x "$2"; }
tag v0.1.2 "$base" # on both branches: from before the line was cut
tag v0.1.3 "$on_line"
tag v0.1.3-rc.1 "$on_line"
tag v0.1.4 "$on_main"
tag v0.1.5 "$on_other"
tag v0.1.6 "$on_longer"
tag v0.1.7 "$on_prefixed"
tag v0.2.0 "$on_main"
tag v0.2.1 "$on_line"
tag v0.2.2 "$on_other"
tag v0.2.3 "$on_disguised"
tag v0.2.4 "$base"
tag v0.10.0 "$on_main"
tag v0.10.1 "$on_line"
tag v0.1 "$on_line"
tag v00.1.3 "$on_main"
tag v0.2 "$on_main"
tag x1.0.0 "$on_main"
git tag v1.0.0 "$on_main"
git update-ref refs/tags/v1.0.1 "$(git rev-parse refs/tags/v0.2.0)"
tree=$(git rev-parse "$on_main^{tree}")
tag v1.0.2 "$tree"
# Refs that git would pick first if a short name were used.
for name in origin/main origin/release/v0.1 release/v0.1 main; do
	tag "$name" "$on_other"
done
git branch v0.2.2 "$on_main"
git branch v1.0.3 "$on_main"

# expect ok|fail NAME TAG COMMIT [PUBLISH]
expect() {
	rc=0
	RELEASE_TAG=$3 RELEASE_COMMIT=$4 PUBLISH=${5-true} sh "$here/release-ref.sh" >"$tmp/out" 2>&1 || rc=$?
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
# With a tag, published or not: the version decides the branch.
for publish in true false; do
	expect ok "line-$publish" v0.1.3 "$on_line" $publish
	expect ok "line-prerelease-$publish" v0.1.3-rc.1 "$on_line" $publish
	expect fail "line-from-before-it-was-cut-$publish" v0.1.2 "$base" $publish
	expect ok "main-$publish" v0.2.0 "$on_main" $publish
	expect ok "main-on-both-$publish" v0.2.4 "$base" $publish
	expect ok "main-longer-number-$publish" v0.10.0 "$on_main" $publish
	expect fail "line-tag-on-main-$publish" v0.1.4 "$on_main" $publish
	expect fail "main-tag-on-line-$publish" v0.2.1 "$on_line" $publish
	expect fail "longer-number-on-line-$publish" v0.10.1 "$on_line" $publish
	expect fail "line-tag-on-other-branch-$publish" v0.1.5 "$on_other" $publish
	expect fail "line-tag-on-longer-branch-$publish" v0.1.6 "$on_longer" $publish
	expect fail "line-tag-on-prefixed-branch-$publish" v0.1.7 "$on_prefixed" $publish
	expect fail "tag-on-other-branch-$publish" v0.2.2 "$on_other" $publish
	expect fail "tag-on-branch-named-origin-main-$publish" v0.2.3 "$on_disguised" $publish
	expect fail "tag-without-commit-$publish" v0.2.0 '' $publish
	expect fail "wrong-commit-$publish" v0.2.0 "$on_line" $publish
done
expect fail lightweight v1.0.0 "$on_main"
expect fail other-name-inside v1.0.1 "$on_main"
expect fail not-a-commit v1.0.2 "$tree"
expect fail branch-not-tag v1.0.3 "$on_main"
expect fail missing-tag v9.9.9 "$on_main"
expect fail two-numbers-line v0.1 "$on_line"
expect fail two-numbers v0.2 "$on_main"
expect fail zero-padded v00.1.3 "$on_main"
expect fail not-a-v-tag x1.0.0 "$on_main"
expect fail short-commit v0.2.0 "$(printf %.12s "$on_main")"
expect fail upper-case-commit v0.2.0 "A$(printf %.39s "$on_main")"
expect fail two-line-commit v0.2.0 "$on_main
$on_main"
expect fail two-line-tag "v0.2.0
v0.2.0" "$on_main"
expect fail tag-syntax 'v0.2.0^{}' "$on_main"
expect fail shell-in-tag "v0.2.0; touch $tmp/ran" "$on_main"
[ ! -e "$tmp/ran" ] || { echo "FAIL the tag was run" >&2; failed=1; }

# Without a tag: a trial only, of a commit on one of the two branches.
expect ok trial-line '' "$on_line" false
expect ok trial-main '' "$on_main" false
expect ok trial-both '' "$base" false
expect ok trial-this-commit '' '' false
expect fail trial-other-branch '' "$on_other" false
expect fail trial-longer-branch '' "$on_longer" false
expect fail trial-prefixed-branch '' "$on_prefixed" false
expect fail trial-branch-named-origin-main '' "$on_disguised" false
expect fail trial-short-commit '' "$(printf %.12s "$on_main")" false
case "$on_main" in *0) last=1 ;; *) last=0 ;; esac # never the real one
expect fail trial-unknown-commit '' "$(printf %.39s "$on_main")$last" false
expect fail trial-tag-object '' "$(git rev-parse refs/tags/v0.2.0)" false
expect fail publish-without-tag '' "$on_main" true
expect fail publish-nothing '' '' true
expect fail publish-unset v0.2.0 "$on_main" ''
expect fail publish-unset-nothing '' '' ''

# A pull request into the line, merged as GitHub does. Its commits count too,
# as long as main does not have them.
cd "$origin"
git checkout -q -b change "$on_line"
change=$(commit change)
git checkout -q release/v0.1
git merge -q --no-ff -m "Merge change" change
merge=$(git rev-parse HEAD)
git checkout -q main
tag v0.1.8 "$merge"
tag v0.1.9 "$change"
clone
expect ok line-merge-commit v0.1.8 "$merge"
expect ok line-merged-commit v0.1.9 "$change"
expect ok trial-line-merge-commit '' "$merge" false
# Without main nobody can tell what is on the line alone.
git update-ref -d refs/remotes/origin/main
expect fail line-without-main v0.1.8 "$merge"

# Without the release branch nothing of its line is allowed, and main still is.
git -C "$origin" branch -q -D release/v0.1
clone
expect fail line-missing v0.1.3 "$on_line"
expect fail line-missing-on-main v0.1.2 "$base"
expect fail line-missing-trial '' "$on_line" false
expect ok line-missing-main v0.2.0 "$on_main"
# No remote branch at all, as in a checkout of one ref.
git remote remove origin
expect fail no-branches v0.2.0 "$on_main"
expect fail no-branches-trial '' "$on_main" false

[ "$failed" = 0 ] || exit 1
echo "all passed"
