#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: fail if any workflow job could run on a
# GitHub-hosted runner. Agent Smith's own CI runs on our self-hosted runners
# only (zero GitHub-hosted minutes).
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), so
# quoted or escaped keys and flow mappings are seen as GitHub sees them.
# CI jobs must use the Linux x64 pool (optionally with one size) or the
# legacy agentsmith-ci selector. Release jobs use dedicated release labels.
# The canary can also use quarantine labels or the fixed pool choice below.
# GitHub matches labels case-insensitively. Reusable workflows are refused
# because their runner cannot be checked here.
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
canary_selector=$(cat <<'EOF'
${{ fromJSON(inputs.pool == 'linux-x64' && '["self-hosted","linux","x64"]' || '["self-hosted","agentsmith-ci"]') }}
EOF
)
# Every file GitHub could load as a workflow, dotfiles included.
for f in "$dir"/*.yml "$dir"/*.yaml "$dir"/.*.yml "$dir"/.*.yaml; do
	[ -f "$f" ] || continue
	found=1
	workflow=${f##*/}
	# Convert only literal string labels. Check the length below so that
	# a selector containing a non-string value cannot pass after filtering.
	# shellcheck disable=SC2016  # yq variables and the Actions expression marker are literal
	if ! jobs=$(WORKFLOW_FILE="$workflow" CANARY_SELECTOR="$canary_selector" "$yq" -r '
		(.jobs // {}) | to_entries | .[]
		| .value["runs-on"] as $selector
		| [$selector | select(type == "!!seq") | .[] | select(type == "!!str") | downcase] as $labels
		| ($labels | length) as $count
		| (strenv(WORKFLOW_FILE) == "release.yml") as $release
		| (strenv(WORKFLOW_FILE) == "selfhosted-canary.yml") as $canary
		| (
			($selector | type) == "!!seq" and ($selector | length) == $count
			and (
				($release and (
					($count == 2 and $labels[0] == "self-hosted" and $labels[1] == "agentsmith-release")
					or ($count == 1 and ($labels | any_c(test("^(agentsmith-release|release-[a-z0-9]+-[a-z0-9]+)$"))))
				))
				or ($canary and $count > 0 and ($labels | all_c(test("^quarantine-.+$") and (contains("${{") | not))))
				or (($release | not) and (
					($count == 2 and $labels[0] == "self-hosted" and $labels[1] == "agentsmith-ci")
					or (
						$labels[0] == "self-hosted"
						and ($labels | any_c(. == "linux"))
						and ($labels | any_c(. == "x64"))
						and ($count == 3 or ($count == 4 and ($labels | any_c(test("^size-[sml]$")))))
					)
				))
			)
		) as $valid_list
		| ($canary and .key == "canary" and $selector == strenv(CANARY_SELECTOR)) as $fixed_choice
		| select((.value | has("uses")) or (($valid_list or $fixed_choice) | not))
		| .key' "$f" 2>&1); then
		echo "$f: unable to check runs-on: $jobs" >&2
		bad=1
		continue
	fi
	for j in $jobs; do
		echo "$f: job $j must use an approved runs-on selector and no reusable workflow" >&2
		bad=1
	done
done

if [ "$found" = 0 ]; then
	echo "check-workflows-selfhosted: no workflow files in $dir" >&2
	exit 2
fi
if [ "$bad" = 1 ]; then
	echo "check-workflows-selfhosted: every job must run on our self-hosted runners (no GitHub-hosted minutes)." >&2
	exit 1
fi
echo "check-workflows-selfhosted: ok"
