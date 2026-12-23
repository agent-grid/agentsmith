#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: enforce the runner allowlist. Every job
# in every workflow runs on our own runners; GitHub-hosted runners are refused
# with no exception. release.yml and pages.yml (those exact file names) use the
# agentsmith-release group, whose runners take no PR or branch job: the build
# label for the read-only job, the publish label for the job with a write token.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), so
# quoted or escaped keys and flow mappings are seen as GitHub sees them.
# The dedicated agentsmith-ci group accepts the exact heavy and light job
# selectors below. The short changes and test jobs name the group alone, so any
# runner in it can take them. Every registration in the group is Linux.
# Labels match case-insensitively.
# Reusable workflow calls (jobs with `uses:`) are refused because they route
# through selectors in the called workflow.
#
# The manual Linux fleet benchmark shares the heavy selector.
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
			or .key == "race-server-rest" or .key == "race-server-third"))
			or ($file == "bench-self-hosted.yml" and .key == "benchmark")) as $heavy
		| ($file == "ci.yml" and .key == "policy") as $light
		| ($file == "ci.yml" and (.key == "changes" or .key == "test")) as $any
		| (($selector | type) == "!!map" and ($selector | keys | length) == 2
			and $selector.group == "agentsmith-ci" and ($list | type) == "!!seq"
			and ($list | length) == 1 and $count == 1
			and (($heavy and $labels[0] == "agentsmith-linux")
				or ($light and $labels[0] == "agentsmith-light"))) as $dedicated
		| ($any and ($selector | type) == "!!map" and ($selector | keys | length) == 1
			and $selector.group == "agentsmith-ci") as $group_only
		| (($file == "release.yml" and .key == "test")
			or ($file == "pages.yml" and .key == "build")) as $build
		| (($file == "release.yml" and .key == "release")
			or ($file == "pages.yml" and .key == "deploy")) as $publish
		| (($selector | type) == "!!map" and ($selector | keys | length) == 2
			and $selector.group == "agentsmith-release" and ($list | type) == "!!seq"
			and ($list | length) == 1 and $count == 1
			and (($build and $labels[0] == "agentsmith-release-build")
				or ($publish and $labels[0] == "agentsmith-release-publish"))) as $publisher
		| select(((.value | has("uses") | not) and ($dedicated or $group_only or $publisher)) | not)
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
	echo "check-workflows-selfhosted: every job must run on our self-hosted runners; GitHub-hosted runners are forbidden." >&2
	exit 1
fi
echo "check-workflows-selfhosted: ok"
