#!/bin/sh
# Usage: fuzz.sh <fuzz target> <package>
# Fuzzes one target for FUZZTIME (20s by default). With GROUP set, a target outside that
# group is skipped, so CI can fuzz each group in its own job.
set -eu
target=$1
pkg=$2
if [ -n "${GROUP:-}" ] && [ "$(./scripts/group.sh of "$pkg")" != "$GROUP" ]; then
	exit 0
fi
go test -run='^$' -fuzz="^$target\$" -fuzztime="${FUZZTIME:-20s}" "$pkg"
