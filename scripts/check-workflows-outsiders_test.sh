#!/bin/sh
# Tests for check-workflows-outsiders.sh. Run: sh scripts/check-workflows-outsiders_test.sh
# shellcheck disable=SC2016  # the fixtures are literal workflow text
set -eu

here=$(cd "$(dirname "$0")" && pwd)
check="$here/check-workflows-outsiders.sh"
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

guard='${{ github.event_name != '\''pull_request'\'' || github.event.pull_request.head.repo.full_name == github.repository }}'
# The earlier form that also required
# author_association OWNER, MEMBER or COLLABORATOR is refused: GitHub reports
# an org member with private membership as CONTRIBUTOR, so it skipped the
# owner's own pull requests (#216).
old='${{ github.event_name != '\''pull_request'\'' || (github.event.pull_request.head.repo.full_name == github.repository && contains(fromJSON('\''["OWNER","MEMBER","COLLABORATOR"]'\''), github.event.pull_request.author_association)) }}'
weak='${{ github.event_name != '\''pull_request'\'' || github.event.pull_request.head.repo.full_name != '\'''\'' }}'

expect ok pr-guarded "on: [push, pull_request]
jobs:
  a:
    if: $guard
    runs-on: [self-hosted, agentsmith-ci]"
expect ok pr-guarded-map "on:
  pull_request:
    paths-ignore: ['**/*.md']
  push:
    branches: [main]
jobs:
  a:
    if: $guard
    runs-on: [self-hosted, agentsmith-ci]
  b:
    needs: a
    if: >-
      $guard
    runs-on: [self-hosted, agentsmith-ci]"
expect ok pr-cancel-aware-guard "on: pull_request
jobs:
  a:
    if: \${{ !cancelled() && (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) }}
    runs-on: ubuntu-latest"
expect fail pr-cancel-without-fork-guard 'on: pull_request
jobs:
  a:
    if: ${{ !cancelled() }}
    runs-on: ubuntu-latest'

