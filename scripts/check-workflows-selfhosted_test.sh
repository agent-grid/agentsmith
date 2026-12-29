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

expect fail retired-legacy 'jobs:
  a:
    runs-on: [self-hosted, agentsmith-ci]'
expect fail selfhosted-input 'jobs:
  a:
    runs-on: [self-hosted, "${{ inputs.runner_label }}"]   # unique label'
expect fail retired-legacy-with-comment '# runs-on: ubuntu-latest is not allowed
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
expect fail retired-legacy-block-list 'jobs:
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
# No file may name a GitHub-hosted runner: not as a string, in a list, in
# labels, or in a group's labels. pages.yml and release.yml used to be allowed.
# Job names are the real ones, so only the runner can be what is refused.
for target in pages.yml:build pages.yml:deploy release.yml:test release.yml:release \
	ci.yml:policy ci.yml:race-server-first bench-self-hosted.yml:benchmark w.yml:a; do
	file=${target%:*} job=${target#*:}
	for os in ubuntu-latest Ubuntu-Latest ubuntu-24.04 ubuntu-24.04-arm windows-latest \
		windows-2025 macos-latest macos-15 other-latest; do
		for form in "$os" "[$os]" "{labels: $os}" "{labels: [$os]}" \
			"{group: agentsmith-ci, labels: $os}" "{group: agentsmith-ci, labels: [$os]}" \
			"{group: agentsmith-ci, labels: [agentsmith-light, $os]}"; do
			expect fail "hosted-$file-$job-$form" "on: workflow_dispatch
jobs: {$job: {runs-on: $form}}" "$file"
		done
	done
done
expect fail release-hosted-expression 'jobs:
  a:
    runs-on: ${{ inputs.os }}' release.yml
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
  policy:
    runs-on: {group: agentsmith-ci, labels: [agentsmith-light]}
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
expect fail retired-legacy-uppercase 'jobs:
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

expect_pool() { # expect_pool EXPECTATION NAME LABELS [FILE]
	expect_selector "$1" "$2" "{group: self-hosted-ci, labels: $3}" "${4:-w.yml}"
}

heavy_selector='{group: agentsmith-ci, labels: [agentsmith-linux]}'
light_selector='{group: agentsmith-ci, labels: [agentsmith-light]}'
any_selector='{group: agentsmith-ci}'
expect ok ci-jobs "jobs:
  race-server-first: {runs-on: $heavy_selector}
  race-server-rest: {runs-on: $heavy_selector}
  race-server-third: {runs-on: $heavy_selector}
  race-server-fourth: {runs-on: $heavy_selector}
  changes: {runs-on: $light_selector}
  test: {runs-on: $light_selector}
  policy: {runs-on: $light_selector}" ci.yml
for job in race-server-first race-server-rest race-server-third race-server-fourth; do
	expect ok "general-$job" "jobs: {$job: {runs-on: $heavy_selector}}" ci.yml
	expect fail "other-file-$job" "jobs: {$job: {runs-on: $heavy_selector}}" ci.yaml
	expect fail "light-$job" "jobs: {$job: {runs-on: $light_selector}}" ci.yml
	expect fail "group-only-$job" "jobs: {$job: {runs-on: $any_selector}}" ci.yml
	expect fail "extra-linux-$job" "jobs: {$job: {runs-on: {group: agentsmith-ci, labels: [agentsmith-linux, linux]}}}" ci.yml
done
expect fail general-other-shard "jobs: {race-server-extra: {runs-on: $heavy_selector}}" ci.yml
expect ok heavy-label-case 'jobs:
  race-server-first:
    runs-on: {group: agentsmith-ci, labels: [AGENTSMITH-LINUX]}' ci.yml
expect fail general-missing-group 'jobs:
  race-server-first:
    runs-on: [agentsmith-linux, linux]' ci.yml

# No job may name the group alone: every job with a runner group names a label.
for job in race-server-first changes test policy ui build; do
	expect fail "group-only-$job" "jobs: {$job: {runs-on: $any_selector}}" ci.yml
done
expect fail group-only-benchmark "on: workflow_dispatch
jobs: {benchmark: {runs-on: $any_selector}}" bench-self-hosted.yml

# The fleet assigns agentsmith-light only to Linux. Only changes, policy,
# test and ui may select it, and extra labels, including macOS and POSIX, are rejected.
for job in changes test policy ui; do
	expect ok "light-$job" "jobs: {$job: {runs-on: $light_selector}}" ci.yml
	expect fail "reserved-$job" "jobs: {$job: {runs-on: $heavy_selector}}" ci.yml
	expect fail "other-file-$job" "jobs: {$job: {runs-on: $light_selector}}" ci.yaml
	expect fail "old-light-group-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [agentsmith-light]}}}" ci.yml
	expect fail "light-macos-$job" "jobs: {$job: {runs-on: {group: agentsmith-ci, labels: [agentsmith-light, macOS]}}}" ci.yml
	expect fail "light-posix-$job" "jobs: {$job: {runs-on: {group: agentsmith-ci, labels: [agentsmith-light, linux, posix]}}}" ci.yml
done
expect ok light-label-case 'jobs:
  policy:
    runs-on: {group: agentsmith-ci, labels: [AGENTSMITH-LIGHT]}' ci.yml
expect fail light-other-job "jobs: {build: {runs-on: $light_selector}}" ci.yml
expect fail light-release "jobs: {race-server-rest: {runs-on: $light_selector}}" release.yml
expect fail light-linux-only 'jobs:
  policy:
    runs-on: {group: agentsmith-ci, labels: [linux]}' ci.yml
expect fail light-duplicate-label 'jobs:
  policy:
    runs-on: {group: agentsmith-ci, labels: [agentsmith-light, AGENTSMITH-LIGHT]}' ci.yml
expect fail light-missing-group 'jobs:
  policy:
    runs-on: [agentsmith-light]' ci.yml
expect fail light-wrong-group 'jobs:
  policy:
    runs-on: {group: another-group, labels: [agentsmith-light]}' ci.yml

expect fail snapshot-extra-posix 'jobs:
  race-server-rest:
    runs-on: {group: agentsmith-ci, labels: [agentsmith-linux, posix]}' ci.yml
expect fail snapshot-macos 'jobs:
  race-server-rest:
    runs-on: {group: agentsmith-ci, labels: [agentsmith-linux, macOS]}' ci.yml

# Pages builds and deploys on the light runner.
for job in build deploy; do
	expect ok "pages-$job" "jobs: {$job: {runs-on: $light_selector}}" pages.yml
	expect fail "pages-heavy-$job" "jobs: {$job: {runs-on: $heavy_selector}}" pages.yml
	expect fail "pages-group-only-$job" "jobs: {$job: {runs-on: $any_selector}}" pages.yml
	expect fail "pages-renamed-$job" "jobs: {$job: {runs-on: $light_selector}}" pages.yaml
done
expect fail pages-other-job "jobs: {test: {runs-on: $light_selector}}" pages.yml

# The deploy build: one heavy job, on pushes to main and nothing else.
main_only='on: {push: {branches: [main]}}'
deploy_job="jobs: {build: {runs-on: $heavy_selector}}"
expect ok deploy-build "$main_only
$deploy_job" deploy-build.yml
expect fail deploy-build-light "$main_only
jobs: {build: {runs-on: $light_selector}}" deploy-build.yml
expect fail deploy-build-group-only "$main_only
jobs: {build: {runs-on: $any_selector}}" deploy-build.yml
expect fail deploy-build-other-job "$main_only
jobs: {deploy: {runs-on: $heavy_selector}}" deploy-build.yml
expect fail deploy-build-renamed "$main_only
$deploy_job" deploy-build.yaml
n=0
for on in push '[push]' '{push: {}}' '{push: {branches: [main, dev]}}' "{push: {branches: ['**']}}" \
	'{push: {branches: main}}' "{push: {branches: [main], tags: ['*']}}" '{push: {tags: [main]}}' \
	'{push: {branches: [main]}, workflow_dispatch: {}}' '{push: {branches: [main]}, pull_request: {}}' \
	'{push: {branches: [main]}, schedule: [{cron: "7 7 * * *"}]}' workflow_dispatch; do
	n=$((n + 1))
	expect fail "deploy-build-trigger-$n" "on: $on
$deploy_job" deploy-build.yml
done
expect fail deploy-build-no-trigger "$deploy_job" deploy-build.yml

# agentsmith-release and release.yml go together: neither works without the other.
release_selector='{group: agentsmith-ci, labels: [agentsmith-release]}'
for job in test release; do
	expect ok "release-$job" "jobs: {$job: {runs-on: $release_selector}}" release.yml
	expect fail "release-light-$job" "jobs: {$job: {runs-on: $light_selector}}" release.yml
	expect fail "release-heavy-$job" "jobs: {$job: {runs-on: $heavy_selector}}" release.yml
	expect fail "release-group-only-$job" "jobs: {$job: {runs-on: $any_selector}}" release.yml
done
expect fail release-two-labels 'jobs: {release: {runs-on: {group: agentsmith-ci, labels: [agentsmith-release, agentsmith-linux]}}}' release.yml
expect fail release-wrong-group 'jobs: {release: {runs-on: {group: another-group, labels: [agentsmith-release]}}}' release.yml
expect fail release-one-bad-job "jobs: {test: {runs-on: $light_selector}, release: {runs-on: $release_selector}}" release.yml
for target in ci.yml:policy ci.yml:race-server-first pages.yml:deploy bench-self-hosted.yml:benchmark \
	deploy-build.yml:build release.yaml:release Release.yml:release w.yml:release; do
	expect fail "release-label-in-$target" "on: workflow_dispatch
jobs: {${target#*:}: {runs-on: $release_selector}}" "${target%:*}"
done

# The ordinary jobs cannot fall back to the shared or legacy pools.
for job in race-server-first race-server-rest race-server-third race-server-fourth changes test policy; do
	expect fail "old-general-$job" "jobs: {$job: {runs-on: {group: agentsmith-ci, labels: [general-ci, linux]}}}" ci.yml
	expect fail "old-posix-$job" "jobs: {$job: {runs-on: {group: agentsmith-ci, labels: [general-ci, posix, linux]}}}" ci.yml
	expect fail "legacy-$job" "jobs: {$job: {runs-on: [self-hosted, agentsmith-ci]}}" ci.yml
	expect fail "old-ci-group-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [agentsmith-linux]}}}" ci.yml
	expect fail "shared-pool-$job" "jobs: {$job: {runs-on: {group: agentsmith-ci, labels: [self-hosted, linux, x64]}}}" ci.yml
done

# The removed workflow files get no exemption: their old jobs and selectors
# fail there like in any other file.
for removed in ordinary-ci.yml policy.yml; do
	expect fail "removed-$removed-policy" "jobs: {policy: {runs-on: $light_selector}}" "$removed"
	expect fail "removed-$removed-test" "jobs: {test: {runs-on: $light_selector}}" "$removed"
done

expect_pool fail pool '[self-hosted, linux, x64]'
expect_selector fail old-group-name '{group: self-hosted-fleet, labels: [self-hosted, linux, x64]}'
expect_pool fail pool-size-s '[SeLf-HoStEd, Linux, X64, SIZE-S]'
expect_pool fail pool-size-m '[self-hosted, linux, x64, size-m]'
expect_pool fail pool-size-l '[self-hosted, linux, x64, size-l]'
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

# Benchmark workflows: each file allows its own runner only.
expect fail removed-github-benchmark 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-github-hosted.yml
expect fail bench-hosted-blacksmith 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-2vcpu-ubuntu-2404}}' bench-github-hosted.yml
expect fail bench-hosted-list 'on: workflow_dispatch
jobs: {a: {runs-on: [ubuntu-latest]}}' bench-github-hosted.yml
expect fail bench-hosted-uses 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest, uses: ./x.yml}}' bench-github-hosted.yml
expect fail retired-blacksmith-2 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-2vcpu-ubuntu-2404}}' bench-blacksmith-2vcpu.yml
expect fail bench-blacksmith-2-wrong-size 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-4vcpu-ubuntu-2404}}' bench-blacksmith-2vcpu.yml
expect fail bench-blacksmith-2-ubuntu 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-blacksmith-2vcpu.yml
expect fail retired-blacksmith-4 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-4vcpu-ubuntu-2404}}' bench-blacksmith-4vcpu.yml
expect fail bench-blacksmith-elsewhere 'on: workflow_dispatch
jobs: {a: {runs-on: blacksmith-4vcpu-ubuntu-2404}}' ci.yml
expect fail bench-other-file 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-other.yml
expect ok bench-linux-dedicated "on: workflow_dispatch
jobs: {benchmark: {runs-on: $heavy_selector}}" bench-self-hosted.yml
expect fail bench-linux-push "on: [workflow_dispatch, push]
jobs: {benchmark: {runs-on: $heavy_selector}}" bench-self-hosted.yml
expect fail bench-linux-wrong-job "on: workflow_dispatch
jobs: {other: {runs-on: $heavy_selector}}" bench-self-hosted.yml
expect fail bench-linux-retired-macos-file "on: workflow_dispatch
jobs: {benchmark: {runs-on: $heavy_selector}}" bench-self-hosted-macos.yml
expect fail bench-linux-old-shared-pool "on: workflow_dispatch
jobs: {cold: {runs-on: {group: self-hosted-ci, labels: [general-ci, posix, linux]}}}" bench-self-hosted.yml
expect fail bench-linux-reserved "on: workflow_dispatch
jobs: {benchmark: {runs-on: $light_selector}}" bench-self-hosted.yml
expect fail retired-bench-macos 'on: workflow_dispatch
jobs: {a: {runs-on: {group: self-hosted-ci, labels: [general-ci, macos, arm64]}}}' bench-self-hosted-macos.yml
expect fail bench-macos-elsewhere 'on: workflow_dispatch
jobs: {a: {runs-on: {group: self-hosted-ci, labels: [general-ci, macos, arm64]}}}' ci.yml
expect fail bench-macos-extra 'on: workflow_dispatch
jobs: {a: {runs-on: {group: self-hosted-ci, labels: [general-ci, macos, arm64, x]}}}' bench-self-hosted-macos.yml
expect fail bench-macos-ubuntu 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-self-hosted-macos.yml
expect fail bench-self-hosted-ubuntu 'on: workflow_dispatch
jobs: {a: {runs-on: ubuntu-latest}}' bench-self-hosted.yml

