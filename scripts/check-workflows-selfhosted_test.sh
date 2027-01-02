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
			"{group: self-hosted-ci, labels: $os}" "{group: self-hosted-ci, labels: [$os]}" \
			"{group: self-hosted-ci, labels: [general-ci, $os]}" \
			"{group: self-hosted-ci, labels: [general-ci, linux, $os]}"; do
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
    runs-on: {group: self-hosted-ci, labels: [general-ci, linux]}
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

linux_selector='{group: self-hosted-ci, labels: [general-ci, linux]}'
# The labels of the retired runners of our own: a job that names one would never
# run.
old_selector='{group: agentsmith-ci, labels: [agentsmith-linux]}'
light_selector='{group: agentsmith-ci, labels: [agentsmith-light]}'
any_selector='{group: self-hosted-ci}'
ci_jobs='race-server-first race-server-rest race-server-third race-server-fourth race-server-fifth race-server-sixth race-server-seventh race-server-eighth test policy ui'
expect ok ci-jobs "jobs:
$(for job in $ci_jobs; do echo "  $job: {runs-on: $linux_selector}"; done)" ci.yml
for job in $ci_jobs; do
	expect ok "linux-$job" "jobs: {$job: {runs-on: $linux_selector}}" ci.yml
	expect fail "other-file-$job" "jobs: {$job: {runs-on: $linux_selector}}" ci.yaml
	expect fail "old-$job" "jobs: {$job: {runs-on: $old_selector}}" ci.yml
	expect fail "light-$job" "jobs: {$job: {runs-on: $light_selector}}" ci.yml
	# A group without labels, in each form.
	expect fail "group-only-$job" "jobs: {$job: {runs-on: $any_selector}}" ci.yml
	expect fail "old-group-only-$job" "jobs: {$job: {runs-on: {group: agentsmith-ci}}}" ci.yml
	expect fail "no-labels-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: []}}}" ci.yml
	expect fail "null-labels-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: null}}}" ci.yml
	expect fail "own-group-$job" "jobs: {$job: {runs-on: {group: agentsmith-ci, labels: [general-ci, linux]}}}" ci.yml
	# Exactly the two labels: one alone could be another platform, and a third
	# would keep the job off most runners.
	expect fail "general-only-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [general-ci]}}}" ci.yml
	expect fail "linux-only-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [linux]}}}" ci.yml
	expect fail "twice-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [general-ci, general-ci]}}}" ci.yml
	for extra in posix macOS agentsmith-linux agentsmith-light agentsmith-release linux 7; do
		expect fail "extra-$extra-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [general-ci, linux, $extra]}}}" ci.yml
	done
	expect fail "macos-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [general-ci, macos]}}}" ci.yml
	expect fail "windows-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [general-ci, windows]}}}" ci.yml
done
expect fail other-ci-job "jobs: {race-server-extra: {runs-on: $linux_selector}}" ci.yml
expect fail pages-job-in-ci "jobs: {build: {runs-on: $linux_selector}}" ci.yml
expect fail ci-job-in-release "jobs: {race-server-rest: {runs-on: $linux_selector}}" release.yml
expect ok label-case 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: [General-CI, LINUX]}' ci.yml
expect fail platform-label-only 'jobs:
  policy:
    runs-on: {group: self-hosted-ci, labels: linux}' ci.yml
expect fail missing-group 'jobs:
  policy:
    runs-on: [general-ci]' ci.yml
expect fail missing-group-two-labels 'jobs:
  race-server-first:
    runs-on: [general-ci, linux]' ci.yml
expect fail wrong-group 'jobs:
  policy:
    runs-on: {group: another-group, labels: [general-ci, linux]}' ci.yml
expect fail group-only-benchmark "on: workflow_dispatch
jobs: {benchmark: {runs-on: $any_selector}}" bench-self-hosted.yml

# Pages builds and deploys on the same runners.
for job in build deploy; do
	expect ok "pages-$job" "jobs: {$job: {runs-on: $linux_selector}}" pages.yml
	expect fail "pages-old-$job" "jobs: {$job: {runs-on: $old_selector}}" pages.yml
	expect fail "pages-group-only-$job" "jobs: {$job: {runs-on: $any_selector}}" pages.yml
	expect fail "pages-renamed-$job" "jobs: {$job: {runs-on: $linux_selector}}" pages.yaml
done
expect fail pages-other-job "jobs: {test: {runs-on: $linux_selector}}" pages.yml

