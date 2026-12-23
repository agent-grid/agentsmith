#!/bin/sh
# check-workflows-outsiders.sh [DIR]: fail if any workflow could run CI for
# someone outside this repository: a pull request from a fork.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), like
# check-workflows-selfhosted.sh, so quoted keys and flow forms are seen as
# GitHub sees them. A workflow may be triggered only by push, pull_request,
# workflow_dispatch or schedule: pull_request_target, workflow_run,
# issue_comment, workflow_call and the rest are refused. Every job in every
# workflow, whatever its runs-on (a label list, a runner group map, an
# expression) and reusable workflow calls included, must carry exactly the
# job-level guard below. Only the required ci.yml test job may use always()
# with the same fork check. The three race jobs may add the docs-only condition.
# The release.yml and pages.yml jobs must carry their own stricter guard: main
# only, and never a pull request. GUARD lets push, workflow_dispatch and
# schedule through, and a pull request only when its head branch is in this
# repository. Only someone with write access can push
# a branch here, so that proves an insider; an outsider's pull request always
# comes from a fork. author_association is not used: GitHub reports an org
# member with private membership as CONTRIBUTOR, which would block the owner.
#
# This is defence in depth, not the boundary: a fork's pull request runs the
# workflow files from its own branch, so it could drop the guard. The boundary
# is the GitHub settings listed in SPEC.md §11 (fork-run approval and which
# runner groups this repository can reach). Set YQ to a yq binary to skip the
# download.
# shellcheck disable=SC2016,SC2089,SC2090  # yq programs and the guard are literal text
set -eu

# Keep in step with every guarded job in .github/workflows.
GUARD="\${{ github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository }}"
GUARD_WITH_CANCEL="\${{ !cancelled() && (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) }}"
GUARD_WITH_ALWAYS="\${{ always() && (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) }}"
GUARD_WITH_PATHS="\${{ (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) && (github.event_name != 'pull_request' || needs.changes.outputs.docs_only != 'true') }}"
RELEASE_TEST="\${{ github.ref == 'refs/heads/main' && github.event_name == 'workflow_dispatch' }}"
RELEASE_PUBLISH="\${{ github.ref == 'refs/heads/main' && github.event_name == 'workflow_dispatch' && inputs.publish }}"
PAGES_BUILD="\${{ github.ref == 'refs/heads/main' && (github.event_name == 'push' || github.event_name == 'workflow_dispatch') }}"
PAGES_DEPLOY="\${{ github.ref == 'refs/heads/main' && (github.event_name == 'push' || (github.event_name == 'workflow_dispatch' && inputs.deploy)) }}"
export GUARD GUARD_WITH_CANCEL GUARD_WITH_ALWAYS GUARD_WITH_PATHS
export RELEASE_TEST RELEASE_PUBLISH PAGES_BUILD PAGES_DEPLOY

dir=${1:-.github/workflows}
here=$(cd "$(dirname "$0")" && pwd)

yq=${YQ:-}
if [ -z "$yq" ]; then
	bin=$(mktemp -d)
	trap 'rm -rf "$bin"' EXIT
	sh "$here/ci-tool.sh" yq "$bin" >/dev/null
	yq="$bin/yq"
fi

bad=0
found=0
# Every file GitHub could load as a workflow, dotfiles included.
for f in "$dir"/*.yml "$dir"/*.yaml "$dir"/.*.yml "$dir"/.*.yaml; do
	[ -f "$f" ] || continue
	found=1
	# The events, whichever form `on` takes: a string, a list or a map.
	if ! events=$("$yq" -r '
		.on as $o
		| ($o | tag) as $t
		| (if $t == "!!str" then [$o] elif $t == "!!seq" then $o elif $t == "!!map" then ($o | keys) else ["missing-on"] end)
		| .[]' "$f" 2>&1); then
		echo "$f: not valid YAML: $events" >&2
		bad=1
		continue
	fi
	for e in $events; do
		case "$e" in
		push | pull_request | workflow_dispatch | schedule) ;;
		pull_request_target)
			echo "$f: pull_request_target runs a fork's pull request with this repository's secrets and write token; never use it" >&2
			bad=1
			;;
		*)
			echo "$f: trigger $e is not approved (only push, pull_request, workflow_dispatch and schedule)" >&2
			bad=1
			;;
		esac
	done
	# Every job, whatever its runner: a runs-on group map, an expression or
	# a reusable workflow call can land on a self-hosted runner too.
	jobs=$(WORKFLOW_FILE="${f##*/}" "$yq" -r '
		(.jobs // {}) | to_entries | .[]
		| strenv(WORKFLOW_FILE) as $file
		| ($file == "release.yml" or $file == "pages.yml") as $publisher
		| select(($publisher | not) or ((
			($file == "release.yml" and .key == "test" and .value.if == strenv(RELEASE_TEST))
			or ($file == "release.yml" and .key == "release" and .value.if == strenv(RELEASE_PUBLISH))
			or ($file == "pages.yml" and .key == "build" and .value.if == strenv(PAGES_BUILD))
			or ($file == "pages.yml" and .key == "deploy" and .value.if == strenv(PAGES_DEPLOY))) | not))
		| select($publisher or (.value.if != strenv(GUARD) and .value.if != strenv(GUARD_WITH_CANCEL)))
		| select((strenv(WORKFLOW_FILE) == "ci.yml" and .key == "test"
			and .value.if == strenv(GUARD_WITH_ALWAYS)) | not)
		| select((strenv(WORKFLOW_FILE) == "ci.yml"
			and (.key == "race-server-first" or .key == "race-server-rest" or .key == "race-server-third")
			and .value.if == strenv(GUARD_WITH_PATHS)) | not)
		| .key' "$f")
	for j in $jobs; do
		echo "$f: job $j lacks the outsider guard (see scripts/check-workflows-outsiders.sh)" >&2
		bad=1
	done
done

if [ "$found" = 0 ]; then
	echo "check-workflows-outsiders: no workflow files in $dir" >&2
	exit 2
fi
if [ "$bad" = 1 ]; then
	echo "check-workflows-outsiders: no CI may run for pull requests from outside this repository." >&2
	exit 1
fi
echo "check-workflows-outsiders: ok"
