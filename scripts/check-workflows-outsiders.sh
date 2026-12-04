#!/bin/sh
# check-workflows-outsiders.sh [DIR]: fail if any workflow could run CI for
# someone outside this repository: a pull request from a fork.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), like
# check-workflows-selfhosted.sh, so quoted keys and flow forms are seen as
# GitHub sees them. A workflow may be triggered only by push, pull_request,
# workflow_dispatch or schedule: pull_request_target, workflow_run,
# issue_comment and the rest can run for outsiders and are refused. Every job
# in every workflow, whatever its runs-on (a label list, a runner group map,
# an expression) and reusable workflow calls included, must carry the
# job-level predicate below (GUARD): it lets push,
# workflow_dispatch and schedule through, and a pull request only when its
# head branch is in this repository. Only someone with write access can push
# a branch here, so that proves an insider; an outsider's pull request always
# comes from a fork. author_association is not used: GitHub reports an org
# member with private membership as CONTRIBUTOR, which would block the owner.
# The targeted canary also checks its label before GitHub schedules it.
#
# This is defence in depth, not the boundary: a fork's pull request runs the
# workflow files from its own branch, so it could drop the guard. The boundary
# is the repository settings listed in SPEC.md §11 (fork pull request
# workflows off). Set YQ to a yq binary to skip the download.
# shellcheck disable=SC2016,SC2089,SC2090  # yq programs and the guard are literal text
set -eu

# Keep in step with every guarded job in .github/workflows.
GUARD="\${{ github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository }}"
export GUARD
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
			echo "$f: trigger $e is not allowed (only push, pull_request, workflow_dispatch and schedule)" >&2
			bad=1
			;;
		esac
	done
	# Every job, whatever its runner: a runs-on group map, an expression or
	# a reusable workflow call can land on a self-hosted runner too.
	jobs=$(WORKFLOW_FILE="${f##*/}" "$yq" -r '
		.on as $events
		| (.jobs // {}) | to_entries | .[]
		| select(
			if strenv(WORKFLOW_FILE) == "selfhosted-canary.yml" and .key == "canary"
				and (.value["runs-on"] | type) == "!!seq"
				and .value["runs-on"][1] == "${{ inputs.runner_label }}"
			then .value.if != strenv(CANARY_GUARD)
				or ($events | keys | length) != 1
				or $events.workflow_dispatch.inputs.runner_label.type != "string"
				or $events.workflow_dispatch.inputs.runner_label.required != true
			else .value.if != strenv(GUARD)
			end
		)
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