release_test="\${{ github.ref == 'refs/heads/main' && github.event_name == 'workflow_dispatch' }}"
release_publish="\${{ github.ref == 'refs/heads/main' && github.event_name == 'workflow_dispatch' && inputs.publish }}"
expect ok release-main-dispatch "on: workflow_dispatch
jobs:
  test: {if: \"$release_test\"}
  release: {if: \"$release_publish\"}" release.yml
expect fail release-without-publish-input "on: workflow_dispatch
jobs:
  release: {if: \"$release_test\"}" release.yml
expect fail release-same-repo-pr "on: pull_request
jobs:
  release: {if: \"$guard\"}" release.yml
expect fail release-ordinary-guard "on: workflow_dispatch
jobs:
  test: {if: \"$guard\"}" release.yml
expect fail release-other-job "on: workflow_dispatch
jobs:
  other: {if: \"$release_test\"}" release.yml
expect fail release-guard-in-other-workflow "on: workflow_dispatch
jobs:
  test: {if: \"$release_test\"}" other.yml

always_guard="\${{ always() && (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) }}"
aggregate="on: pull_request
jobs:
  test:
    if: $always_guard"
expect ok required-test "$aggregate" ci.yml
expect fail renamed-workflow "$aggregate" ci.yaml
expect fail other-job "on: pull_request
jobs:
  race-server-rest:
    if: $always_guard" ci.yml
expect fail always-unguarded 'on: pull_request
jobs:
  test:
    if: ${{ always() }}' ci.yml
expect fail always-bypasses-guard "on: pull_request
jobs:
  test:
    if: \${{ always() || (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) }}" ci.yml

paths_guard="\${{ (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) && (github.event_name != 'pull_request' || needs.changes.outputs.docs_only != 'true') }}"
ui_guard="\${{ (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) && (github.event_name != 'pull_request' || needs.changes.outputs.ui != 'false') }}"
expect ok ui-guard "on: pull_request
jobs:
  ui:
    if: $ui_guard" ci.yml
expect fail ui-guard-other-job "on: pull_request
jobs:
  race-server-first:
    if: $ui_guard" ci.yml
expect fail ui-guard-other-file "on: pull_request
jobs:
  ui:
    if: $ui_guard" w.yml
expect fail ui-guard-loose "on: pull_request
jobs:
  ui:
    if: \${{ github.event_name != 'pull_request' || needs.changes.outputs.ui != 'false' }}" ci.yml
for job in race-server-first race-server-rest race-server-third; do
	fixture="on: pull_request
jobs:
  $job:
    if: $paths_guard"
	expect ok "docs-guard-$job" "$fixture" ci.yml
	expect fail "docs-guard-other-workflow-$job" "$fixture" w.yml
done
expect fail docs-guard-on-policy "on: pull_request
jobs:
  policy:
    if: $paths_guard" ci.yml

# A skipped required job can look green. Verify the real job runs after every
# outcome, reads each dependency, and rejects even one missing result.
ci="$here/../.github/workflows/ci.yml"
if ! ALWAYS_GUARD="$always_guard" "$YQ" -e '
	.jobs.test as $job | ($job.steps[] | select(.id == "aggregate")) as $gate | $gate.env as $env
	| [
		($job.if == strenv(ALWAYS_GUARD)),
		(($job.needs | join(" ")) == "changes race-server-first race-server-rest race-server-third policy"),
		(($job.steps | map(select(.id == "aggregate")) | length) == 1),
		($env.CLASSIFICATION == "${{ needs.changes.result }}"),
		($env.DOCS_ONLY == "${{ needs.changes.outputs.docs_only }}"),
		($gate.if == "always()"),
		($env.FIRST == "${{ needs.race-server-first.result }}"),
		($env.REST == "${{ needs.race-server-rest.result }}"),
		($env.THIRD == "${{ needs.race-server-third.result }}"),
		($env.POLICY == "${{ needs.policy.result }}")
	] | all
' "$ci" >/dev/null; then
	echo "FAIL required test dependencies or guard"
	fail=1
fi
for mapping in race-server-first:other race-server-first:first race-server-rest:rest race-server-third:third; do
	job=${mapping%:*}
	lane=${mapping#*:}
	if ! JOB="$job" LANE="$lane" "$YQ" -e '
		.jobs[strenv(JOB)].steps
		| any_c(.run == ("sh scripts/test-go-race.sh " + strenv(LANE)) and .env.CGO_ENABLED == "1")
	' "$ci" >/dev/null; then
		echo "FAIL $job must run its race lane with cgo enabled"
		fail=1
	fi
done
# Folded jobs retain the formerly separate checks and use only three heavy
# slots. A race step can run even after an earlier check in that job failed.
if ! "$YQ" -e '
	((.jobs | keys | sort | join(" ")) == "changes policy race-server-first race-server-rest race-server-third test ui")
	and (.jobs."race-server-first".steps | any_c(.name == "build all targets"))
	and (.jobs."race-server-first".steps | any_c(.name == "windows build and vet"))
	and (.jobs."race-server-rest".steps | any_c(.name == "goreleaser snapshot"))
	and (.jobs."race-server-rest".steps | any_c(.name == "release layout and install"))
' "$ci" >/dev/null; then
	echo "FAIL folded jobs or preserved build checks"
	fail=1
fi
for mapping in race-server-first:first race-server-rest:rest race-server-third:third; do
	job=${mapping%:*}
	lane=${mapping#*:}
	race_guard="\${{ !cancelled() && steps.checkout.outcome == 'success' && steps.setup_go.outcome == 'success' }}"
	if ! JOB="$job" LANE="$lane" RACE_GUARD="$race_guard" "$YQ" -e '
		.jobs[strenv(JOB)].steps
		| any_c(.run == ("sh scripts/test-go-race.sh " + strenv(LANE)) and .if == strenv(RACE_GUARD))
	' "$ci" >/dev/null; then
		echo "FAIL $job must run server races after its independent checks"
		fail=1
	fi
done
run=$("$YQ" -r '.jobs.test.steps[] | select(.id == "aggregate") | .run' "$ci")
for mode in full docs; do
	case "$mode" in
		full) docs_only=false; expected=success ;;
		docs) docs_only=true; expected=skipped ;;
	esac
	for lane in CLASSIFICATION FIRST REST THIRD POLICY; do
		for result in success failure skipped cancelled ''; do
			want=failure
			case "$lane" in
				CLASSIFICATION|POLICY) [ "$result" != success ] || want=success ;;
				*) [ "$result" != "$expected" ] || want=success ;;
			esac
			if env GITHUB_EVENT_NAME=pull_request DOCS_ONLY="$docs_only" \
				CLASSIFICATION=success FIRST="$expected" REST="$expected" \
				THIRD="$expected" POLICY=success "$lane=$result" sh -ec "$run"; then
				got=success
			else
				got=failure
			fi
			if [ "$got" != "$want" ]; then
				echo "FAIL required test in $mode mode with $lane=$result: want $want, got $got"
				fail=1
			fi
		done
	done
done
for mode in 'push:true' 'workflow_dispatch:true' 'pull_request:' 'pull_request:unknown'; do
	if env GITHUB_EVENT_NAME="${mode%:*}" DOCS_ONLY="${mode#*:}" CLASSIFICATION=success \
		FIRST=skipped REST=skipped THIRD=skipped POLICY=success sh -ec "$run"; then
		echo "FAIL required test accepted skipped lanes for $mode"
		fail=1
	fi
done

# Exercise the real classifier against tiny Git commits without scheduling CI.
paths_run=$("$YQ" -r '.jobs.changes.steps[] | select(.id == "paths") | .run' "$ci")
(
	cd "$tmp"
	git -c init.defaultBranch=main init -q fixture-repo || exit 1
	cd fixture-repo || exit 1
	git config core.hooksPath /dev/null
	git config user.name "Fixture"
	git config user.email "fixture@example.com"
	printf '%s\n' 'package fixture' >code.go
	git add code.go
	git commit -qm base || exit 1
	base=$(git rev-parse HEAD) || exit 1
	check_paths() {
		want="docs_only=$1 ui=$2" event=$3 expected_base=$4
		shift 4
		git reset -q --hard "$base"
		git clean -qfd
		for changed do
			mkdir -p "$(dirname "$changed")"
			printf x >"$changed"
		done
		git add .
		git commit -qm fixture --allow-empty || exit 1
		actual=$(GITHUB_EVENT_NAME="$event" BASE_SHA="$expected_base" GITHUB_OUTPUT=/dev/stdout bash -e -c "$paths_run" | tr '\n' ' ')
		if [ "$actual" != "$want " ]; then
			echo "FAIL path classifier for $event ($*): expected $want, got $actual"
			exit 1
		fi
	}
	check_paths true false pull_request "$base" README.md docs/guide.md site/sidebar.ts brand/launch.svg
	check_paths false true pull_request "$base" README.md internal/notes.md
	check_paths false false pull_request "$base" site/tools.go
	check_paths false false pull_request "$base" docs/go.mod
	check_paths false true pull_request "$base" docs/diagrams/overview.svg
	check_paths false false pull_request "$base" site/.github/workflows/ci.yml
	check_paths false false pull_request "$base" scripts/README.md
	check_paths false true pull_request "$base" web/static/readme.md
	check_paths false false pull_request "$base" .github/ISSUE_TEMPLATE.md
	check_paths false true pull_request "$base"
	check_paths false true pull_request 0000000000000000000000000000000000000000 README.md
	check_paths false true push "$base" docs/guide.md
	check_paths false true workflow_dispatch "$base" docs/guide.md
	# The browser check: the pages, the server code behind them, and itself.
	for path in web/embed.go internal/server/settings.go internal/api/burst.go internal/store/store.go go.sum \
		cmd/agentsmith/main.go internal/burst/engine.go internal/mcp/mcp.go internal/routing/routing.go \
		internal/analytics/a.go internal/github/client.go internal/cliutil/c.go internal/version/v.go \
		scripts/ui-check/run.mjs scripts/ci-tool.sh .github/workflows/ci.yml; do
		check_paths false true pull_request "$base" README.md "$path"
	done
	check_paths false false pull_request "$base" web/burst_ui_test.go internal/server/settings_test.go internal/burst/engine_test.go cmd/agentsmith/main_test.go \
		internal/agent/agent.go internal/runner/add.go internal/upgrade/env.go internal/service/s.go .github/workflows/pages.yml
	git reset -q --hard "$base"
	git mv code.go docs-code.md
	git commit -qm rename || exit 1
	actual=$(GITHUB_EVENT_NAME=pull_request BASE_SHA="$base" GITHUB_OUTPUT=/dev/stdout bash -e -c "$paths_run" | tr '\n' ' ')
	if [ "$actual" != "docs_only=false ui=false " ]; then
		echo "FAIL docs classifier accepted Go-to-docs rename"
		exit 1
	fi
) || fail=1

expect fail pr-unguarded 'on: pull_request
jobs:
  a:
    runs-on: [self-hosted, agentsmith-ci]'
expect fail pr-second-job-unguarded "on: [pull_request]
jobs:
  a:
    if: $guard
    runs-on: [self-hosted, agentsmith-ci]
  b:
    runs-on: [self-hosted, agentsmith-ci]"
expect fail pr-unguarded-hosted 'on: pull_request
jobs:
  a:
    runs-on: ubuntu-latest'
expect fail pr-other-if "on: pull_request
jobs:
  a:
    if: github.event.pull_request.head.repo.full_name == github.repository
    runs-on: [self-hosted, agentsmith-ci]"
expect fail pr-old-author-association-guard "on: pull_request
jobs:
  a:
    if: $old
    runs-on: [self-hosted, agentsmith-ci]"
expect fail pr-weak-guard "on: pull_request
jobs:
  a:
    if: $weak
    runs-on: [self-hosted, agentsmith-ci]"
expect fail pr-quoted-key '"on": {"pull_request": {}}
jobs: {a: {runs-on: [self-hosted, agentsmith-ci]}}'

# pull_request_target and other events an outsider can trigger.
expect fail pull-request-target "on: pull_request_target
jobs:
  a:
    if: $guard
    runs-on: [self-hosted, agentsmith-ci]"
expect fail pull-request-target-in-list "on: [push, pull_request_target]
jobs:
  a:
    if: $guard
    runs-on: [self-hosted, agentsmith-ci]"
expect fail pull-request-target-in-map "on:
  push:
  pull_request_target:
    types: [opened]
jobs:
  a:
    if: $guard
    runs-on: [self-hosted, agentsmith-ci]"
for e in issue_comment workflow_run pull_request_review pull_request_review_comment workflow_call merge_group discussion; do
	expect fail "trigger-$e" "on: $e
jobs:
  a:
    if: $guard
    runs-on: [self-hosted, agentsmith-ci]"
done
expect fail no-on 'jobs:
  a:
    runs-on: [self-hosted, agentsmith-ci]'

# Every job needs the guard, in every workflow, whatever its runner.
expect ok push-guarded "on:
  push:
    tags: ['v*']
jobs:
  a:
    if: $guard
    runs-on: [self-hosted, agentsmith-release]"
expect fail push-selfhosted-unguarded "on: push
jobs:
  a:
    runs-on: [self-hosted, agentsmith-ci]"
expect fail dispatch-selfhosted-block-list 'on: workflow_dispatch
jobs:
  a:
    runs-on:
      - self-hosted
      - agentsmith-ci'
expect fail selfhosted-string 'on: workflow_dispatch
jobs:
  a:
    runs-on: self-hosted'
expect fail push-hosted-unguarded 'on: push
jobs:
  a:
    runs-on: ubuntu-latest'
expect fail runner-group-map 'on: push
jobs:
  a:
    runs-on:
      group: ci-machines
      labels: [agentsmith-ci]'
expect fail runner-group-map-pr 'on: pull_request
jobs:
  a:
    runs-on: {group: ci-machines, labels: [agentsmith-ci]}'
expect fail runs-on-expression 'on: workflow_dispatch
jobs:
  a:
    runs-on: ${{ inputs.runner }}'
expect fail reusable-call 'on: push
jobs:
  a:
    uses: ./.github/workflows/other.yml'
expect ok reusable-call-guarded "on: push
jobs:
  a:
    if: $guard
    uses: ./.github/workflows/other.yml"
expect fail not-yaml 'on: [unclosed'

# workflow_call is refused everywhere: the ordinary-ci.yml callee that once
# declared it was removed, and that file name gets no special case. Neither
# its old lane guard nor the plain guard makes a callable workflow pass.
ordinary_lane_guard='${{ github.repository == '\''agent-grid/agentsmith'\'' && inputs.lane == '\''test'\'' }}'
for name in ordinary-ci.yml w.yml; do
	for kind in guard lane-guard; do
		if [ "$kind" = guard ]; then g=$guard; else g=$ordinary_lane_guard; fi
		d="$tmp/callee-$kind-$name"
		mkdir -p "$d"
		cat >"$d/$name" <<EOF
on:
  workflow_call:
    inputs:
      lane:
        type: string
        required: true
jobs:
  test:
    if: $g
    runs-on: {group: self-hosted-ci, labels: [general-ci, linux]}
EOF
		if sh "$check" "$d" >/dev/null 2>&1; then
			echo "FAIL workflow-call-$kind-in-$name: want fail, got ok"
			fail=1
		else
			echo "ok   workflow-call-$kind-in-$name"
		fi
	done
done
# The old ordinary-ci.yml lane guard no longer stands in for GUARD.
expect fail ordinary-lane-guard "on: push
jobs:
  test:
    if: $ordinary_lane_guard
    runs-on: {group: self-hosted-ci, labels: [general-ci, linux]}"
expect fail workflow-call-in-map "on:
  push:
  workflow_call:
jobs:
  a:
    if: $guard
    runs-on: [self-hosted, agentsmith-ci]"

# The self-hosted canary was removed: a file named selfhosted-canary.yml gets
# no special case, so the old dispatch-only canary guard is refused there.
canary_guard='${{ (github.event_name != '\''pull_request'\'' || github.event.pull_request.head.repo.full_name == github.repository) && github.event_name == '\''workflow_dispatch'\'' && startsWith(inputs.runner_label, '\''canary-'\'') && inputs.runner_label != '\''canary-'\'' }}'
mkdir -p "$tmp/canary-removed"
cat >"$tmp/canary-removed/selfhosted-canary.yml" <<EOF
name: Self-hosted canary
on:
  workflow_dispatch:
    inputs:
      runner_label:
        required: true
        type: string
permissions: {}
jobs:
  canary:
    if: $canary_guard
    runs-on: [self-hosted, "\${{ inputs.runner_label }}"]
    steps:
      - shell: sh
        run: echo "canary ok"
EOF
if sh "$check" "$tmp/canary-removed" >/dev/null 2>&1; then
	echo "FAIL removed canary guard accepted in selfhosted-canary.yml"
	fail=1
else
	echo "ok   canary-removed"
fi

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
