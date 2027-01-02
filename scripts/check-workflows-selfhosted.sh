#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: enforce the runner allowlist. Every job
# in every workflow runs on our own runners; no file may name a GitHub-hosted
# one, in any form. Only the exact selectors below pass.
#
# release.yml (that exact file name) uses the agentsmith-release group and no
# other file may: its test job the agentsmith-release-build label, its release
# job agentsmith-release-publish, its sign job a label for that
# one run. Each job
# there gets a new VM of its own (scripts/release-vm). The file must start by
# hand only, and only its release and sign jobs may hold more than read access.
# Only the sign job may name the environment release-signing, which has the
# release key. pages.yml's deploy job has the only other environment.
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), so
# quoted or escaped keys and flow mappings are seen as GitHub sees them.
# All ordinary jobs use the shared runners: group self-hosted-ci with exactly
# the labels general-ci and linux. Only the jobs named below may. Every job names
# its labels: a group alone could land on any runner in it, of another platform
# or purpose. Labels match case-insensitively. No job may ask for stop-hold: a
# runner has it only while its machine is held before a stop (SPEC.md §3.10).
# Reusable workflow calls (jobs with `uses:`) are refused because they route
# through selectors in the called workflow.
#
# The manual Linux fleet benchmark and the deploy build share that
# selector. deploy-build.yml must run on pushes to main only: a deploy takes its
# files, so no other event may produce them.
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
		deploy-build.yml)
			if ! events=$("$yq" -o=json -I=0 '.on' "$f" 2>/dev/null) ||
				[ "$events" != '{"push":{"branches":["main"]}}' ]; then
				echo "$f: the deploy build must run on pushes to main only" >&2
				bad=1
			fi
			;;
		release.yml)
			if ! events=$("$yq" -o=json -I=0 '.on | (select(tag == "!!map") | keys) // .' "$f" 2>/dev/null) ||
				{ [ "$events" != '["workflow_dispatch"]' ] && [ "$events" != '"workflow_dispatch"' ]; }; then
				echo "$f: releases must run on workflow_dispatch only" >&2
				bad=1
			fi
			if ! access=$("$yq" -o=json -I=0 '[.permissions, .jobs.test.permissions, .jobs.release.permissions // {"contents": "write"}, .jobs.sign.permissions // {"contents": "write"}]' "$f" 2>/dev/null) ||
				[ "$access" != '[{"contents":"read"},null,{"contents":"write"},{"contents":"write"}]' ]; then
				echo "$f: only the release and sign jobs may have write access, and only to contents" >&2
				bad=1
			fi
			# The job with the release key keeps to the commit of main that it was
			# started from. So this is a list of what it may have: no other
			# action or input of one, no shell or container of its own, and no
			# command that fetches. The released commit may reach it in
			# variables only.
			# shellcheck disable=SC2016  # the expression marker is literal
			if ! moved=$("$yq" -o=json -I=0 'explode(.) | [
				(keys | .[] | select(. == "defaults" or . == "env")),
				(.jobs | select(has("sign")) | .sign | keys | .[] | select(test("^(if|runs-on|timeout-minutes|environment|permissions|steps)$") | not)),
				(.jobs.sign.steps[] | keys | .[] | select(test("^(name|env|uses|with|run)$") | not)),
				(.jobs.sign.steps[] | select(has("uses")) | .uses | select(test("^actions/(checkout|setup-go)@") | not)),
				(.jobs.sign.steps[] | select(has("with")) | .with | keys | .[] | select(test("^(fetch-depth|persist-credentials|clean|go-version-file|cache)$") | not)),
				(.jobs.sign.steps[] | select(has("run")) | .run | select(test("(^|[^a-z])(git|gh|curl|wget|tar)([^a-z]|$)|\$\{\{")))]' "$f" 2>&1) ||
				[ "$moved" != '[]' ]; then
				echo "$f: the sign job must run only the code of main that it was started from" >&2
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
			or .key == "race-server-fourth" or .key == "race-server-fifth" or .key == "race-server-sixth"
			or .key == "race-server-seventh" or .key == "race-server-eighth"
			or .key == "policy"
			or .key == "test" or .key == "ui"))
			or ($file == "bench-self-hosted.yml" and .key == "benchmark")
			or ($file == "deploy-build.yml" and .key == "build")
			or ($file == "pages.yml" and (.key == "build" or .key == "deploy"))) as $linux
		| (($selector | type) == "!!map" and ($selector | keys | length) == 2
			and $selector.group == "self-hosted-ci" and ($list | type) == "!!seq"
			and ($list | length) == 2 and $count == 2
			and $linux and $labels[0] == "general-ci" and $labels[1] == "linux") as $shared
		| (($selector | type) == "!!map" and ($selector | keys | length) == 2
			and $selector.group == "agentsmith-release" and ($list | type) == "!!seq"
			and ($list | length) == 1 and $count == 1 and $file == "release.yml"
			and ((.key == "test" and $labels[0] == "agentsmith-release-build")
				or (.key == "release" and $labels[0] == "agentsmith-release-publish")
				or (.key == "sign" and $labels[0] == "agentsmith-release-sign-${{ inputs.sign_runner }}"))) as $publisher
		| select(((.value | has("uses") | not) and ($shared or $publisher)) | not)
		| .key' "$f" 2>&1); then
		echo "$f: unable to check runs-on: $jobs" >&2
		bad=1
		continue
	fi
	# Any other environment, one from an expression included, could be the one
	# with the key.
	# shellcheck disable=SC2016  # yq variables are literal
	if ! keyed=$(WORKFLOW_FILE="$workflow" "$yq" -r '
		strenv(WORKFLOW_FILE) as $file
		| (.jobs // {}) | to_entries | .[]
		| (.value.environment // "") as $environment
		| ((($environment | type) == "!!str" and $environment == "")
			or ($file == "release.yml" and .key == "sign" and ($environment | type) == "!!str" and $environment == "release-signing")
			or ($file == "pages.yml" and .key == "deploy" and ($environment | type) == "!!map" and $environment.name == "github-pages")) as $known
		| select($known | not)
		| .key' "$f" 2>&1); then
		echo "$f: unable to check environments: $keyed" >&2
		bad=1
		continue
	fi
	for j in $keyed; do
		echo "$f: job $j must not use this environment" >&2
		bad=1
	done
	if ! named=$(WORKFLOW_FILE="$workflow" "$yq" -o=json '
		del(select(strenv(WORKFLOW_FILE) == "release.yml") | .jobs.sign)' "$f" 2>&1) ||
		printf '%s\n' "$named" | grep -qi RELEASE_SIGNING_KEY; then
		echo "$f: only the sign job of release.yml may name the release key" >&2
		bad=1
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
	echo "check-workflows-selfhosted: every job must run on our self-hosted runners; no workflow may use a GitHub-hosted runner, and the agentsmith-release group is for release.yml only." >&2
	exit 1
fi
echo "check-workflows-selfhosted: ok"
