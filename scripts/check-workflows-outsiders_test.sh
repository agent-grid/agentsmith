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

expect() { # expect ok|fail NAME YAML
	want=$1 name=$2
	d="$tmp/$name"
	mkdir -p "$d"
	printf '%s\n' "$3" >"$d/w.yml"
	if sh "$check" "$d" >/dev/null 2>&1; then got=ok; else got=fail; fi
	if [ "$got" != "$want" ]; then
		echo "FAIL $name: want $want, got $got"
		fail=1
	else
		echo "ok   $name"
	fi
}

guard='${{ github.event_name != '\''pull_request'\'' || github.event.pull_request.head.repo.full_name == github.repository }}'
# A guard that differs in any way fails. The earlier form that also required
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

# Only the staged ordinary callee can declare workflow_call, and its guard
# cannot be replaced by the less restrictive caller guard.
mkdir -p "$tmp/callee"
ordinary="$here/../.github/workflows/ordinary-ci.yml"
cp "$ordinary" "$tmp/callee/ordinary-ci.yml"
sh "$check" "$tmp/callee" >/dev/null
awk '{ print } /^on:$/ { print "  push:" }' "$ordinary" >"$tmp/callee/ordinary-ci.yml"
if sh "$check" "$tmp/callee" >/dev/null 2>&1; then
	echo "FAIL ordinary-ci accepted an additional push trigger"
	fail=1
fi
sed 's/github.event.pull_request.head.repo.full_name == github.repository/true/' "$ordinary" >"$tmp/callee/ordinary-ci.yml"
if sh "$check" "$tmp/callee" >/dev/null 2>&1; then
	echo "FAIL ordinary-ci accepted a weaker PR guard"
	fail=1
fi

# Check the exact caller/ref mapping and the job keys used by the host guard.
for mutation in wrong-caller wrong-lane wrong-job weaker-base wrong-pr-ref wrong-base-ref missing-tag-dispatch; do
	case "$mutation" in
	wrong-caller) sed 's@/ci.yml@@g' "$ordinary" ;;
	wrong-lane) sed "s/inputs.lane == 'test'/inputs.lane == 'policy'/" "$ordinary" ;;
	wrong-job) sed 's/^  test:$/  ordinary:/' "$ordinary" ;;
	weaker-base) sed 's/github.event.pull_request.base.repo.full_name == github.repository/true/' "$ordinary" ;;
	wrong-pr-ref) sed 's@refs/pull/{0}/merge@refs/pull/{0}/head@' "$ordinary" ;;
	wrong-base-ref) sed 's/github.event.pull_request.base.ref/github.event.pull_request.head.ref/' "$ordinary" ;;
	missing-tag-dispatch) sed "s@ || startsWith(github.ref, 'refs/tags/')@@" "$ordinary" ;;
	esac >"$tmp/callee/ordinary-ci.yml"
	if sh "$check" "$tmp/callee" >/dev/null 2>&1; then
		echo "FAIL ordinary-ci accepted $mutation"
		fail=1
	fi
done

# The dispatch-only canary must keep its narrow input, runner and job contract.
canary="$here/../.github/workflows/selfhosted-canary.yml"
mkdir -p "$tmp/canary"
cp "$canary" "$tmp/canary/selfhosted-canary.yml"
sh "$check" "$tmp/canary" >/dev/null
awk '{ print } /^  canary:$/ { print "    permissions: {}" }' "$canary" >"$tmp/canary/selfhosted-canary.yml"
sh "$check" "$tmp/canary" >/dev/null

for mutation in extra-trigger loose-input extra-input broader-selector namespace privileged-role write-token \
	job-write-token checkout secret-interpolation direct-input \
	workflow-env job-env workflow-defaults job-defaults step-env step-shell step-if; do
	case "$mutation" in
	extra-trigger) awk '{ print } /^on:$/ { print "  push:" }' "$canary" ;;
	loose-input) sed 's/required: true/required: false/' "$canary" ;;
	extra-input) awk '{ print } /        type: string/ { print "      extra:"; print "        type: string" }' "$canary" ;;
	broader-selector) sed 's/runs-on:.*/runs-on: [self-hosted, agentsmith-ci]/' "$canary" ;;
	namespace) sed "s/startsWith(inputs.runner_label, 'canary-')/true/" "$canary" ;;
	privileged-role) sed "s/!contains(inputs.runner_label, 'deploy')/true/" "$canary" ;;
	write-token) sed 's/permissions: {}/permissions: {contents: write}/' "$canary" ;;
	job-write-token) awk '{ print } /^  canary:$/ { print "    permissions: {contents: write}" }' "$canary" ;;
	checkout) awk '{ print } /^    steps:$/ { print "      - uses: actions/checkout@v7" }' "$canary" ;;
	secret-interpolation) sed 's/run: echo "canary ok"/run: echo "${{ secrets.CANARY_TEST_SECRET }}"/' "$canary" ;;
	direct-input) sed 's/run: echo "canary ok"/run: echo "${{ inputs.runner_label }}"/' "$canary" ;;
	workflow-env) awk '{ print } /^permissions: / { print "env: {BASH_ENV: example.sh}" }' "$canary" ;;
	job-env) awk '{ print } /^  canary:$/ { print "    env: {PATH: /example/bin}" }' "$canary" ;;
	workflow-defaults) awk '{ print } /^permissions: / { print "defaults: {run: {working-directory: example}}" }' "$canary" ;;
	job-defaults) awk '{ print } /^  canary:$/ { print "    defaults: {run: {working-directory: example}}" }' "$canary" ;;
	step-env) awk '{ print } /^      - name: Canary$/ { print "        env: {PATH: /example/bin}" }' "$canary" ;;
	step-shell) sed 's/        shell: sh/        shell: bash/' "$canary" ;;
	step-if) awk '{ print } /^      - name: Canary$/ { print "        if: false" }' "$canary" ;;
	esac >"$tmp/canary/selfhosted-canary.yml"
	if sh "$check" "$tmp/canary" >/dev/null 2>&1; then
		echo "FAIL targeted canary accepted $mutation"
		fail=1
	else
		echo "ok   targeted-canary-$mutation"
	fi
done

# The protected canary guard is scoped to its exact file.
mkdir -p "$tmp/canary-wrong-file"
cp "$canary" "$tmp/canary-wrong-file/w.yml"
if sh "$check" "$tmp/canary-wrong-file" >/dev/null 2>&1; then
	echo "FAIL targeted canary guard accepted in another workflow"
	fail=1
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
