#!/bin/sh
# check-workflows-selfhosted.sh [DIR]: fail if any workflow job could run on a
# GitHub-hosted runner. Agent Smith's own CI runs on our self-hosted runners
# only (zero GitHub-hosted minutes). Every `runs-on:` must be a one-line flow
# list whose first label is `self-hosted`, for example
#   runs-on: [self-hosted, agentsmith-ci]
# Anything else (ubuntu-latest, macos-*, a bare expression, a block list, a
# group, a matrix value) is refused, as is a job that calls a reusable
# workflow, since its runs-on cannot be checked here.
set -eu

dir=${1:-.github/workflows}
bad=0
found=0

for f in "$dir"/*.yml "$dir"/*.yaml; do
	[ -e "$f" ] || continue
	found=1
	# shellcheck disable=SC2016
	out=$(awk -v file="$f" '
		/^[[:space:]]*#/ { next }
		/^[[:space:]]+runs-on:/ {
			v = $0
			sub(/^[[:space:]]+runs-on:[[:space:]]*/, "", v)
			sub(/[[:space:]]+#.*$/, "", v)
			if (v !~ /^\[[[:space:]]*self-hosted[[:space:]]*(,[^]]*)?\][[:space:]]*$/) {
				printf "%s:%d: runs-on must be [self-hosted, ...]: %s\n", file, NR, $0
			}
			next
		}
		/^[[:space:]]+uses:[[:space:]]*[^[:space:]]*\.github\/workflows\// {
			printf "%s:%d: reusable workflow calls are not allowed: %s\n", file, NR, $0
		}
	' "$f")
	if [ -n "$out" ]; then
		echo "$out" >&2
		bad=1
	fi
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
