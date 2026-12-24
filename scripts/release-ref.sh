#!/bin/sh
# release-ref.sh: may this tag be released? For release.yml, which runs it from
# main's tree, never from the tagged one. Reads RELEASE_TAG, RELEASE_COMMIT and
# PUBLISH; needs a checkout with every branch and tag (fetch-depth: 0).
#
# Yes only for an annotated v* tag that resolves to the given full commit, which
# must be on main or on the one release branch below. No input chooses the
# branch. Every ref is named in full, so no tag or branch of a similar name can
# stand in for another. A branch that is not there allows nothing.
#
# With neither tag nor commit, and nothing to publish, the answer is yes: that
# run only validates main.
set -eu

release_branch=release/v0.1

tag=${RELEASE_TAG:-}
commit=${RELEASE_COMMIT:-}
no() {
	echo "release-ref: $*" >&2
	exit 1
}

if [ "${PUBLISH:-}" = false ] && [ -z "$tag" ] && [ -z "$commit" ]; then
	echo "release-ref: no tag given, validating this main commit"
	exit 0
fi

case "$tag" in
v*) ;;
*) no "give a v* tag and its full commit SHA" ;;
esac
git check-ref-format "refs/tags/$tag" || no "that is not a valid tag name"
case "$commit" in
*[!0-9a-f]*) no "give the tag's full commit SHA" ;;
esac
[ "${#commit}" = 40 ] || no "give the tag's full commit SHA"

[ "$(git cat-file -t "refs/tags/$tag" 2>/dev/null)" = tag ] || no "the tag must exist and be annotated"
# git describe, and so the version in the binaries, uses the name inside the
# tag object. It could differ from the name of the ref.
[ "$(git cat-file tag "refs/tags/$tag" | sed -n '/^$/q;s/^tag //p')" = "$tag" ] || no "the tag object has another name"
tagged=$(git rev-parse --verify --quiet "refs/tags/$tag^{commit}") || no "the tag names no commit"
[ "$tagged" = "$commit" ] || no "the tag resolves to another commit"

for branch in main "$release_branch"; do
	ref=refs/remotes/origin/$branch
	git show-ref --verify --quiet "$ref" || continue
	if git merge-base --is-ancestor "$tagged" "$ref"; then
		echo "release-ref: $tag is on $branch"
		exit 0
	fi
done
no "the commit is on neither main nor $release_branch"
