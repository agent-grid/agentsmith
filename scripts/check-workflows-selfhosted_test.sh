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
# This line has no release.yml: no runner is accepted for it, hosted or ours.
expect fail release-hosted 'jobs:
  a:
    runs-on: ubuntu-latest' release.yml
expect fail release-hosted-case 'jobs:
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
# Nor a pages.yml: the docs site is built from main.
expect fail pages-hosted 'jobs:
  build:
    runs-on: ubuntu-latest
  deploy:
    runs-on: ubuntu-latest' pages.yml
expect fail pages-hosted-list 'jobs:
  a:
    runs-on: [ubuntu-latest]' pages.yml
expect fail pages-hosted-other-image 'jobs:
  a:
    runs-on: ubuntu-24.04' pages.yml
expect fail pages-hosted-macos 'jobs:
  a:
    runs-on: macos-latest' pages.yml
# The deploy job holds the Pages token: pages.yml may not use our persistent runners.
expect fail pages-selfhosted 'jobs:
  deploy:
    runs-on: [self-hosted, agentsmith-ci]' pages.yml
expect fail pages-selfhosted-group 'jobs:
  deploy:
    runs-on: {group: self-hosted-ci, labels: [self-hosted, linux, x64]}' pages.yml
expect fail release-selfhosted-group 'jobs:
  a:
    runs-on: {group: self-hosted-ci, labels: [self-hosted, linux, x64]}' release.yml
expect fail pages-reusable 'jobs:
  a:
    uses: ./.github/workflows/other.yml' pages.yml
for renamed in pages.yaml Pages.yml pages-v2.yml docs-pages.yml .pages.yml; do
	expect fail "hosted-renamed-$renamed" 'jobs:
  a:
    runs-on: ubuntu-latest' "$renamed"
done
for other in ci.yml selfhosted-canary.yml w.yml; do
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
# A reusable workflow call runs on whatever runner the called workflow picks,
# so a job with `uses:` is refused in every workflow, guarded or not, local or
# pinned to a full commit SHA, the release workflow included.
for file in w.yml ci.yml release.yml; do
	expect fail "reusable-local-in-$file" 'jobs:
  a:
    uses: ./.github/workflows/other.yml' "$file"
	expect fail "reusable-pinned-in-$file" 'jobs:
  test:
    if: guarded
    uses: acme/web/.github/workflows/ci.yml@0123456789abcdef0123456789abcdef01234567
    with:
      lane: test' "$file"
done
# The removed caller form: each job of ci.yml called the reviewed commit of
# ordinary-ci.yml with its lane. It is refused now, even at that old pin.
old_callee=agent-grid/agentsmith/.github/workflows/ordinary-ci.yml@5137c61f158475ef4e5c117dbefe2f387ee62709
for lane in test policy release-snapshot; do
	expect fail "old-pinned-callee-$lane" "jobs:
  $lane:
    if: guarded
    uses: $old_callee
    with:
      lane: $lane" ci.yml
done
expect fail reusable-with-runs-on 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [agentsmith-linux, linux]}
    uses: ./.github/workflows/other.yml' ci.yml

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
  a:
    runs-on: $3" "${4:-w.yml}"
}

expect_pool() { # expect_pool ok|fail NAME LABELS [FILE]
	expect_selector "$1" "$2" "{group: self-hosted-ci, labels: $3}" "${4:-w.yml}"
}

general_selector='{group: self-hosted-ci, labels: [agentsmith-linux, linux]}'
posix_selector='{group: self-hosted-ci, labels: [agentsmith-linux, posix, linux]}'
# ci.yml: Go lanes and test on agentsmith-linux + linux, policy and release-snapshot on
# agentsmith-linux + posix + linux. Exactly those labels, any order or case.
expect ok ci-jobs "jobs:
  go-checks: {runs-on: $general_selector}
  race-server-first: {runs-on: $general_selector}
  race-server-rest: {runs-on: $general_selector}
  test: {runs-on: $general_selector}
  policy: {runs-on: $posix_selector}
  release-snapshot: {runs-on: $posix_selector}" ci.yml
# ci.yml on the present runners: group agentsmith-ci with exactly one label,
# agentsmith-linux, or agentsmith-light for the test gate only. Nowhere else.
now_selector='{group: agentsmith-ci, labels: [agentsmith-linux]}'
light_selector='{group: agentsmith-ci, labels: [agentsmith-light]}'
expect ok ci-jobs-now "jobs:
  go-checks: {runs-on: $now_selector}
  race-server-first: {runs-on: $now_selector}
  race-server-rest: {runs-on: $now_selector}
  test: {runs-on: $light_selector}
  policy: {runs-on: $now_selector}
  release-snapshot: {runs-on: $now_selector}" ci.yml