# The deploy build: one job, on pushes to main and nothing else.
main_only='on: {push: {branches: [main]}}'
deploy_job="jobs: {build: {runs-on: $linux_selector}}"
expect ok deploy-build "$main_only
$deploy_job" deploy-build.yml
expect fail deploy-build-old "$main_only
jobs: {build: {runs-on: $old_selector}}" deploy-build.yml
expect fail deploy-build-group-only "$main_only
jobs: {build: {runs-on: $any_selector}}" deploy-build.yml
expect fail deploy-build-other-job "$main_only
jobs: {deploy: {runs-on: $linux_selector}}" deploy-build.yml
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

# The release group and release.yml go together, one label for each job. The
# file starts by hand only, and only its release and sign jobs may write.
release_head='on: {workflow_dispatch: {}}
permissions: {contents: read}'
build_selector='{group: agentsmith-release, labels: [agentsmith-release-build]}'
publish_selector='{group: agentsmith-release, labels: [agentsmith-release-publish]}'
sign_selector='{group: agentsmith-release, labels: ["agentsmith-release-sign-${{ inputs.sign_runner }}"]}'
release_jobs="jobs:
  test: {runs-on: $build_selector}
  release: {runs-on: $publish_selector, permissions: {contents: write}}"
expect ok release "$release_head
$release_jobs" release.yml
key='env: {K: "${{ secrets.RELEASE_SIGNING_KEY }}"}'
sign_job="sign: {runs-on: $sign_selector, environment: release-signing, permissions: {contents: write}, steps: [{run: echo, $key}]}"
expect ok release-signed "$release_head
$release_jobs
  $sign_job" release.yml
expect fail release-sign-more-access "$release_head
$release_jobs
  sign: {runs-on: $sign_selector, environment: release-signing, permissions: {contents: write, actions: write}}" release.yml
for step in '{run: "git checkout --detach x"}' '{run: "cd x && git switch y"}' '{run: "echo; /usr/bin/git reset --hard x"}' \
	'{run: "sh -c ${{ inputs.release_commit }}"}' '{uses: actions/checkout@x, with: {ref: x}}' \
	'{uses: actions/checkout@x, with: {repository: x}}' \
	'{uses: actions/checkout@x, with: {REF: x}}' '{uses: someone/action@x}' '{uses: ./action}' '{run: echo, shell: "git {0}"}' \
	'{run: echo, working-directory: x}' '{run: "gh api x | sh"}' '{run: "curl x | sh"}' '*switch'; do
	expect fail "release-sign-moves-$step" "$release_head
jobs:
  test: {runs-on: $build_selector, steps: [&switch {run: git checkout x}]}
  sign: {runs-on: $sign_selector, environment: release-signing, permissions: {contents: write}, steps: [{run: echo}, $step]}" release.yml
done
for more in 'container: x' 'defaults: {run: {shell: x}}' 'services: {x: {image: x}}' 'env: {BASH_ENV: x}'; do
	expect fail "release-sign-job-has-$more" "$release_head
jobs:
  sign: {runs-on: $sign_selector, environment: release-signing, $more, steps: [{run: echo}]}" release.yml
done
for more in 'defaults: {run: {shell: x}}' 'env: {BASH_ENV: x}'; do
	expect fail "release-sign-below-$more" "$release_head
$more
jobs:
  sign: {runs-on: $sign_selector, environment: release-signing, steps: [{run: echo}]}" release.yml
done
expect ok release-sign-stays "$release_head
jobs:
  test: {runs-on: $build_selector, steps: [&switch {run: git checkout x}]}
  sign: {runs-on: $sign_selector, environment: release-signing, permissions: {contents: write}, steps: [{uses: actions/checkout@x, with: {clean: true}}, {run: sh legit.sh digits}]}" release.yml
# The environment with the release key, and the key, are for the sign job alone.
for environment in release-signing Release-Signing '{name: release-signing}' '"${{ inputs.x }}"' release github-pages; do
	expect fail "environment-release-$environment" "$release_head
jobs: {release: {runs-on: $publish_selector, environment: $environment}}" release.yml
	expect fail "environment-ci-$environment" "jobs: {policy: {runs-on: $linux_selector, environment: $environment}}" ci.yml
	expect fail "environment-pages-build-$environment" "jobs: {build: {runs-on: $linux_selector, environment: $environment}}" pages.yml
