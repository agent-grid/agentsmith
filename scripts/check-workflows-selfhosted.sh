#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: fail if any workflow job could run on a
# GitHub-hosted runner, except the release workflow. Agent Smith's own CI runs
# on our self-hosted runners only (zero GitHub-hosted CI minutes). release.yml
# (that exact file name) runs every job on the literal `ubuntu-latest`, so a
# release never runs on a persistent runner that PR and branch jobs share.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), so
# quoted or escaped keys and flow mappings are seen as GitHub sees them.
# CI jobs may use Linux x64 in self-hosted-ci (optionally with one size)
# or the legacy agentsmith-ci selector. Ordinary test uses general-ci with
# linux. Ordinary policy and release-snapshot use general-ci, posix and linux,
# so none of them can land on the macOS runners that share general-ci.
# Release jobs use ubuntu-latest, and only in release.yml.
# The canary can also use quarantine labels or the dispatch label checked by
# check-workflows-outsiders.sh.
# GitHub matches labels case-insensitively. Only the three ordinary workflows
# may call the reviewed commit, with their matching lane and no secrets.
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
	# Convert only literal string labels. Check the length below so that
	# a selector containing a non-string value cannot pass after filtering.
	# shellcheck disable=SC2016  # yq variables and the Actions expression marker are literal
	if ! jobs=$(WORKFLOW_FILE="$workflow" "$yq" -r '
		(.jobs // {}) | to_entries | .[]
		| .value["runs-on"] as $selector
		| (if ($selector | type) == "!!map" then $selector.labels else $selector end) as $list
		| [$list | select(type == "!!seq") | .[] | select(type == "!!str") | downcase] as $labels
		| ($labels | length) as $count
		| (strenv(WORKFLOW_FILE) == "release.yml") as $release
		| (strenv(WORKFLOW_FILE) == "selfhosted-canary.yml") as $canary
		| ((strenv(WORKFLOW_FILE) == "ci.yml" or strenv(WORKFLOW_FILE) == "ordinary-ci.yml")
			and .key == "test") as $general_test
		| (strenv(WORKFLOW_FILE) == "ordinary-ci.yml"
			and (.key == "policy" or .key == "release-snapshot")) as $posix_job
		| (
			($list | type) == "!!seq" and ($list | length) == $count
			and (
				(($selector | type) == "!!seq" and (
					($canary and $count > 0 and ($labels | all_c(test("^quarantine-.+$") and (contains("${{") | not))))
					or ($canary and .key == "canary" and $count == 2
						and $labels[0] == "self-hosted" and $list[1] == "${{ inputs.runner_label }}")
					or (($release | not) and $count == 2
						and $labels[0] == "self-hosted" and $labels[1] == "agentsmith-ci")
				))
				or (($release | not) and ($selector | type) == "!!map"
					and ($selector | keys | length) == 2 and $selector.group == "self-hosted-ci"
					and (
						($general_test and $count == 2
							and ($labels | any_c(. == "general-ci"))
							and ($labels | any_c(. == "linux")))
						or ($posix_job and $count == 3
							and ($labels | any_c(. == "general-ci"))
							and ($labels | any_c(. == "posix"))
							and ($labels | any_c(. == "linux")))
						or ($labels[0] == "self-hosted"
							and ($labels | any_c(. == "linux"))
							and ($labels | any_c(. == "x64"))
							and ($count == 3 or ($count == 4 and ($labels | any_c(test("^size-[sml]$"))))))
					)
				))
		) as $valid_list
		| ((strenv(WORKFLOW_FILE) == "ci.yml" and .key == "test")
			or (strenv(WORKFLOW_FILE) == "policy.yml" and .key == "policy")
			or (strenv(WORKFLOW_FILE) == "release-check.yml" and .key == "release-snapshot")) as $ordinary_caller
		| .value as $job
		| ($ordinary_caller
			and ($job.uses == "agent-grid/agentsmith/.github/workflows/ordinary-ci.yml@5137c61f158475ef4e5c117dbefe2f387ee62709")
			and (($job | keys | length) == 3) and ($job | has("if"))
			and (($job.with | keys | length) == 1) and ($job.with.lane == .key)) as $valid_call
		| ($release and ($selector | type) == "!!str" and ($selector | downcase) == "ubuntu-latest") as $hosted_release
		| select((if (.value | has("uses")) then $valid_call else ($valid_list or $hosted_release) end) | not)
		| .key' "$f" 2>&1); then
		echo "$f: unable to check runs-on: $jobs" >&2
		bad=1
		continue
	fi
	for j in $jobs; do
		echo "$f: job $j must use an approved selector or the pinned ordinary workflow for this job" >&2
		bad=1
	done
done

if [ "$found" = 0 ]; then
	echo "check-workflows-selfhosted: no workflow files in $dir" >&2
	exit 2
fi
if [ "$bad" = 1 ]; then
	echo "check-workflows-selfhosted: every job must run on our self-hosted runners (no GitHub-hosted minutes); only release.yml runs on ubuntu-latest." >&2
	exit 1
fi
echo "check-workflows-selfhosted: ok"
