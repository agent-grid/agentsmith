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

release_test="\${{ github.ref == 'refs/heads/main' && github.event_name == 'workflow_dispatch' && !inputs.sign_runner }}"
release_sign="\${{ github.ref == 'refs/heads/main' && github.event_name == 'workflow_dispatch' && inputs.sign_runner }}"
release_publish="\${{ github.ref == 'refs/heads/main' && github.event_name == 'workflow_dispatch' && inputs.publish }}"
expect ok release-main-dispatch "on: workflow_dispatch
jobs:
  test: {if: \"$release_test\"}
  release: {if: \"$release_publish\"}
  sign: {if: \"$release_sign\"}" release.yml
expect fail release-sign-with-the-others "on: workflow_dispatch
jobs:
  sign: {if: \"$release_publish\"}" release.yml
expect fail release-sign-as-a-test "on: workflow_dispatch
jobs:
  sign: {if: \"$release_test\"}" release.yml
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

# A job that another job lets run or skips needs the plain guard too.
expect fail guard-with-another-condition "on: pull_request
jobs:
  race-server-first:
    if: \${{ (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) && needs.changes.outputs.docs_only != 'true' }}" ci.yml

# A skipped required job can look green. Verify the real job runs after every
# outcome, reads each dependency, and rejects even one missing result.
ci="$here/../.github/workflows/ci.yml"
if ! ALWAYS_GUARD="$always_guard" "$YQ" -e '
	.jobs.test as $job | ($job.steps[] | select(.id == "aggregate")) as $gate | $gate.env as $env
	| [
		($job.if == strenv(ALWAYS_GUARD)),
		(($job.needs | join(" ")) == "race-server-first race-server-rest race-server-third race-server-fourth race-server-fifth race-server-sixth race-server-seventh race-server-eighth policy"),
		(($job.steps | map(select(.id == "aggregate")) | length) == 1),
		($gate.if == "always()"),
		($env.FIRST == "${{ needs.race-server-first.result }}"),
		($env.FIRST_DOCS_ONLY == "${{ needs.race-server-first.outputs.docs_only }}"),
		($env.REST == "${{ needs.race-server-rest.result }}"),
		($env.REST_DOCS_ONLY == "${{ needs.race-server-rest.outputs.docs_only }}"),
		($env.THIRD == "${{ needs.race-server-third.result }}"),
		($env.THIRD_DOCS_ONLY == "${{ needs.race-server-third.outputs.docs_only }}"),
		($env.FOURTH == "${{ needs.race-server-fourth.result }}"),
		($env.FOURTH_DOCS_ONLY == "${{ needs.race-server-fourth.outputs.docs_only }}"),
		($env.FIFTH == "${{ needs.race-server-fifth.result }}"),
		($env.FIFTH_DOCS_ONLY == "${{ needs.race-server-fifth.outputs.docs_only }}"),
		($env.SIXTH == "${{ needs.race-server-sixth.result }}"),
		($env.SIXTH_DOCS_ONLY == "${{ needs.race-server-sixth.outputs.docs_only }}"),
		($env.SEVENTH == "${{ needs.race-server-seventh.result }}"),
		($env.SEVENTH_DOCS_ONLY == "${{ needs.race-server-seventh.outputs.docs_only }}"),
		($env.EIGHTH == "${{ needs.race-server-eighth.result }}"),
		($env.EIGHTH_DOCS_ONLY == "${{ needs.race-server-eighth.outputs.docs_only }}"),
		($env.POLICY == "${{ needs.policy.result }}")
	] | all
' "$ci" >/dev/null; then
	echo "FAIL required test dependencies or guard"
	fail=1
fi
for mapping in race-server-first:first race-server-rest:rest race-server-third:third \
	race-server-fourth:other race-server-fourth:fourth race-server-fifth:fifth race-server-sixth:sixth \
	race-server-seventh:seventh race-server-eighth:store-and-burst race-server-eighth:eighth; do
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
# The packages outside internal/server run two at a time.
for mapping in race-server-fourth:other race-server-eighth:store-and-burst; do
	if ! JOB="${mapping%:*}" LANE="${mapping#*:}" "$YQ" -e '
		.jobs[strenv(JOB)].steps
		| any_c(.run == ("sh scripts/test-go-race.sh " + strenv(LANE)) and .env.GOFLAGS == "-p=2")
	' "$ci" >/dev/null; then
		echo "FAIL ${mapping%:*} must run ${mapping#*:} with two packages at a time"
		fail=1
	fi
done
# Folded jobs retain the formerly separate checks and use only eight heavy
# slots. A race step can run even after an earlier check in that job failed.
if ! "$YQ" -e '
	((.jobs | keys | sort | join(" ")) == "policy race-server-eighth race-server-fifth race-server-first race-server-fourth race-server-rest race-server-seventh race-server-sixth race-server-third test ui")
	and (.jobs."race-server-first".steps | any_c(.name == "build all targets"))
	and (.jobs."race-server-sixth".steps | any_c(.name == "windows build and vet"))
	and (.jobs."race-server-seventh".steps | any_c(.run == "go test ./internal/serverupdate"))
	and (.jobs."race-server-rest".steps | any_c(.name == "goreleaser snapshot"))
	and (.jobs."race-server-rest".steps | any_c(.name == "release layout and install"))
' "$ci" >/dev/null; then
	echo "FAIL folded jobs or preserved build checks"
	fail=1
fi
for mapping in race-server-first:first race-server-rest:rest race-server-third:third race-server-fourth:fourth race-server-fifth:fifth race-server-sixth:sixth \
	race-server-seventh:seventh race-server-eighth:eighth; do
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
# No job waits for another one but the required gate. Each heavy job and ui
# classifies the pull request itself, all with the same step, and every later
# step that builds or tests is skipped when there is nothing to check. The race
# steps are skipped with setup-go, whose success they need (checked above).
paths_run=$("$YQ" -r '.jobs."race-server-first".steps[] | select(.id == "paths") | .run' "$ci")
# Policy checks every run, so only the race lane script's own tests have a
# condition there.
policy_steps=$("$YQ" -r 'explode(.) | .jobs.policy.steps | .[] | select(has("if")) | .name + ": " + .if' "$ci")
if [ "$policy_steps" != "race lane routing tests: steps.changes.outputs.run == 'true'
race lane planner tests: steps.changes.outputs.run == 'false'
Report job resource samples: always()" ]; then
	echo "FAIL policy steps with a condition: $policy_steps"
	fail=1
fi
# A step or job that may fail would leave the required gate green. Only the
# resource sampling, which checks nothing, may.
tolerant=$("$YQ" -r '.jobs | to_entries | .[] | select(.value | has("continue-on-error")) | "job " + .key' "$ci")
tolerant="${tolerant:+$tolerant
}$("$YQ" -r '
	explode(.) | .jobs[].steps[] | select(has("continue-on-error")) | .name // .uses // .run' "$ci" | sort -u)"
if [ "$tolerant" != "Report job resource samples
Start job resource sampling" ]; then
	echo "FAIL ci.yml has continue-on-error elsewhere: $tolerant"
	fail=1
fi
# The browser check has no id on its Go setup, so look for the step itself.
if ! "$YQ" -e '.jobs.ui.steps | any_c((.uses // "") | test("^actions/setup-go@"))' "$ci" >/dev/null; then
	echo "FAIL ui must set up its Go version"
	fail=1
fi
waiting=$("$YQ" -r '.jobs | to_entries | .[] | select(.value | has("needs")) | .key' "$ci")
if [ "$waiting" != test ]; then
	echo "FAIL only the required gate may wait for other jobs, got: $waiting"
	fail=1
fi
for job in race-server-first race-server-rest race-server-third race-server-fourth race-server-fifth race-server-sixth race-server-seventh race-server-eighth ui; do
	unconditional=$(JOB="$job" "$YQ" -r '
		explode(.) | .jobs[strenv(JOB)].steps | .[] | select(has("if") | not) | .name // .uses // .run' "$ci" | sed 's/@.*//' | tr '\n' ',')
	want='Start job resource sampling,actions/checkout,Classify the changes,'
	[ "$job" != ui ] || want='Start job resource sampling,empty the workspace and make a new home,actions/checkout,Classify the changes,'
	if [ "$unconditional" != "$want" ]; then
		echo "FAIL $job steps without a condition: want $want got $unconditional"
		fail=1
	fi
	paths_step=$(JOB="$job" "$YQ" -r '
		explode(.) | .jobs[strenv(JOB)].steps | .[] | select(.id == "paths") | .run' "$ci")
	if [ -z "$paths_step" ] || [ "$paths_step" != "$paths_run" ]; then
		echo "FAIL $job does not classify the pull request like the others"
		fail=1
	fi
	reported=$(JOB="$job" "$YQ" -r '.jobs[strenv(JOB)].outputs.docs_only' "$ci")
	if [ "$job" != ui ] && [ "$reported" != '${{ steps.paths.outputs.docs_only }}' ]; then
		echo "FAIL $job does not report what it found to the gate"
		fail=1
	fi
	# The rest runs unless there is nothing to check. A wrong condition would
	# skip tests while the job, and with it the required gate, stays green. So
	# every step with another condition is listed here, in order.
	usual="steps.paths.outputs.docs_only != 'true'"
	[ "$job" != ui ] || usual="steps.paths.outputs.ui != 'false'"
	lane=${job#race-server-}
	race="sh scripts/test-go-race.sh $lane: \${{ !cancelled() && steps.checkout.outcome == 'success' && steps.setup_go.outcome == 'success' }}
remove Node: always()
Upload $lane shard timings: \${{ !cancelled() }}
Report job resource samples: always()"
	case "$job" in
		race-server-rest) want="goreleaser snapshot: steps.changes.outputs.run == 'true'
release layout and install: steps.changes.outputs.run == 'true'
clean the workspace: always() && steps.changes.outputs.run == 'true'
$race" ;;
		ui) want="upload the screenshots: always() && steps.paths.outputs.ui == 'true'
Report job resource samples: always()
remove everything built and fetched: always()" ;;
		*) want=$race ;;
	esac
	got=$(JOB="$job" USUAL="$usual" "$YQ" -r '
		explode(.) | .jobs[strenv(JOB)].steps | .[] | select(has("if") and .if != strenv(USUAL))
		| (.name // .uses // .run) + ": " + .if' "$ci")
	if [ "$got" != "$want" ]; then
		echo "FAIL $job steps with another condition: want $want got $got"
		fail=1
	fi
	# The conditions name other steps by their id. One that no step has is
	# empty, which would skip a step or never skip it.
	ids=$(JOB="$job" "$YQ" -r '
		explode(.) | .jobs[strenv(JOB)].steps | .[] | select(has("id")) | .id + "=" + (.uses // .name)' "$ci" | sed 's/@.*//' | tr '\n' ' ')
	want='checkout=actions/checkout paths=Classify the changes setup_go=actions/setup-go '
	case "$job" in
		race-server-rest) want="${want}changes=release files changed " ;;
		ui) want='paths=Classify the changes ' ;;
	esac
	if [ "$ids" != "$want" ]; then
		echo "FAIL $job step ids: want $want got $ids"
		fail=1
	fi
	# The classification compares the merge commit with its first parent.
	depth=$(JOB="$job" "$YQ" -r '
		explode(.) | .jobs[strenv(JOB)].steps | .[] | select((.uses // "") | test("^actions/checkout@")) | .with."fetch-depth"' "$ci")
	case "$depth" in
		0 | 2) ;;
		*)
			echo "FAIL $job checks out without the pull request's base: fetch-depth $depth"
			fail=1
			;;
	esac
done
run=$("$YQ" -r '.jobs.test.steps[] | select(.id == "aggregate") | .run' "$ci")
gate() { # gate EVENT DOCS_ONLY [NAME=VALUE...]
	event=$1 docs=$2
	shift 2
	env GITHUB_EVENT_NAME="$event" FIRST=success REST=success THIRD=success FOURTH=success FIFTH=success SIXTH=success SEVENTH=success EIGHTH=success POLICY=success \
		FIRST_DOCS_ONLY="$docs" REST_DOCS_ONLY="$docs" THIRD_DOCS_ONLY="$docs" FOURTH_DOCS_ONLY="$docs" FIFTH_DOCS_ONLY="$docs" SIXTH_DOCS_ONLY="$docs" SEVENTH_DOCS_ONLY="$docs" EIGHTH_DOCS_ONLY="$docs" \
		"$@" sh -ec "$run"
}
for docs in true false; do
	if ! gate pull_request "$docs"; then
		echo "FAIL required test refuses a good pull request with docs_only=$docs"
		fail=1
	fi
	for lane in FIRST REST THIRD FOURTH FIFTH SIXTH SEVENTH EIGHTH POLICY; do
		for result in failure skipped cancelled ''; do
			if gate pull_request "$docs" "$lane=$result"; then
				echo "FAIL required test accepted $lane=$result with docs_only=$docs"
				fail=1
			fi
		done
	done
	# One heavy job that disagrees, or says nothing, about what changed.
	for lane in FIRST REST THIRD FOURTH FIFTH SIXTH SEVENTH EIGHTH; do
		for other in true false ''; do
			[ "$other" != "$docs" ] || continue
			if gate pull_request "$docs" "${lane}_DOCS_ONLY=$other"; then
				echo "FAIL required test accepted docs_only=$docs with $lane saying '$other'"
				fail=1
			fi
		done
	done
done
for event in push workflow_dispatch schedule; do
	if ! gate "$event" false; then
		echo "FAIL required test refuses a good $event run"
		fail=1
	fi
	if gate "$event" true; then
		echo "FAIL required test accepted untested heavy jobs on $event"
		fail=1
	fi
done
for docs in '' unknown; do
	if gate pull_request "$docs"; then
		echo "FAIL required test accepted docs_only='$docs'"
		fail=1
	fi
done

# The release snapshot and the lane script's own tests may be left out only when
# a push or a pull request changed none of the files they cover.
(
	cd "$tmp"
	git -c init.defaultBranch=main init -q changes-repo || exit 1
	cd changes-repo || exit 1
	git config core.hooksPath /dev/null
	git config user.name "Fixture"
	git config user.email "fixture@example.com"
	git commit -qm root --allow-empty || exit 1
	check_changes() { # check_changes JOB WANT EVENT BASE [CHANGED_FILE]
		step=$(JOB="$1" "$YQ" -r '.jobs[strenv(JOB)].steps[] | select(.id == "changes") | .run' "$ci")
		actual=$(EVENT_NAME="$3" BASE_SHA="$4" GITHUB_OUTPUT="$tmp/changes-output" bash -e -c "
			: >\"\$GITHUB_OUTPUT\"
			$step" >/dev/null && cat "$tmp/changes-output")
		if [ "$actual" != "run=$2" ]; then
			echo "FAIL $1 on $3 after ${5:-no change}: expected run=$2, got $actual"
			exit 1
		fi
	}
	for job in race-server-rest policy; do
		if [ "$(JOB="$job" "$YQ" -r '.jobs[strenv(JOB)].steps[] | select(.id == "changes") | .env | .EVENT_NAME + " " + .BASE_SHA' "$ci")" != \
			'${{ github.event_name }} ${{ github.event.pull_request.base.sha || github.event.before }}' ]; then
			echo "FAIL $job compares with the wrong commit"
			exit 1
		fi
		covered='.github/workflows/ci.yml go.mod'
		case "$job" in
		race-server-rest) covered="$covered .goreleaser.yaml Makefile packaging/README.md scripts/install.sh scripts/install.ps1
			scripts/check-release.sh scripts/check-go-toolchain.sh scripts/ci-tool.sh LICENSE THIRD_PARTY_NOTICES.md README.md
			.github/workflows/release.yml" ;;
		policy) covered="$covered scripts/test-go-race.sh scripts/test-go-race_test.sh scripts/server-race-shards.go
			scripts/server-race-shards_test.go scripts/race-test-timings.go
			scripts/regenerate-server-race-weights.py" ;;
		esac
		for changed in $covered internal/server/server.go; do
			want=true
			[ "$changed" != internal/server/server.go ] || want=false
			mkdir -p "$(dirname "$changed")"
			echo "$job" >"$changed"
			git add . && git commit -qm add || exit 1
			before=$(git rev-parse HEAD^)
			git rm -q "$changed" && git commit -qm remove || exit 1
			for event in push pull_request; do
				# First the commit that removes the file, then the one that adds it.
				check_changes "$job" "$want" "$event" "$(git rev-parse HEAD^)" "$changed"
				git checkout -q HEAD^ && check_changes "$job" "$want" "$event" "$before" "$changed"
				git checkout -q main
			done
		done
		for event in push pull_request; do
			check_changes "$job" true "$event" 0000000000000000000000000000000000000000
			check_changes "$job" true "$event" ''
		done
		for event in schedule workflow_dispatch; do
			check_changes "$job" true "$event" ''
		done
	done
) || fail=1

# Exercise the real classifier against tiny Git commits without scheduling CI.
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
