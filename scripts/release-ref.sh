#!/bin/sh
# release-ref.sh: may this commit be built as a release, or as a trial of one?
# For release.yml, which runs it from main's tree, never from the released one.
# Reads RELEASE_TAG, RELEASE_COMMIT and PUBLISH; needs a checkout with every
# branch and tag (fetch-depth: 0).
#
#   PUBLISH  tag  commit
#   true     yes  yes     a release
#   false    yes  yes     a trial of a tag
#   false    no   yes     a trial before there is a tag
#   false    no   no      a trial of this main commit
#
# Everything else is refused. A tag must be annotated, look like v1.2.3 or
# v1.2.3-rc.1 and resolve to the given full commit. A v0.1.* tag must be on
# release/v0.1 and not on main, any other tag on main. So no commit of main can
# be released as v0.1.3 by mistake, those from before the line was cut included.
# Without a tag the commit must be on one of the two.
#
# No input chooses the branches. Every ref is named in full, so no tag or
# branch of a similar name can stand in for another. A branch that is not there
# allows nothing.
set -eu

line=release/v0.1 # the branch of the v0.1.* tags

tag=${RELEASE_TAG:-}
commit=${RELEASE_COMMIT:-}
no() {
	echo "release-ref: $*" >&2
	exit 1
}
# on BRANCH: whether the commit is on origin's branch of exactly this name.
on() {
	git show-ref --verify --quiet "refs/remotes/origin/$1" &&
		git merge-base --is-ancestor "$commit" "refs/remotes/origin/$1"
}

case "${PUBLISH:-}" in
true) [ -n "$tag" ] || no "publishing needs a tag and its full commit SHA" ;;
false)
	if [ -z "$tag" ] && [ -z "$commit" ]; then
		echo "release-ref: a trial of this main commit"
		exit 0
	fi
	;;
*) no "PUBLISH must be true or false" ;;
esac

case "$commit" in
*[!0-9a-f]*) no "give the full commit SHA" ;;
esac
[ "${#commit}" = 40 ] || no "give the full commit SHA"
[ "$(git cat-file -t "$commit" 2>/dev/null)" = commit ] || no "there is no such commit"

if [ -z "$tag" ]; then
	for branch in main "$line"; do
		if on "$branch"; then
			echo "release-ref: a trial of $commit, which is on $branch"
			exit 0
		fi
	done
	no "the commit is on neither main nor $line"
fi

case "$tag" in
*[!0-9A-Za-z.-]*) no "that is not a version tag" ;;
esac
number='(0|[1-9][0-9]*)'
echo "$tag" | grep -Eq "^v$number\.$number\.$number(-[0-9A-Za-z.-]+)?\$" || no "that is not a version tag"
[ "$(git cat-file -t "refs/tags/$tag" 2>/dev/null)" = tag ] || no "the tag must exist and be annotated"
# git describe, and so the version in the binaries, uses the name inside the
# tag object. It could differ from the name of the ref.
[ "$(git cat-file tag "refs/tags/$tag" | sed -n '/^$/q;s/^tag //p')" = "$tag" ] || no "the tag object has another name"
[ "$(git rev-parse --verify --quiet "refs/tags/$tag^{commit}")" = "$commit" ] || no "the tag resolves to another commit"

case "$tag" in
v0.1.*)
	branch=$line
	git show-ref --verify --quiet refs/remotes/origin/main || no "there is no main to compare with"
	! on main || no "the commit of $tag is on main, not on $line alone"
	;;
*) branch=main ;;
esac
on "$branch" || no "the commit of $tag is not on $branch"
echo "release-ref: $tag is on $branch"