expect fail bench-pr "on: {workflow_dispatch: {}, pull_request: {}}
jobs: {benchmark: {runs-on: $heavy_selector}}" bench-self-hosted.yml
expect fail bench-legacy-selector 'on: workflow_dispatch
jobs: {benchmark: {runs-on: [self-hosted, agentsmith-ci]}}' bench-self-hosted.yml
expect fail bench-wrong-self-hosted-pool 'on: workflow_dispatch
jobs: {a: {runs-on: {group: self-hosted-ci, labels: [self-hosted, linux, x64]}}}' bench-self-hosted-macos.yml

# The temporary wake check: the committed file and nothing else (#872). Each
# case below changes one thing in it.
wake_file="$here/../.github/workflows/wake-check.yml"
wake=$(cat "$wake_file")
wake_label='labels: ["wake-check-${{ inputs.runner }}"]'
expect ok wake-check "$wake" wake-check.yml
expect fail wake-check-other-comment "# another comment
$wake" wake-check.yml
for renamed in wake-check.yaml Wake-check.yml wake-check-2.yml .wake-check.yml ci.yml bench-wake-check.yml release.yml; do
	expect fail "wake-check-as-$renamed" "$wake" "$renamed"
done
wake_changed() { # wake_changed NAME OLD NEW: OLD is in the file and becomes NEW
	changed=$(OLD=$2 NEW=$3 awk '
		BEGIN { old = ENVIRON["OLD"]; new = ENVIRON["NEW"] }
		{
			at = index($0, old)
			if (at) { $0 = substr($0, 1, at - 1) new substr($0, at + length(old)); n++ }
			print
		}
		END { exit n != 1 }' "$wake_file") || {
		echo "FAIL wake-check-$1: the text to change is not in the file exactly once"
		fail=1
		return
	}
	expect fail "wake-check-$1" "$changed" wake-check.yml
}
n=0
for labels in 'labels: [agentsmith-linux]' 'labels: [agentsmith-light]' 'labels: [agentsmith-release]' \
	'labels: [wake-check-a]' 'labels: [wake-check-e]' 'labels: ["${{ inputs.runner }}"]' \
	'labels: ["wake-check-${{ github.actor }}"]' 'labels: ["wake-check-${{ inputs.runner }}", linux]' \
	'labels: "wake-check-${{ inputs.runner }}"' 'labels: [ubuntu-latest]' 'labels: [windows-latest]' \
	'labels: [macos-latest]'; do
	n=$((n + 1))
	wake_changed "label-$n" "$wake_label" "$labels"
