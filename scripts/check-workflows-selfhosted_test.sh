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
expect fail selfhosted-input 'jobs:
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
# release.yml, and only that file name, runs on GitHub-hosted ubuntu-latest.
expect ok release-hosted 'jobs:
  a:
    runs-on: ubuntu-latest' release.yml
expect ok release-hosted-case 'jobs:
  a:
    runs-on: Ubuntu-Latest' release.yml
expect fail release-hosted-list 'jobs:
  a:
    runs-on: [ubuntu-latest]' release.yml
expect fail release-hosted-other-image 'jobs:
  a:
    runs-on: ubuntu-24.04' release.yml
expect fail release-hosted-macos 'jobs:
  a:
    runs-on: macos-latest' release.yml
expect fail release-hosted-expression 'jobs:
  a:
    runs-on: ${{ inputs.os }}' release.yml
for other in ci.yml policy.yml release-check.yml ordinary-ci.yml selfhosted-canary.yml w.yml; do
	expect fail "hosted-in-$other" 'jobs:
  a:
    runs-on: ubuntu-latest' "$other"
done
for renamed in release.yaml Release.yml release-v2.yml my-release.yml .release.yml; do
	expect fail "hosted-renamed-$renamed" 'jobs:
  a:
    runs-on: ubuntu-latest' "$renamed"
done
expect fail release-runner-in-release 'jobs:
  a:
    runs-on: [self-hosted, agentsmith-release]' release.yml
expect fail release-runner-elsewhere 'jobs:
  a:
    runs-on: [self-hosted, agentsmith-release]'
expect fail reusable 'jobs:
  a:
    uses: ./.github/workflows/other.yml'

ordinary_call() {
	printf 'jobs:\n  %s:\n    if: guarded\n    uses: %s\n    with:\n      lane: %s\n' "$1" "$2" "$3"
}
ordinary_pin=agent-grid/agentsmith/.github/workflows/ordinary-ci.yml@5137c61f158475ef4e5c117dbefe2f387ee62709
expect ok pinned-test "$(ordinary_call test "$ordinary_pin" test)" ci.yml
expect ok pinned-policy "$(ordinary_call policy "$ordinary_pin" policy)" policy.yml
expect ok pinned-snapshot "$(ordinary_call release-snapshot "$ordinary_pin" release-snapshot)" release-check.yml
expect fail pinned-wrong-lane "$(ordinary_call test "$ordinary_pin" policy)" ci.yml
expect fail pinned-wrong-file "$(ordinary_call test "$ordinary_pin" test)" release.yml
expect fail pinned-wrong-job "$(ordinary_call other "$ordinary_pin" other)" ci.yml
expect fail pinned-floating "$(ordinary_call test "${ordinary_pin%@*}@main" test)" ci.yml
expect fail pinned-previous "$(ordinary_call policy "${ordinary_pin%@*}@c5536a5a71de0cbd2313c3e622792ea0b6635027" policy)" policy.yml
expect fail pinned-posix-callee "$(ordinary_call test "${ordinary_pin%@*}@41ebfc1f512929c9ad0306c02590e8df1a8608a2" test)" ci.yml
expect fail pinned-secrets "$(ordinary_call test "$ordinary_pin" test)
    secrets: inherit" ci.yml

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
expect ok uppercase 'jobs:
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

expect_selector() { # expect_selector ok|fail NAME SELECTOR [FILE]
	expect "$1" "$2" "jobs:
  canary:
    runs-on: $3" "${4:-w.yml}"
}

expect_pool() { # expect_pool ok|fail NAME LABELS [FILE]
	expect_selector "$1" "$2" "{group: self-hosted-ci, labels: $3}" "${4:-w.yml}"
}

general_selector='{group: self-hosted-ci, labels: [general-ci, linux]}'
expect ok general-test "jobs: {test: {runs-on: $general_selector}}" ci.yml
expect ok general-callee-test "jobs: {test: {runs-on: $general_selector}}" ordinary-ci.yml
expect ok general-label-case-order 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [Linux, GENERAL-CI]}' ordinary-ci.yml
expect fail general-other-job "jobs: {policy: {runs-on: $general_selector}}" ordinary-ci.yml
expect fail general-release "jobs: {test: {runs-on: $general_selector}}" release.yml
expect fail general-without-linux 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [general-ci]}' ordinary-ci.yml
expect fail general-without-linux-caller 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [general-ci]}' ci.yml
expect fail general-posix-not-linux 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [general-ci, posix]}' ordinary-ci.yml
expect fail general-linux-only 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [linux]}' ordinary-ci.yml
expect fail general-duplicate-linux 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [linux, linux]}' ordinary-ci.yml
expect fail general-extra-capability 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [general-ci, posix, linux]}' ci.yml
expect fail general-missing-group 'jobs:
  test:
    runs-on: [general-ci, linux]' ci.yml

