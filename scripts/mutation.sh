#!/bin/sh
# Usage: mutation.sh <minimum efficacy> <package path> [regular expression of files to skip]
# Runs mutation testing, and fails if mutants survive or too many time out unevaluated.
set -u
threshold=$1
path=$2
exclude=${3:-}
# With GROUP set, a package outside that group is skipped, so CI can test each group in its own job.
if [ -n "${GROUP:-}" ] && [ "$(./scripts/group.sh of "$path")" != "$GROUP" ]; then
	exit 0
fi
# More than this share of timed-out mutants means the score isn't meaningful.
max_timeout_percent=20

output=$(GOFLAGS=-count=1 go run github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0 unleash \
	--workers 2 --timeout-coefficient 30 --threshold-efficacy "$threshold" ${exclude:+--exclude-files "$exclude"} "$path" 2>&1)
status=$?
printf '%s\n' "$output" | grep -E 'LIVED|TIMED OUT|Killed:|Timed out:|efficacy'
[ "$status" -eq 0 ] || { echo "mutation: $path is below $threshold% efficacy"; exit 1; }

killed=$(printf '%s\n' "$output" | sed -n 's/^Killed: \([0-9]*\),.*/\1/p')
lived=$(printf '%s\n' "$output" | sed -n 's/^Killed: [0-9]*, Lived: \([0-9]*\),.*/\1/p')
timed=$(printf '%s\n' "$output" | sed -n 's/^Timed out: \([0-9]*\),.*/\1/p')
total=$((killed + lived + timed))
if [ "$total" -eq 0 ] || [ $((timed * 100)) -gt $((total * max_timeout_percent)) ]; then
	echo "mutation: $timed of $total mutants in $path timed out, so the score isn't meaningful"
	exit 1
fi