done
wake_changed more-options '[a, b, c, d]' '[a, b, c, d, e]'
wake_changed other-option '[a, b, c, d]' '[a, b, c, ubuntu-latest]'
wake_changed free-text 'type: choice' 'type: string'
wake_changed wrong-group 'group: agentsmith-ci' 'group: another-group'
wake_changed push '  workflow_dispatch:' '  push:
  workflow_dispatch:'
wake_changed pull-request '  workflow_dispatch:' '  pull_request:
  workflow_dispatch:'
wake_changed schedule '  workflow_dispatch:' '  schedule: [{cron: "7 7 * * *"}]
  workflow_dispatch:'
wake_changed permissions 'permissions: {}' 'permissions: {contents: read}'
# Other spellings of the same values are not the reviewed file either.
wake_changed tag 'permissions: {}' 'permissions: !example {}'
wake_changed hex-number 'timeout-minutes: 5' 'timeout-minutes: 0x5'
wake_changed duplicate-key 'permissions: {}' 'permissions: {}
permissions: {}'
wake_changed cancels 'cancel-in-progress: false' 'cancel-in-progress: true'
wake_changed longer 'timeout-minutes: 5' 'timeout-minutes: 60'
wake_changed other-command 'echo "wake check done"' 'env'
wake_changed checkout '    steps:' '    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1'
wake_changed matrix '    timeout-minutes: 5' '    strategy: {matrix: {copy: [1, 2]}}
    timeout-minutes: 5'
wake_changed hosted-job 'jobs:' 'jobs:
  other: {runs-on: ubuntu-latest}'
wake_changed second-job 'jobs:' "jobs:
  other: {runs-on: $light_selector}"
# In every other file the labels are refused, and only for the selector.
for target in ci.yml:policy ci.yml:race-server-first pages.yml:build bench-self-hosted.yml:benchmark \
	deploy-build.yml:build release.yml:release w.yml:wake-check; do
	file=${target%:*} job=${target#*:} on='on: workflow_dispatch'
	[ "$file" = deploy-build.yml ] && on=$main_only
	for label in wake-check-a '"wake-check-${{ inputs.runner }}"'; do
		name="$label-in-$target"
		expect fail "$name" "$on
jobs: {$job: {runs-on: {group: agentsmith-ci, labels: [$label]}}}" "$file"
		said=$(sh "$check" "$tmp/$name" 2>&1 | grep -c "^$tmp") || true
		if [ "$said" != 1 ] || ! sh "$check" "$tmp/$name" 2>&1 | grep -q "job $job must use an approved runs-on selector"; then
			echo "FAIL $name: not refused for its selector alone"
			fail=1
		fi
	done
done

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
