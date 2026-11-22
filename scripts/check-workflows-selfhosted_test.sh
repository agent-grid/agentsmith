#!/bin/sh
# Tests for check-workflows-selfhosted.sh. Run: sh scripts/check-workflows-selfhosted_test.sh
# shellcheck disable=SC2016  # the fixtures are literal workflow text
set -eu

here=$(cd "$(dirname "$0")" && pwd)
check="$here/check-workflows-selfhosted.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fail=0
# Fetch the pinned yq once for all cases.
if [ -z "${YQ:-}" ]; then
	sh "$here/ci-tool.sh" yq "$tmp/bin" >/dev/null
	YQ="$tmp/bin/yq"
fi
export YQ

expect() { # expect ok|fail NAME YAML [FILE]
	want=$1 name=$2
	d="$tmp/$name"
	mkdir -p "$d"
	printf '%s\n' "$3" >"$d/${4:-w.yml}"
	if sh "$check" "$d" >/dev/null 2>&1; then got=ok; else got=fail; fi
	if [ "$got" != "$want" ]; then
		echo "FAIL $name: want $want, got $got"
		fail=1
	else
		echo "ok   $name"
	fi
}

expect ok selfhosted 'jobs:
  a:
    runs-on: [self-hosted, agentsmith-ci]'
expect ok selfhosted-input 'jobs:
  a:
    runs-on: [self-hosted, "${{ inputs.runner_label }}"]   # unique label'
expect ok comment-mention '# runs-on: ubuntu-latest is not allowed
jobs:
  a:
    runs-on: [self-hosted, agentsmith-ci]'
expect fail ubuntu 'jobs:
  a:
    runs-on: ubuntu-latest'
expect fail ubuntu-list 'jobs:
  a:
    runs-on: [ubuntu-latest]'
expect fail selfhosted-not-first 'jobs:
  a:
    runs-on: [agentsmith-ci, self-hosted]'
expect fail expression 'jobs:
  a:
    runs-on: ${{ matrix.os }}'
expect ok block-list 'jobs:
  a:
    runs-on:
      - self-hosted
      - agentsmith-ci'
expect fail group 'jobs:
  a:
    runs-on:
      group: larger'
expect fail macos 'jobs:
  a:
    runs-on: macos-latest'
expect fail mixed-second-job 'jobs:
  a:
    runs-on: [self-hosted, agentsmith-ci]
  b:
    runs-on: ubuntu-latest'
expect ok release-runner-in-release 'jobs:
  a:
    runs-on: [self-hosted, agentsmith-release]' release.yml
expect fail release-runner-elsewhere 'jobs:
  a:
    runs-on: [self-hosted, agentsmith-release]'
expect fail reusable 'jobs:
  a:
    uses: ./.github/workflows/other.yml'

# Valid YAML forms that a line-based check would miss (review of #155).
expect fail quoted-key 'jobs:
  a:
    "runs-on": ubuntu-latest'
expect fail single-quoted-key "jobs:
  a:
    'runs-on': ubuntu-latest"
expect fail space-before-colon 'jobs:
  a:
    runs-on : ubuntu-latest'
expect fail flow-job 'jobs:
  a: {runs-on: ubuntu-latest, steps: [{run: true}]}'
expect fail flow-jobs 'jobs: {a: {runs-on: ubuntu-latest}}'
expect fail explicit-key 'jobs:
  a:
    ? runs-on
    : ubuntu-latest'
expect fail escaped-key 'jobs:
  a:
    "runs\u002Don": ubuntu-latest'
expect fail quoted-uses 'jobs:
  a:
    "uses": ./.github/workflows/other.yml'
expect fail uppercase 'jobs:
  a:
    runs-on: [Self-Hosted, agentsmith-ci]'
expect fail missing-runs-on 'jobs:
  a:
    steps: [{run: true}]'
expect fail not-yaml 'jobs: [unclosed'
expect fail dotfile 'jobs:
  a:
    runs-on: ubuntu-latest' .hidden.yml
expect fail dotfile-yaml 'jobs:
  a:
    runs-on: ubuntu-latest' .hidden.yaml

# The repo's own workflows must pass.
if sh "$check" "$here/../.github/workflows" >/dev/null 2>&1; then
	echo "ok   repo-workflows"
else
	echo "FAIL repo-workflows"
	sh "$check" "$here/../.github/workflows" || true
	fail=1
fi

[ "$fail" = 0 ] && echo "all passed"
exit "$fail"
