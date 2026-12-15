#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: enforce the runner allowlist. Ordinary
# CI uses self-hosted runners. Release, Pages and manual benchmarks have fixed
# selectors. release.yml (that exact file name) runs every job on the literal
# `ubuntu-latest`, so a release never runs on a persistent runner that PR and
# branch jobs share. pages.yml (that exact file name) does the same, so the
# job that deploys the public docs site with a Pages token never runs on a
# persistent runner either.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), so
# quoted or escaped keys and flow mappings are seen as GitHub sees them.
# The dedicated agentsmith-ci group accepts the exact heavy and light job
# selectors below. The fleet assigns both labels only to Linux registrations.
# Labels match case-insensitively.
# Reusable workflow calls (jobs with `uses:`) are refused because they route
# through selectors in the called workflow.
#
# The Linux fleet benchmark shares the heavy selector. The two Blacksmith
# benchmarks have fixed selectors. Benchmark workflows are manual only.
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
		| (strenv(WORKFLOW_FILE) == "release.yml" or strenv(WORKFLOW_FILE) == "pages.yml") as $hosted_file
		| strenv(WORKFLOW_FILE) as $file
		| (($file == "ci.yml" and (.key == "race-server-first"
			or .key == "race-server-rest" or .key == "race-server-third"))
			or ($file == "bench-self-hosted.yml" and .key == "benchmark")) as $heavy
		| ($file == "ci.yml" and (.key == "test" or .key == "policy")) as $light
		| (($selector | type) == "!!map" and ($selector | keys | length) == 2
			and $selector.group == "agentsmith-ci" and ($list | type) == "!!seq"
			and ($list | length) == 1 and $count == 1
			and (($heavy and $labels[0] == "agentsmith-linux")
				or ($light and $labels[0] == "agentsmith-light"))) as $dedicated
		| ($hosted_file and ($selector | type) == "!!str" and ($selector | downcase) == "ubuntu-latest") as $hosted_release
		| (($selector | type) == "!!str" and (
			(strenv(WORKFLOW_FILE) == "bench-blacksmith-2vcpu.yml" and ($selector | downcase) == "blacksmith-2vcpu-ubuntu-2404")
			or (strenv(WORKFLOW_FILE) == "bench-blacksmith-4vcpu.yml" and ($selector | downcase) == "blacksmith-4vcpu-ubuntu-2404")
		)) as $bench_hosted
		| select(((.value | has("uses") | not) and ($dedicated or $hosted_release or $bench_hosted)) | not)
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
	echo "check-workflows-selfhosted: every job must run on our self-hosted runners (no ordinary GitHub-hosted minutes); only release.yml and pages.yml may use GitHub-hosted runners." >&2
	exit 1
fi
echo "check-workflows-selfhosted: ok"
