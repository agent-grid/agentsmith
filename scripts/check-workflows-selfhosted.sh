#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: enforce the runner allowlist. Ordinary
# CI uses self-hosted runners. Manual benchmarks have fixed selectors. The
# v0.1 line has no release.yml and no pages.yml: releases and the docs site
# are built from main. A workflow of either name is refused here, whatever
# runner it names, so neither can come back on a GitHub-hosted runner.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), so
# quoted or escaped keys and flow mappings are seen as GitHub sees them.
# Jobs may use Linux x64 in self-hosted-ci (optionally with one size) or the
# legacy agentsmith-ci selector. The jobs of ci.yml use the shared runners, as
# on main: group self-hosted-ci with exactly the labels general-ci and linux.
# GitHub matches labels case-insensitively.
# Reusable workflow calls (jobs with `uses:`) are refused because they route
# through selectors in the called workflow.
#
# The two benchmark workflows left on this line have their own selectors,
# each that exact file and its one runner only: bench-self-hosted.yml on
# general-ci, linux, and bench-self-hosted-macos.yml on general-ci,
# macos, arm64, both in self-hosted-ci. They run on workflow_dispatch only
# (docs/benchmarks.md, "Controlled benchmark"). No file may name a
# GitHub-hosted or third-party runner.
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
		# The three deleted hosted benchmark files stay named here: a file of
		# one of these names is a benchmark, and no selector is accepted for it.
		bench-github-hosted.yml | bench-blacksmith-2vcpu.yml | bench-blacksmith-4vcpu.yml | bench-self-hosted.yml | bench-self-hosted-macos.yml)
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
		| (strenv(WORKFLOW_FILE) == "release.yml" or strenv(WORKFLOW_FILE) == "pages.yml") as $hosted_file
		| (strenv(WORKFLOW_FILE) == "ci.yml" and
			(.key == "go-checks" or .key == "race-server-first" or .key == "race-server-rest" or .key == "test"
				or .key == "policy" or .key == "release-snapshot")) as $ci
		| (strenv(BENCHMARK) == "true") as $bench
		| (
			($list | type) == "!!seq" and ($list | length) == $count
			and (
				(($selector | type) == "!!seq" and (
					(($hosted_file | not) and ($bench | not) and ($ci | not) and $count == 2
						and $labels[0] == "self-hosted" and $labels[1] == "agentsmith-ci")
				))
				or (($hosted_file | not) and ($selector | type) == "!!map"
					and ($selector | keys | length) == 2 and $selector.group == "self-hosted-ci"
					and (
						(($ci or strenv(WORKFLOW_FILE) == "bench-self-hosted.yml") and $count == 2
							and ($labels | any_c(. == "general-ci"))
							and ($labels | any_c(. == "linux")))
						or (strenv(WORKFLOW_FILE) == "bench-self-hosted-macos.yml" and $count == 3
							and ($labels | any_c(. == "general-ci"))
							and ($labels | any_c(. == "macos"))
							and ($labels | any_c(. == "arm64")))
						or (($bench | not) and ($ci | not) and $labels[0] == "self-hosted"
							and ($labels | any_c(. == "linux"))
							and ($labels | any_c(. == "x64"))
							and ($count == 3 or ($count == 4 and ($labels | any_c(test("^size-[sml]$"))))))
					)
				))
		) as $valid_list
		# This line has no release.yml or pages.yml: both run from main. A
		# file of either name is refused, on a hosted runner and on ours.
		| false as $hosted_release
		# No hosted or third-party runner is accepted on this line: the
		# benchmark workflows that named them are gone.
		| false as $bench_hosted
		| select(((.value | has("uses") | not) and ($valid_list or $hosted_release or $bench_hosted)) | not)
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
	echo "check-workflows-selfhosted: every job must run on our self-hosted runners (no ordinary GitHub-hosted minutes); no workflow is exempt on this line: it has no release.yml, no pages.yml and no hosted benchmark." >&2
	exit 1
fi
echo "check-workflows-selfhosted: ok"
