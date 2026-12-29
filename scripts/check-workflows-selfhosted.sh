#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: enforce the runner allowlist. Every job
# in every workflow runs on our own runners; no file may name a GitHub-hosted
# one, in any form. Only the exact selectors below pass.
#
# release.yml (that exact file name) may use only the agentsmith-release label,
# and no other file may use it: no PR job is pointed at the release runner, and
# no release job lands on a runner that PR and branch jobs share.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), so
# quoted or escaped keys and flow mappings are seen as GitHub sees them.
# The dedicated agentsmith-ci group accepts the exact heavy and light job
# selectors below. Every job that names a runner group also names a label: a
# group alone could land on any runner in it, so no runner could be drained.
# Labels match case-insensitively.
# Reusable workflow calls (jobs with `uses:`) are refused because they route
# through selectors in the called workflow.
#
# The manual Linux fleet benchmark and the deploy build share the heavy
# selector. deploy-build.yml must run on pushes to main only: a deploy takes its
# files, so no other event may produce them.
#
# wake-check.yml (that exact file name) is a temporary manual check (#872). It
# may wait for one of four wake-check labels, and only as written in wake_check
# below: same trigger, input, runner, permissions and step, comments aside.
#
# This is a cost and hygiene guard, not a security boundary: a PR can edit
# it. Set YQ to a yq binary to skip the download.
set -eu

dir=${1:-.github/workflows}
here=$(cd "$(dirname "$0")" && pwd)

yq=${YQ:-}
if [ -z "$yq" ]; then
	bin=$(mktemp -d)
	trap 'rm -rf "$bin"' EXIT
	sh "$here/ci-tool.sh" yq "$bin" >/dev/null
	yq="$bin/yq"
fi

# shellcheck disable=SC2016  # the Actions expressions are literal
wake_check='{"name":"Wake check","on":{"workflow_dispatch":{"inputs":{"runner":{"description":"Which runner to wait for","type":"choice","required":true,"options":["a","b","c","d"]}}}},"permissions":{},"concurrency":{"group":"wake-check","cancel-in-progress":false},"jobs":{"wake-check":{"if":"${{ github.event_name != '\''pull_request'\'' || github.event.pull_request.head.repo.full_name == github.repository }}","runs-on":{"group":"agentsmith-ci","labels":["wake-check-${{ inputs.runner }}"]},"timeout-minutes":5,"steps":[{"run":"echo \"wake check done\""}]}}}'

bad=0
found=0
# Every file GitHub could load as a workflow, dotfiles included.
for f in "$dir"/*.yml "$dir"/*.yaml "$dir"/.*.yml "$dir"/.*.yaml; do
	[ -f "$f" ] || continue
	found=1
	workflow=${f##*/}
	case "$workflow" in
		bench-*.yml | bench-*.yaml)
			# shellcheck disable=SC2016  # Variables belong to yq.
			if ! events=$("$yq" -r '
				.on as $trigger
				| ($trigger | tag) as $type
				| (if $type == "!!map" then ($trigger | keys)
					elif $type == "!!seq" then $trigger
					else [$trigger] end)
				| .[]
			' "$f" 2>/dev/null) || [ "$events" != workflow_dispatch ]; then
				echo "$f: benchmark workflows must run on workflow_dispatch only" >&2
				bad=1
			fi
			;;
		deploy-build.yml)
			if ! events=$("$yq" -o=json -I=0 '.on' "$f" 2>/dev/null) ||
				[ "$events" != '{"push":{"branches":["main"]}}' ]; then
				echo "$f: the deploy build must run on pushes to main only" >&2
				bad=1
			fi
			;;
		wake-check.yml)
			if ! content=$("$yq" -o=json -I=0 '.' "$f" 2>/dev/null) ||
				[ "$content" != "$wake_check" ]; then
				echo "$f: the wake check must be exactly the workflow in scripts/check-workflows-selfhosted.sh" >&2
				bad=1
			fi
			;;
	esac
	# Convert only literal string labels. Check the length below so that
	# a selector containing a non-string value cannot pass after filtering.
	# shellcheck disable=SC2016  # yq variables and the Actions expression marker are literal
	if ! jobs=$(WORKFLOW_FILE="$workflow" "$yq" -r '
		(.jobs // {}) | to_entries | .[]
		| .value["runs-on"] as $selector
		| (if ($selector | type) == "!!map" then $selector.labels else $selector end) as $list
		| [$list | select(type == "!!seq") | .[] | select(type == "!!str") | downcase] as $labels
		| ($labels | length) as $count
		| strenv(WORKFLOW_FILE) as $file
		| (($file == "ci.yml" and (.key == "race-server-first"
			or .key == "race-server-rest" or .key == "race-server-third"
			or .key == "race-server-fourth"))
			or ($file == "bench-self-hosted.yml" and .key == "benchmark")
			or ($file == "deploy-build.yml" and .key == "build")) as $heavy
		| (($file == "ci.yml" and (.key == "changes" or .key == "policy" or .key == "test"
			or .key == "ui"))
			or ($file == "pages.yml" and (.key == "build" or .key == "deploy"))) as $light
		| ($file == "release.yml") as $release
		| ($file == "wake-check.yml" and .key == "wake-check") as $wake
		| (($selector | type) == "!!map" and ($selector | keys | length) == 2
			and $selector.group == "agentsmith-ci" and ($list | type) == "!!seq"
			and ($list | length) == 1 and $count == 1
			and (($heavy and $labels[0] == "agentsmith-linux")
				or ($light and $labels[0] == "agentsmith-light")
				or ($release and $labels[0] == "agentsmith-release")
				or ($wake and $labels[0] == "wake-check-${{ inputs.runner }}"))) as $dedicated
		| select(((.value | has("uses") | not) and $dedicated) | not)
		| .key' "$f" 2>&1); then
		echo "$f: unable to check runs-on: $jobs" >&2
		bad=1
		continue
	fi
	for j in $jobs; do
		echo "$f: job $j must use an approved runs-on selector for this job (reusable workflow calls are refused)" >&2
		bad=1
	done
done

if [ "$found" = 0 ]; then
	echo "check-workflows-selfhosted: no workflow files in $dir" >&2
	exit 2
fi
if [ "$bad" = 1 ]; then
	echo "check-workflows-selfhosted: every job must run on our self-hosted runners; no workflow may use a GitHub-hosted runner, and agentsmith-release is for release.yml only." >&2
	exit 1
fi
echo "check-workflows-selfhosted: ok"