expect ok now-test-linux "jobs: {test: {runs-on: $now_selector}}" ci.yml
for job in go-checks race-server-first race-server-rest policy release-snapshot; do
	expect fail "now-light-$job" "jobs: {$job: {runs-on: $light_selector}}" ci.yml
	expect fail "now-two-labels-$job" "jobs: {$job: {runs-on: {group: agentsmith-ci, labels: [agentsmith-linux, linux]}}}" ci.yml
	expect fail "now-list-$job" "jobs: {$job: {runs-on: [agentsmith-linux]}}" ci.yml
done
expect fail now-other-job "jobs: {a: {runs-on: $now_selector}}" ci.yml
expect fail now-other-file "jobs: {test: {runs-on: $now_selector}}" w.yml
expect fail now-hosted-label "jobs: {test: {runs-on: {group: agentsmith-ci, labels: [ubuntu-latest]}}}" ci.yml
expect fail now-extra-key "jobs: {test: {runs-on: {group: agentsmith-ci, labels: [agentsmith-linux], extra: true}}}" ci.yml
for job in go-checks race-server-first race-server-rest test; do
	expect ok "general-$job" "jobs: {$job: {runs-on: $general_selector}}" ci.yml
	expect fail "other-file-$job" "jobs: {$job: {runs-on: $general_selector}}" ci.yaml
	expect fail "posix-$job" "jobs: {$job: {runs-on: $posix_selector}}" ci.yml
	expect fail "missing-linux-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [agentsmith-linux]}}}" ci.yml
done
expect fail general-other-shard "jobs: {race-server-extra: {runs-on: $general_selector}}" ci.yml
expect ok general-label-case-order 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [Linux, AGENTSMITH-LINUX]}' ci.yml
expect fail general-other-job "jobs: {build: {runs-on: $general_selector}}" ci.yml
expect fail general-policy-job "jobs: {policy: {runs-on: $general_selector}}" ci.yml
expect fail general-other-file "jobs: {test: {runs-on: $general_selector}}" w.yml
expect fail general-release "jobs: {test: {runs-on: $general_selector}}" release.yml
expect fail general-without-linux 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [agentsmith-linux]}' ci.yml
expect fail general-posix-not-linux 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [agentsmith-linux, posix]}' ci.yml
expect fail general-linux-only 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [linux]}' ci.yml
expect fail general-duplicate-linux 'jobs:
  test:
    runs-on: {group: self-hosted-ci, labels: [linux, linux]}' ci.yml
expect fail general-extra-capability "jobs: {test: {runs-on: $posix_selector}}" ci.yml
expect fail general-missing-group 'jobs:
  test:
    runs-on: [agentsmith-linux, linux]' ci.yml
expect fail general-wrong-group 'jobs:
  test:
    runs-on: {group: another-group, labels: [agentsmith-linux, linux]}' ci.yml

expect ok posix-policy "jobs: {policy: {runs-on: $posix_selector}}" ci.yml
expect ok posix-snapshot "jobs: {release-snapshot: {runs-on: $posix_selector}}" ci.yml
expect ok posix-label-case-order 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [LINUX, POSIX, AgentSmith-Linux]}' ci.yml
expect fail posix-other-job "jobs: {build: {runs-on: $posix_selector}}" ci.yml
expect fail posix-other-file "jobs: {policy: {runs-on: $posix_selector}}" w.yml
expect fail posix-release "jobs: {release-snapshot: {runs-on: $posix_selector}}" release.yml
expect fail posix-without-linux 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [agentsmith-linux, posix]}' ci.yml
expect fail posix-snapshot-without-linux 'jobs:
  release-snapshot:
    runs-on: {group: self-hosted-ci, labels: [agentsmith-linux, posix]}' ci.yml
expect fail posix-missing-general 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [posix, linux]}' ci.yml
expect fail posix-missing-posix 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [agentsmith-linux, linux]}' ci.yml
expect fail posix-duplicate-label 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [agentsmith-linux, linux, linux]}' ci.yml
expect fail posix-extra-label 'jobs:
  release-snapshot:
    runs-on: {group: self-hosted-ci, labels: [agentsmith-linux, posix, linux, windows]}' ci.yml

