#!/bin/sh
# Tests scripts/render-diagrams.sh without Node or Chromium: a fake npx, first
# on PATH, writes one SVG per mermaid block, good or bad. Each case runs on a
# scratch copy of the working tree, so the real docs/diagrams/ is never
# touched.
#
#   sh scripts/render-diagrams_test.sh
#
# Needs Go, perl and rsync.
#   bad:  a set with one rejected diagram per theme fails the run and leaves
#         docs/diagrams/ byte-identical; go build ./... still works.
#   good: a passing set replaces docs/diagrams/ (same names, new content).

set -eu

root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/agentsmith-render-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
fails=0

# Fake mermaid-cli: npx -y @mermaid-js/mermaid-cli@V --quiet -i IN -o OUT -c CFG -b BG
mkdir -p "$work/bin"
cat >"$work/bin/npx" <<'EOF'
#!/bin/sh
in="" out=""
while [ $# -gt 0 ]; do
	case $1 in
	-i) in=$2; shift ;;
	-o) out=$2; shift ;;
	esac
	shift
done
n=$(grep -c '^```mermaid' "$in")
dir=$(dirname "$out")
i=1
while [ "$i" -le "$n" ]; do
	extra=""
	if [ "$FAKE_MMDC_MODE" = bad ] && [ "$i" -eq 3 ]; then extra='<rect onload ="alert(1)"/>'; fi
	printf '<svg xmlns="http://www.w3.org/2000/svg" width="100%%" style="max-width: 20px; background-color: white;" viewBox="0 0 20 10"><rect width="1" height="1"/>%s<text>fake %s</text></svg>\n' "$extra" "$i" >"$dir/doc-$i.svg"
	i=$((i + 1))
done
EOF
chmod 0755 "$work/bin/npx"

