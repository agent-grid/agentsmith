#!/bin/sh
# Of a draft that is never merged: each race lane runs its share of the
# counter-checks for #974 (scripts/counter.go) instead of its tests.
set -eu
if [ "$1" = other ] || [ "$1" = store-and-burst ]; then
	echo "the tests of the other packages are not run here"
	exit 0
fi
exec go run scripts/counter.go "$1"