# The six ordinary jobs cannot fall back to the shared or legacy pools.
for job in go-checks race-server-first race-server-rest test policy release-snapshot; do
	expect fail "old-general-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [general-ci, linux]}}}" ci.yml
	expect fail "old-posix-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [general-ci, posix, linux]}}}" ci.yml
	expect fail "legacy-$job" "jobs: {$job: {runs-on: [self-hosted, agentsmith-ci]}}" ci.yml
	expect fail "shared-pool-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [self-hosted, linux, x64]}}}" ci.yml
done

# The removed workflow files get no exemption: their old jobs and selectors
# fail there like in any other file.
for removed in ordinary-ci.yml policy.yml; do
	expect fail "removed-$removed-policy" "jobs: {policy: {runs-on: $posix_selector}}" "$removed"
	expect fail "removed-$removed-test" "jobs: {test: {runs-on: $general_selector}}" "$removed"
done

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
expect_selector fail release-platform-elsewhere '[Release-Linux-X64]' w.yml
expect_selector fail release-platform-alternate-file '[release-linux-x64]' release.yaml
expect_selector fail release-in-pool '[self-hosted, linux, x64, agentsmith-release]' release.yml
expect_selector fail legacy-in-release '[self-hosted, agentsmith-ci]' release.yml

# The self-hosted canary was removed: quarantine and dispatch-input selectors
# are refused everywhere, a file named selfhosted-canary.yml included.
targeted_selector='[Self-Hosted, "${{ inputs.runner_label }}"]'
for file in selfhosted-canary.yml w.yml; do
	expect_selector fail "quarantine-in-$file" '[Quarantine-Build-1]' "$file"
	expect_selector fail "dispatch-label-in-$file" "$targeted_selector" "$file"
done

# Benchmark workflows: no hosted or third-party runner, under any file name.
expect fail bench-hosted 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-github-hosted.yml
expect fail bench-hosted-blacksmith 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-2vcpu-ubuntu-2404}}' bench-github-hosted.yml
expect fail bench-hosted-list 'on: workflow_dispatch
jobs: {a: {runs-on: [ubuntu-latest]}}' bench-github-hosted.yml
expect fail bench-hosted-uses 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest, uses: ./x.yml}}' bench-github-hosted.yml
expect fail bench-blacksmith-2 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-2vcpu-ubuntu-2404}}' bench-blacksmith-2vcpu.yml
expect fail bench-blacksmith-2-wrong-size 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-4vcpu-ubuntu-2404}}' bench-blacksmith-2vcpu.yml
expect fail bench-blacksmith-2-ubuntu 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-blacksmith-2vcpu.yml
expect fail bench-blacksmith-4 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-4vcpu-ubuntu-2404}}' bench-blacksmith-4vcpu.yml
expect fail bench-blacksmith-elsewhere 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-4vcpu-ubuntu-2404}}' ci.yml
expect fail bench-other-file 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-other.yml
expect ok bench-self-hosted "on: workflow_dispatch
jobs: {cold: {runs-on: {group: self-hosted-ci, labels: [general-ci, posix, linux]}}}" bench-self-hosted.yml
expect fail bench-linux-reserved "on: workflow_dispatch
jobs: {cold: {runs-on: $posix_selector}}" bench-self-hosted.yml
expect ok bench-macos 'on: workflow_dispatch
jobs: {a: {runs-on: {group: self-hosted-ci, labels: [general-ci, macos, arm64]}}}' bench-self-hosted-macos.yml
expect fail bench-macos-elsewhere 'on: workflow_dispatch
jobs: {a: {runs-on: {group: self-hosted-ci, labels: [general-ci, macos, arm64]}}}' ci.yml
expect fail bench-macos-extra 'on: workflow_dispatch
jobs: {a: {runs-on: {group: self-hosted-ci, labels: [general-ci, macos, arm64, x]}}}' bench-self-hosted-macos.yml
expect fail bench-macos-ubuntu 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-self-hosted-macos.yml
expect fail bench-self-hosted-ubuntu 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-self-hosted.yml

expect fail bench-push 'on: [workflow_dispatch, push]
jobs: {a: {runs-on: ubuntu-latest}}' bench-github-hosted.yml
expect fail bench-pr 'on: {workflow_dispatch: {}, pull_request: {}}
jobs: {a: {runs-on: blacksmith-2vcpu-ubuntu-2404}}' bench-blacksmith-2vcpu.yml
expect fail bench-legacy-selector 'on: workflow_dispatch
jobs: {a: {runs-on: [self-hosted, agentsmith-ci]}}' bench-github-hosted.yml
expect fail bench-wrong-self-hosted-pool 'on: workflow_dispatch
jobs: {a: {runs-on: {group: self-hosted-ci, labels: [self-hosted, linux, x64]}}}' bench-self-hosted-macos.yml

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
