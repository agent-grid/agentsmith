#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: enforce the runner allowlist. Ordinary
# CI uses self-hosted runners. Release, Pages and manual benchmarks have fixed
# selectors. Publisher jobs use their own group with separate build and publish
# registrations. No job can select a GitHub-hosted runner.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), so
# quoted or escaped keys and flow mappings are seen as GitHub sees them.
# Jobs may use Linux x64 in self-hosted-ci (optionally with one size) or the
# legacy agentsmith-ci selector. In ci.yml, the three race lanes use
# agentsmith-linux and linux. The lane with the release snapshot also requires
# posix. The test gate and
# policy use only the Linux-only agentsmith-light label. Labels match
# case-insensitively.
# Reusable workflow calls (jobs with `uses:`) are refused because they route
# through selectors in the called workflow.
#
# The benchmark workflows have a separate allowlist, each that exact file and
# its one runner only: bench-blacksmith-2vcpu.yml and bench-blacksmith-4vcpu.yml on their
# Blacksmith label, bench-self-hosted.yml on general-ci, posix, linux, and
# bench-self-hosted-macos.yml on self-hosted-ci with general-ci, macos, arm64. They run
# on workflow_dispatch only (docs/benchmarks.md, "Controlled benchmark").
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
	benchmark=false
	case "$workflow" in
		bench-blacksmith-2vcpu.yml | bench-blacksmith-4vcpu.yml | bench-self-hosted.yml | bench-self-hosted-macos.yml)
			benchmark=true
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
	if ! jobs=$(WORKFLOW_FILE="$workflow" BENCHMARK="$benchmark" "$yq" -r '
		(.jobs // {}) | to_entries | .[]
		| .value["runs-on"] as $selector
		| (if ($selector | type) == "!!map" then $selector.labels else $selector end) as $list
		| [$list | select(type == "!!seq") | .[] | select(type == "!!str") | downcase] as $labels
		| ($labels | length) as $count
		| (strenv(WORKFLOW_FILE) == "release.yml" or strenv(WORKFLOW_FILE) == "pages.yml") as $publisher_file
		| (strenv(WORKFLOW_FILE) == "ci.yml" and
			(.key == "race-server-first" or .key == "race-server-third")) as $ci_go
		| (strenv(BENCHMARK) == "true") as $bench
		| (strenv(WORKFLOW_FILE) == "ci.yml"
			and (.key == "test" or .key == "policy")) as $ci_light
		| (strenv(WORKFLOW_FILE) == "ci.yml" and .key == "race-server-rest") as $ci_snapshot
		| ($ci_go or $ci_light or $ci_snapshot) as $ci_job
		| (
			($list | type) == "!!seq" and ($list | length) == $count
			and (
				(($selector | type) == "!!seq" and (
					(($publisher_file | not) and ($bench | not) and ($ci_job | not) and $count == 2
						and $labels[0] == "self-hosted" and $labels[1] == "agentsmith-ci")
				))
				or (($publisher_file | not) and ($selector | type) == "!!map"
					and ($selector | keys | length) == 2 and $selector.group == "self-hosted-ci"
					and (
						($ci_go and $count == 2
							and ($labels | any_c(. == "agentsmith-linux"))
							and ($labels | any_c(. == "linux")))
						or ($ci_light and $count == 1 and $labels[0] == "agentsmith-light")
						or ($ci_snapshot and $count == 3
							and ($labels | any_c(. == "agentsmith-linux"))
							and ($labels | any_c(. == "linux"))
							and ($labels | any_c(. == "posix")))
						or (strenv(WORKFLOW_FILE) == "bench-self-hosted-macos.yml" and $count == 3
							and ($labels | any_c(. == "general-ci"))
							and ($labels | any_c(. == "macos"))
							and ($labels | any_c(. == "arm64")))
						or (strenv(WORKFLOW_FILE) == "bench-self-hosted.yml" and $count == 3
							and ($labels | any_c(. == "general-ci"))
							and ($labels | any_c(. == "posix"))
							and ($labels | any_c(. == "linux")))
						or (($bench | not) and ($ci_job | not) and $labels[0] == "self-hosted"
							and ($labels | any_c(. == "linux"))
							and ($labels | any_c(. == "x64"))
							and ($count == 3 or ($count == 4 and ($labels | any_c(test("^size-[sml]$"))))))
					)
				))
		) as $valid_list
		| (($selector | type) == "!!map" and ($selector | keys | length) == 2
			and $selector.group == "agentsmith-release" and ($list | type) == "!!seq"
			and ($list | length) == 1 and $count == 1 and (
				(((strenv(WORKFLOW_FILE) == "release.yml" and .key == "test")
					or (strenv(WORKFLOW_FILE) == "pages.yml" and .key == "build"))
					and $labels[0] == "agentsmith-release-build")
				or (((strenv(WORKFLOW_FILE) == "release.yml" and .key == "release")
					or (strenv(WORKFLOW_FILE) == "pages.yml" and .key == "deploy"))
					and $labels[0] == "agentsmith-release-publish")
			)) as $publisher
		| (($selector | type) == "!!str" and (
			(strenv(WORKFLOW_FILE) == "bench-blacksmith-2vcpu.yml" and ($selector | downcase) == "blacksmith-2vcpu-ubuntu-2404")
			or (strenv(WORKFLOW_FILE) == "bench-blacksmith-4vcpu.yml" and ($selector | downcase) == "blacksmith-4vcpu-ubuntu-2404")
		)) as $blacksmith
		| select(((.value | has("uses") | not) and ($valid_list or $publisher or $blacksmith)) | not)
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
	echo "check-workflows-selfhosted: GitHub-hosted runners are forbidden." >&2
	exit 1
fi
echo "check-workflows-selfhosted: ok"