posix_selector='{group: self-hosted-ci, labels: [general-ci, posix, linux]}'
expect ok posix-policy "jobs: {policy: {runs-on: $posix_selector}}" ordinary-ci.yml
expect ok posix-snapshot "jobs: {release-snapshot: {runs-on: $posix_selector}}" ordinary-ci.yml
expect ok posix-label-case-order 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [LINUX, POSIX, General-CI]}' ordinary-ci.yml
expect fail posix-test "jobs: {test: {runs-on: $posix_selector}}" ordinary-ci.yml
expect fail posix-other-file "jobs: {policy: {runs-on: $posix_selector}}" policy.yml
expect fail posix-release "jobs: {release-snapshot: {runs-on: $posix_selector}}" release.yml
expect fail posix-without-linux 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [general-ci, posix]}' ordinary-ci.yml
expect fail posix-snapshot-without-linux 'jobs:
  release-snapshot:
    runs-on: {group: self-hosted-ci, labels: [general-ci, posix]}' ordinary-ci.yml
expect fail posix-missing-general 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [posix, linux]}' ordinary-ci.yml
expect fail posix-missing-posix 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [general-ci, linux]}' ordinary-ci.yml
expect fail posix-duplicate-label 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [general-ci, linux, linux]}' ordinary-ci.yml
expect fail posix-extra-label 'jobs:
  release-snapshot:
    runs-on: {group: self-hosted-ci, labels: [general-ci, posix, linux, windows]}' ordinary-ci.yml

expect_pool ok pool '[self-hosted, linux, x64]'
expect_selector fail old-group-name '{group: self-hosted-fleet, labels: [self-hosted, linux, x64]}'
expect_pool ok pool-size-s '[SeLf-HoStEd, Linux, X64, SIZE-S]'
expect_pool ok pool-size-m '[self-hosted, linux, x64, size-m]'
expect_pool ok pool-size-l '[self-hosted, linux, x64, size-l]'
expect_pool fail two-sizes '[self-hosted, linux, x64, size-s, size-m]'
expect_pool fail duplicate-size '[self-hosted, linux, x64, size-s, SIZE-S]'
expect_pool fail unknown-size '[self-hosted, linux, x64, size-xl]'
expect_pool fail extra-label '[self-hosted, linux, x64, build-1]'
expect_pool fail wrong-arch '[self-hosted, linux, arm64]'
expect_pool fail wrong-os '[self-hosted, macos, x64]'
expect_pool fail missing-arch '[self-hosted, linux, size-s]'
expect_pool fail pool-selfhosted-not-first '[linux, self-hosted, x64]'
expect_pool fail pool-mixed-with-legacy '[self-hosted, linux, x64, agentsmith-ci]'
expect_pool fail non-string-label '[self-hosted, linux, x64, 42]'
expect_pool fail joined-label '["self-hosted, linux, x64"]'
expect_pool fail scalar-label linux
expect_pool fail pool-only-legacy '[self-hosted, agentsmith-ci]'
expect_pool fail pool-mixed-with-release '[self-hosted, linux, x64, agentsmith-release]'
expect_pool fail pool-in-release '[self-hosted, linux, x64]' release.yml
expect_selector fail bare-pool '[self-hosted, linux, x64]'
expect_selector fail group-without-labels '{group: self-hosted-ci}'
expect_selector fail labels-without-group '{labels: [self-hosted, linux, x64]}'
expect_selector fail wrong-group '{group: another-group, labels: [self-hosted, linux, x64]}'
expect_selector fail dynamic-group '{group: "${{ inputs.group }}", labels: [self-hosted, linux, x64]}'
expect_selector fail extra-group-key '{group: self-hosted-ci, labels: [self-hosted, linux, x64], extra: true}'

expect_selector fail release-legacy-case '[Self-Hosted, AgentSmith-Release]' release.yml
expect_selector fail release-single '[agentsmith-release]' release.yml
expect_selector fail release-platform '[Release-Linux-X64]' release.yml
expect_selector fail release-platform-elsewhere '[Release-Linux-X64]' release-check.yml
expect_selector fail release-platform-alternate-file '[release-linux-x64]' release.yaml
expect_selector fail release-in-pool '[self-hosted, linux, x64, agentsmith-release]' release.yml
expect_selector fail legacy-in-release '[self-hosted, agentsmith-ci]' release.yml

expect_selector ok quarantine '[Quarantine-Build-1]' selfhosted-canary.yml
expect_selector fail quarantine-elsewhere '[quarantine-build-1]'
expect_selector fail quarantine-mixed '[self-hosted, linux, x64, quarantine-build-1]' selfhosted-canary.yml
expect_selector fail quarantine-empty-name '[quarantine-]' selfhosted-canary.yml
expect_selector fail quarantine-input '["quarantine-${{ inputs.runner_label }}"]' selfhosted-canary.yml

targeted_selector='[Self-Hosted, "${{ inputs.runner_label }}"]'
expect_selector ok canary-targeted "$targeted_selector" selfhosted-canary.yml
expect_selector fail canary-targeted-elsewhere "$targeted_selector"
expect fail canary-targeted-other-job "jobs:
  other:
    runs-on: $targeted_selector" selfhosted-canary.yml
expect_selector fail canary-targeted-extra '[self-hosted, "${{ inputs.runner_label }}", linux]' selfhosted-canary.yml
expect_selector fail canary-free-text '${{ fromJSON(inputs.pool) }}' selfhosted-canary.yml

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