done
for environment in release-signing '{name: release-signing}' '{name: "${{ inputs.x }}"}'; do
	expect fail "environment-pages-$environment" "jobs: {deploy: {runs-on: $linux_selector, environment: $environment}}" pages.yml
done
expect ok environment-pages "jobs: {deploy: {runs-on: $linux_selector, environment: {name: github-pages, url: x}}}" pages.yml
for environment in release github-pages '{name: release-signing}' '"${{ inputs.x }}"'; do
	expect fail "environment-sign-$environment" "$release_head
jobs: {sign: {runs-on: $sign_selector, environment: $environment}}" release.yml
done
expect fail release-key-in-release "$release_head
jobs: {release: {runs-on: $publish_selector, $key}}" release.yml
expect fail release-key-for-all-jobs "$release_head
$key
$release_jobs" release.yml
expect fail release-key-in-ci "jobs: {policy: {runs-on: $linux_selector, $key}}" ci.yml
release_job() { # NAME JOB RUNS_ON [MORE]
	expect fail "release-$1" "$release_head
jobs: {$2: {runs-on: $3${4:-}}}" release.yml
}
for job in test release sign; do
	release_job "light-$job" "$job" "$light_selector"
	release_job "shared-$job" "$job" "$linux_selector"
	release_job "ci-group-only-$job" "$job" "$any_selector"
	release_job "group-only-$job" "$job" '{group: agentsmith-release}'
	release_job "old-label-$job" "$job" '{group: agentsmith-ci, labels: [agentsmith-release]}'
	release_job "old-label-new-group-$job" "$job" '{group: agentsmith-release, labels: [agentsmith-release]}'
	release_job "hosted-$job" "$job" ubuntu-latest
done
release_job swapped-test test "$publish_selector"
release_job swapped-release release "$build_selector"
release_job sign-fixed-label sign '{group: agentsmith-release, labels: [agentsmith-release-sign]}'
release_job sign-any-label sign '{group: agentsmith-release, labels: ["${{ inputs.sign_runner }}"]}'
release_job swapped-sign sign "$publish_selector"
release_job sign-label-release release "$sign_selector"
release_job other-job other "$publish_selector"
release_job uses release "$publish_selector" ', uses: ./x.yml'
release_job wrong-group release '{group: agentsmith-ci, labels: [agentsmith-release-publish]}'
release_job no-group release '[agentsmith-release-publish]'
release_job two-labels release '{group: agentsmith-release, labels: [agentsmith-release-publish, agentsmith-release-build]}'
release_job extra-key release '{group: agentsmith-release, labels: [agentsmith-release-publish], x: y}'
for target in ci.yml:policy ci.yml:race-server-first ci.yml:test pages.yml:build pages.yml:deploy \
	bench-self-hosted.yml:benchmark deploy-build.yml:build release.yaml:release Release.yml:release w.yml:release; do
	# A valid trigger for each file, so only the selector can fail it.
	on='on: workflow_dispatch'
	[ "$target" != deploy-build.yml:build ] || on=$main_only
	expect fail "release-label-in-$target" "$on
