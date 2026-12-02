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

guard='${{ github.event_name != '\''pull_request'\'' || (github.event.pull_request.head.repo.full_name == github.repository && contains(fromJSON('\''["OWNER","MEMBER","COLLABORATOR"]'\''), github.event.pull_request.author_association)) }}'
# A guard that differs in any way, even only by an extra allowed role, fails.
loose=$(printf '%s' "$guard" | sed 's/"COLLABORATOR"/"COLLABORATOR","CONTRIBUTOR"/')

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
expect fail pr-loose-guard "on: pull_request
jobs:
  a:
    if: $loose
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

# Self-hosted jobs need the guard even when no pull request triggers them.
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
expect ok push-hosted-unguarded 'on: push
jobs:
  a:
    runs-on: ubuntu-latest'
expect fail not-yaml 'on: [unclosed'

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
