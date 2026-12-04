#!/bin/sh
# check-workflows-outsiders.sh [DIR]: fail if any workflow could run CI for
# someone outside this repository: a pull request from a fork.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), like
# check-workflows-selfhosted.sh, so quoted keys and flow forms are seen as
# GitHub sees them. A workflow may be triggered only by push, pull_request,
# workflow_dispatch or schedule, plus the dedicated ordinary workflow_call: pull_request_target, workflow_run,
# issue_comment and the rest can run for outsiders and are refused. Every job
# in every workflow, whatever its runs-on (a label list, a runner group map,
# an expression) and reusable workflow calls included, must carry exactly the
# job-level `if:` below (GUARD, the targeted canary guard, or the callee lane guard). GUARD lets push,
# workflow_dispatch and schedule through, and a pull request only when its
# head branch is in this repository. Only someone with write access can push
# a branch here, so that proves an insider; an outsider's pull request always
# comes from a fork. author_association is not used: GitHub reports an org
# member with private membership as CONTRIBUTOR, which would block the owner.
#
# This is defence in depth, not the boundary: a fork's pull request runs the
# workflow files from its own branch, so it could drop the guard. The boundary
# is the repository settings listed in SPEC.md §11 (fork pull request
# workflows off). Set YQ to a yq binary to skip the download.
# shellcheck disable=SC2016,SC2089,SC2090  # yq programs and the guard are literal text
set -eu

# Keep in step with every guarded job in .github/workflows.
GUARD="\${{ github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository }}"
# Match the folded job condition. The canary namespace excludes default
# selectors. Substrings cover the privileged words in runnername and
# routing.ReservedLabel independently of delimiters and platform suffixes.
CANARY_GUARD=$(paste -s -d ' ' - <<'EOF'
${{ (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository)
&& github.event_name == 'workflow_dispatch'
&& startsWith(inputs.runner_label, 'canary-') && inputs.runner_label != 'canary-'
&& !endsWith(inputs.runner_label, ' ')
&& !contains(toJSON(inputs.runner_label), '\')
&& !contains(inputs.runner_label, 'release') && !contains(inputs.runner_label, 'deploy')
&& !contains(inputs.runner_label, 'sign') && !contains(inputs.runner_label, 'prod')
&& !contains(inputs.runner_label, 'prd') && !contains(inputs.runner_label, 'ship')
&& !contains(inputs.runner_label, 'promot') && !contains(inputs.runner_label, 'publish')
&& !contains(inputs.runner_label, 'upload') && !contains(inputs.runner_label, 'notar')
&& !contains(inputs.runner_label, 'quarantine') }}
EOF
)
export CANARY_GUARD

ordinary_guard() {
	lane=$1
	caller="agent-grid/agentsmith/.github/workflows/$2.yml"
	cat <<EOF | tr '\n' ' ' | sed 's/ $//'
\${{ github.repository == 'agent-grid/agentsmith'
&& inputs.lane == '$lane'
&& ((github.event_name == 'pull_request'
&& github.event.pull_request.head.repo.full_name == github.repository
&& github.event.pull_request.base.repo.full_name == github.repository
&& github.ref == format('refs/pull/{0}/merge', github.event.pull_request.number)
&& (github.workflow_ref == format('$caller@{0}', github.ref)
|| github.workflow_ref == format('$caller@refs/heads/{0}', github.event.pull_request.base.ref)))
|| (((github.event_name == 'push' && github.ref == 'refs/heads/main')
|| (github.event_name == 'workflow_dispatch'
&& (startsWith(github.ref, 'refs/heads/') || startsWith(github.ref, 'refs/tags/'))))
&& github.workflow_ref == format('$caller@{0}', github.ref))) }}
EOF
}
ORDINARY_TEST_GUARD=$(ordinary_guard test ci)
ORDINARY_POLICY_GUARD=$(ordinary_guard policy policy)
ORDINARY_SNAPSHOT_GUARD=$(ordinary_guard release-snapshot release-check)
export GUARD ORDINARY_TEST_GUARD ORDINARY_POLICY_GUARD ORDINARY_SNAPSHOT_GUARD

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
		push | pull_request | workflow_dispatch | schedule)
			if [ "${f##*/}" = ordinary-ci.yml ]; then
				echo "$f: ordinary CI must be callable only" >&2
				bad=1
			fi
			;;
		workflow_call)
			if [ "${f##*/}" != ordinary-ci.yml ]; then
				echo "$f: only ordinary-ci.yml may use workflow_call" >&2
				bad=1
			fi
			;;
		pull_request_target)
			echo "$f: pull_request_target runs a fork's pull request with this repository's secrets and write token; never use it" >&2
			bad=1
			;;
		*)
			echo "$f: trigger $e is not approved for this workflow" >&2
			bad=1
			;;
		esac
	done
	# Every job, whatever its runner: a runs-on group map, an expression or
	# a reusable workflow call can land on a self-hosted runner too.
	if [ "${f##*/}" = selfhosted-canary.yml ]; then
		if ! "$yq" -e '
			.on as $events
			| $events.workflow_dispatch.inputs as $inputs
			| .jobs.canary as $job
			| [
				($events | type) == "!!map", ($events | keys | length) == 1,
				($inputs | type) == "!!map", ($inputs | keys | length) == 1,
				$inputs.runner_label.type == "string", $inputs.runner_label.required == true,
				(.permissions | type) == "!!map", (.permissions | keys | length) == 0,
				(.jobs | keys | length) == 1, $job.if == strenv(CANARY_GUARD),
				($job["runs-on"] | type) == "!!seq", ($job["runs-on"] | length) == 2,
				$job["runs-on"][0] == "self-hosted", $job["runs-on"][1] == "${{ inputs.runner_label }}"
			] | all' "$f" >/dev/null; then
			echo "$f: expected one dispatch-only canary with a guarded runner_label and no token permissions" >&2
			bad=1
		fi
		continue
	fi
	if [ "${f##*/}" = ordinary-ci.yml ]; then
		jobs=$("$yq" -r '(.jobs // {}) | keys | .[] | select(. != "test" and . != "policy" and . != "release-snapshot")' "$f")
		for lane in test policy release-snapshot; do
			case "$lane" in
			test) expected=$ORDINARY_TEST_GUARD ;;
			policy) expected=$ORDINARY_POLICY_GUARD ;;
			release-snapshot) expected=$ORDINARY_SNAPSHOT_GUARD ;;
			esac
			actual=$(ORDINARY_LANE="$lane" "$yq" -r '.jobs[strenv(ORDINARY_LANE)].if' "$f")
			if [ "$actual" != "$expected" ]; then
				jobs="$jobs $lane"
			fi
		done
	else
		jobs=$("$yq" -r '(.jobs // {}) | to_entries | .[] | select(.value.if != strenv(GUARD)) | .key' "$f")
	fi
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
