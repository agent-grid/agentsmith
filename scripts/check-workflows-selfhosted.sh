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
# Jobs may use Linux x64 in self-hosted-ci (optionally with one size) or the
# legacy agentsmith-ci selector. In ci.yml, the Go lanes and their required
# test check use exactly agentsmith-linux and linux. Policy and release-snapshot
# also require posix. GitHub matches labels case-insensitively.
# ci.yml's jobs may instead name the group agentsmith-ci with the one label
# agentsmith-linux (the test gate: or agentsmith-light), as main does: the
# runners this line's CI runs on now.
# Reusable workflow calls (jobs with `uses:`) are refused because they route
# through selectors in the called workflow.
#
# The benchmark workflows have a separate allowlist, each that exact file and
# its one runner only: bench-github-hosted.yml on ubuntu-latest,
# bench-blacksmith-2vcpu.yml and bench-blacksmith-4vcpu.yml on their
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
			(.key == "go-checks" or .key == "race-server-first" or .key == "race-server-rest" or .key == "test")) as $ci_go
		| (strenv(BENCHMARK) == "true") as $bench
		| (strenv(WORKFLOW_FILE) == "ci.yml"
			and (.key == "policy" or .key == "release-snapshot")) as $ci_posix
		| (
			($list | type) == "!!seq" and ($list | length) == $count
			and (
				(($selector | type) == "!!seq" and (
					(($hosted_file | not) and ($bench | not) and ($ci_go | not) and ($ci_posix | not) and $count == 2
						and $labels[0] == "self-hosted" and $labels[1] == "agentsmith-ci")
				))
				or (($hosted_file | not) and ($selector | type) == "!!map"
					and ($selector | keys | length) == 2 and $selector.group == "self-hosted-ci"
					and (
						(($ci_go or $ci_posix)
							and ($labels | any_c(. == "agentsmith-linux"))
							and ($labels | any_c(. == "linux"))
							and (($ci_go and $count == 2)
								or ($ci_posix and $count == 3 and ($labels | any_c(. == "posix")))))
						or (strenv(WORKFLOW_FILE) == "bench-self-hosted-macos.yml" and $count == 3
							and ($labels | any_c(. == "general-ci"))
							and ($labels | any_c(. == "macos"))
							and ($labels | any_c(. == "arm64")))
						or (strenv(WORKFLOW_FILE) == "bench-self-hosted.yml" and $count == 3
							and ($labels | any_c(. == "general-ci"))
							and ($labels | any_c(. == "posix"))
							and ($labels | any_c(. == "linux")))
						or (($bench | not) and ($ci_go | not) and ($ci_posix | not) and $labels[0] == "self-hosted"
							and ($labels | any_c(. == "linux"))
							and ($labels | any_c(. == "x64"))
							and ($count == 3 or ($count == 4 and ($labels | any_c(test("^size-[sml]$"))))))
					)
				)
				# ci.yml on the present runners (v0.1 line): the group
				# agentsmith-ci with the one label agentsmith-linux, or for the
				# test gate, which only compares results, agentsmith-light.
				or (($selector | type) == "!!map" and ($selector | keys | length) == 2
					and $selector.group == "agentsmith-ci" and ($ci_go or $ci_posix) and $count == 1
					and ($labels[0] == "agentsmith-linux" or (.key == "test" and $labels[0] == "agentsmith-light"))))
		) as $valid_list
		| ($hosted_file and ($selector | type) == "!!str" and ($selector | downcase) == "ubuntu-latest") as $hosted_release
		| (($selector | type) == "!!str" and (
			(strenv(WORKFLOW_FILE) == "bench-github-hosted.yml" and ($selector | downcase) == "ubuntu-latest")
			or (strenv(WORKFLOW_FILE) == "bench-blacksmith-2vcpu.yml" and ($selector | downcase) == "blacksmith-2vcpu-ubuntu-2404")
			or (strenv(WORKFLOW_FILE) == "bench-blacksmith-4vcpu.yml" and ($selector | downcase) == "blacksmith-4vcpu-ubuntu-2404")
		)) as $bench_hosted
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
	echo "check-workflows-selfhosted: every job must run on our self-hosted runners (no ordinary GitHub-hosted minutes); only release.yml, pages.yml and manual hosted benchmarks are exempt." >&2
	exit 1
fi
echo "check-workflows-selfhosted: ok"