sums() { (cd "$1/docs/diagrams" && ls && cat ./*.svg) | cksum; }

scratch() { # name → path of a fresh copy of the working tree
	rsync -a --exclude .git --exclude .agent-grid --exclude codedb.snapshot "$root"/ "$work/$1"/
	echo "$work/$1"
}

check() { # description, condition
	if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; fails=$((fails + 1)); fi
}

# bad: the run fails, docs/diagrams/ is untouched, the module still builds.
dir=$(scratch bad)
before=$(sums "$dir")
rc=0
PATH="$work/bin:$PATH" FAKE_MMDC_MODE=bad bash "$dir/scripts/render-diagrams.sh" >"$work/bad.log" 2>&1 || rc=$?
check "bad set: the run fails" '[ "$rc" -ne 0 ]'
check "bad set: the failure names the check" 'grep -q "docs/diagrams/ is unchanged" "$work/bad.log" && grep -q "event handler attribute" "$work/bad.log"'
check "bad set: docs/diagrams/ is unchanged" '[ "$(sums "$dir")" = "$before" ]'
check "bad set: go build ./... still works" '(cd "$dir" && go build ./...)'

# good: the new set replaces the old one.
dir=$(scratch good)
before=$(sums "$dir")
count=$(ls "$dir"/docs/diagrams/*.svg | wc -l)
rc=0
PATH="$work/bin:$PATH" FAKE_MMDC_MODE=good bash "$dir/scripts/render-diagrams.sh" >"$work/good.log" 2>&1 || rc=$?
check "good set: the run succeeds" '[ "$rc" -eq 0 ]'
check "good set: docs/diagrams/ is replaced" '[ "$(sums "$dir")" != "$before" ] && grep -q "fake 3" "$dir/docs/diagrams/03-agent-tick.light.svg"'
check "good set: same file count" '[ "$(ls "$dir"/docs/diagrams/*.svg | wc -l)" -eq "$count" ]'
check "good set: go build ./... still works" '(cd "$dir" && go build ./...)'

# readonly: a protected SVG in the old set does not stop the swap, and the
# new set is complete.
dir=$(scratch readonly)
chmod 0444 "$dir/docs/diagrams/01-architecture.light.svg"
count=$(ls "$dir"/docs/diagrams/*.svg | wc -l)
rc=0
PATH="$work/bin:$PATH" FAKE_MMDC_MODE=good bash "$dir/scripts/render-diagrams.sh" >"$work/readonly.log" 2>&1 || rc=$?
check "readonly file: the run succeeds" '[ "$rc" -eq 0 ]'
check "readonly file: the new set is complete" '[ "$(ls "$dir"/docs/diagrams/*.svg | wc -l)" -eq "$count" ] && grep -q "fake 3" "$dir/docs/diagrams/03-agent-tick.light.svg"'
check "readonly file: go build ./... still works" '(cd "$dir" && go build ./...)'

# unpublishable: docs/ is not writable, so publishing fails; the old set
# stays complete and byte-identical.
dir=$(scratch unpublishable)
before=$(sums "$dir")
chmod 0555 "$dir/docs"
rc=0
PATH="$work/bin:$PATH" FAKE_MMDC_MODE=good bash "$dir/scripts/render-diagrams.sh" >"$work/unpub.log" 2>&1 || rc=$?
chmod 0755 "$dir/docs"
check "unpublishable: the run fails" '[ "$rc" -ne 0 ]'
check "unpublishable: docs/diagrams/ is unchanged" '[ "$(sums "$dir")" = "$before" ]'
check "unpublishable: go build ./... still works" '(cd "$dir" && go build ./...)'

# second rename fails: the old set has been moved aside, so the rollback must
# put it back, complete and byte-identical, with no leftovers.
mkdir -p "$work/failmv"
cat >"$work/failmv/mv" <<'MV'
#!/bin/sh
case "$1" in *.diagrams.new.*) echo "fake mv: refusing $1" >&2; exit 1 ;; esac
exec /bin/mv "$@"
MV
chmod 0755 "$work/failmv/mv"
dir=$(scratch failmv)
before=$(sums "$dir")
rc=0
PATH="$work/failmv:$work/bin:$PATH" FAKE_MMDC_MODE=good bash "$dir/scripts/render-diagrams.sh" >"$work/failmv.log" 2>&1 || rc=$?
check "second rename fails: the run fails" '[ "$rc" -ne 0 ]'
check "second rename fails: docs/diagrams/ is restored unchanged" '[ "$(sums "$dir")" = "$before" ]'
check "second rename fails: no leftover folders" '[ -z "$(ls -a "$dir/docs" | grep "^\.diagrams")" ]'
check "second rename fails: go build ./... still works" '(cd "$dir" && go build ./...)'

# SIGTERM between the two renames: the exit trap restores the old set.
mkdir -p "$work/termmv"
cat >"$work/termmv/mv" <<'MV'
#!/bin/sh
case "$1" in *.diagrams.new.*) kill -TERM "$PPID"; sleep 1; exit 1 ;; esac
exec /bin/mv "$@"
MV
chmod 0755 "$work/termmv/mv"
dir=$(scratch termmv)
before=$(sums "$dir")
rc=0
PATH="$work/termmv:$work/bin:$PATH" FAKE_MMDC_MODE=good bash "$dir/scripts/render-diagrams.sh" >"$work/termmv.log" 2>&1 || rc=$?
check "SIGTERM mid-publish: the run fails" '[ "$rc" -ne 0 ]'
check "SIGTERM mid-publish: docs/diagrams/ is restored unchanged" '[ "$(sums "$dir")" = "$before" ]'
check "SIGTERM mid-publish: no leftover folders" '[ -z "$(ls -a "$dir/docs" | grep "^\.diagrams")" ]'

if [ "$fails" -ne 0 ]; then
	echo "--- bad.log"; cat "$work/bad.log"
	echo "--- good.log"; cat "$work/good.log"
	exit 1
fi
echo "render-diagrams_test: all cases passed"