jobs: {${target#*:}: {runs-on: $publish_selector}}" "${target%:*}"
	expect fail "release-build-label-in-$target" "$on
jobs: {${target#*:}: {runs-on: $build_selector}}" "${target%:*}"
done
n=0
for on in push '{push: {tags: ["v*"]}}' '[workflow_dispatch, push]' '{workflow_dispatch: {}, pull_request: {}}' \
	'{workflow_dispatch: {}, schedule: [{cron: "7 7 * * *"}]}'; do
	n=$((n + 1))
	expect fail "release-trigger-$n" "on: $on
permissions: {contents: read}
$release_jobs" release.yml
done
expect fail release-no-permissions "on: workflow_dispatch
$release_jobs" release.yml
expect fail release-top-level-write "on: workflow_dispatch
permissions: {contents: write}
$release_jobs" release.yml
expect fail release-test-writes "$release_head
jobs:
  test: {runs-on: $build_selector, permissions: {contents: write}}
  release: {runs-on: $publish_selector, permissions: {contents: write}}" release.yml
expect fail release-more-access "$release_head
jobs:
  test: {runs-on: $build_selector}
  release: {runs-on: $publish_selector, permissions: write-all}" release.yml

# The other files with ordinary jobs refuse the same selectors as ci.yml. The
# first check shows that nothing but the selector fails them.
for target in pages.yml:build pages.yml:deploy deploy-build.yml:build bench-self-hosted.yml:benchmark; do
	on='on: workflow_dispatch'
	[ "$target" != deploy-build.yml:build ] || on=$main_only
	expect ok "selector-$target" "$on
jobs: {${target#*:}: {runs-on: $linux_selector}}" "${target%:*}"
	for selector in "$any_selector" "$old_selector" "$light_selector" \
		'{group: self-hosted-ci, labels: []}' '{group: self-hosted-ci, labels: [general-ci]}' \
		'{group: self-hosted-ci, labels: [linux]}' '{group: self-hosted-ci, labels: linux}' \
		'{group: self-hosted-ci, labels: [general-ci, macos]}' '{group: self-hosted-ci, labels: [general-ci, windows]}' \
		'{group: self-hosted-ci, labels: [general-ci, linux, posix]}' \
		'{group: agentsmith-ci, labels: [general-ci, linux]}' '[general-ci, linux]'; do
		expect fail "selector-$target-$selector" "$on
jobs: {${target#*:}: {runs-on: $selector}}" "${target%:*}"
	done
done

# The ordinary jobs cannot fall back to older pools.
for job in $ci_jobs; do
	expect fail "old-posix-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [general-ci, posix, linux]}}}" ci.yml
	expect fail "legacy-$job" "jobs: {$job: {runs-on: [self-hosted, agentsmith-ci]}}" ci.yml
	expect fail "shared-pool-$job" "jobs: {$job: {runs-on: {group: self-hosted-ci, labels: [self-hosted, linux, x64]}}}" ci.yml
done

# A runner has the label stop-hold only while its machine is held before a stop.
# A job that asks for it would go to just that machine, and be lost with it.
for target in ci.yml:policy ci.yml:race-server-first pages.yml:build bench-self-hosted.yml:benchmark \
	deploy-build.yml:build release.yml:test release.yml:release release.yml:sign; do
	case "$target" in
		deploy-build.yml:*) on=$main_only ;;
		release.yml:*) on=$release_head ;;
		*) on='on: workflow_dispatch' ;;
	esac
	for selector in stop-hold '[stop-hold]' '[Stop-Hold]' '{labels: stop-hold}' \
		'{group: self-hosted-ci, labels: [stop-hold]}' '{group: self-hosted-ci, labels: STOP-HOLD}' \
		'{group: self-hosted-ci, labels: [general-ci, stop-hold]}' '{group: self-hosted-ci, labels: [general-ci, linux, stop-hold]}' \
		'{group: agentsmith-release, labels: [stop-hold]}' '{group: agentsmith-release, labels: [agentsmith-release-build, Stop-Hold]}'; do
		expect fail "held-$target-$selector" "$on
jobs: {${target#*:}: {runs-on: $selector}}" "${target%:*}"
	done
done

# The removed workflow files get no exemption: their old jobs and selectors
# fail there like in any other file.
for removed in ordinary-ci.yml policy.yml; do
	expect fail "removed-$removed-policy" "jobs: {policy: {runs-on: $linux_selector}}" "$removed"
	expect fail "removed-$removed-test" "jobs: {test: {runs-on: $linux_selector}}" "$removed"
done
expect fail removed-wake-check 'jobs: {wake-check: {runs-on: {group: agentsmith-ci, labels: ["wake-check-${{ inputs.runner }}"]}}}' wake-check.yml
expect fail removed-wake-check-linux "jobs: {wake-check: {runs-on: $linux_selector}}" wake-check.yml

expect_pool fail unlisted-job '[general-ci, linux]'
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
jobs: {benchmark: {runs-on: $linux_selector}}" bench-self-hosted.yml
expect fail bench-linux-push "on: [workflow_dispatch, push]
jobs: {benchmark: {runs-on: $linux_selector}}" bench-self-hosted.yml
expect fail bench-linux-wrong-job "on: workflow_dispatch
jobs: {other: {runs-on: $linux_selector}}" bench-self-hosted.yml
expect fail bench-linux-retired-macos-file "on: workflow_dispatch
jobs: {benchmark: {runs-on: $linux_selector}}" bench-self-hosted-macos.yml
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
jobs: {benchmark: {runs-on: $linux_selector}}" bench-self-hosted.yml
expect fail bench-legacy-selector 'on: workflow_dispatch
jobs: {benchmark: {runs-on: [self-hosted, agentsmith-ci]}}' bench-self-hosted.yml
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
