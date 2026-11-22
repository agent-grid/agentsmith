#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: fail if any workflow job could run on a
# GitHub-hosted runner. Agent Smith's own CI runs on our self-hosted runners
# only (zero GitHub-hosted minutes).
#
# Each workflow is parsed as YAML (yq, pinned by scripts/ci-tool.sh), so
# quoted or escaped keys and flow mappings are seen as GitHub sees them.
# Every job must have `runs-on` as a list whose first item is the literal
# "self-hosted", for example `runs-on: [self-hosted, agentsmith-ci]`, and no
# job may call a reusable workflow (`uses`), whose runner cannot be checked
# here. The agentsmith-release label (a dedicated release runner where no PR
# job ever runs) is allowed in release.yml only.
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
	# Jobs whose runs-on is not a list starting with "self-hosted", or that
	# call a reusable workflow.
	if ! jobs=$("$yq" -r '
		(.jobs // {}) | to_entries | .[]
		| select(
			(.value | has("uses"))
			or ((.value["runs-on"] | type) != "!!seq")
			or (.value["runs-on"][0] != "self-hosted")
		)
		| .key' "$f" 2>&1); then
		echo "$f: not valid YAML: $jobs" >&2
		bad=1
		continue
	fi
	for j in $jobs; do
		echo "$f: job $j must use runs-on: [self-hosted, ...] and no reusable workflow" >&2
		bad=1
	done
	case "$(basename "$f")" in
	release.yml | release.yaml) ;;
	*)
		rel=$("$yq" -r '
			(.jobs // {}) | to_entries | .[]
			| select((.value["runs-on"] | type) == "!!seq")
			| select(.value["runs-on"] | any_c(. == "agentsmith-release"))
			| .key' "$f")
		for j in $rel; do
			echo "$f: job $j uses the agentsmith-release runner, which is for release.yml only" >&2
			bad=1
		done
		;;
	esac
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
