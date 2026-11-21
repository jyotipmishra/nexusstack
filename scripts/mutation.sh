#!/bin/sh
# Usage: mutation.sh <minimum efficacy> <package path> [regular expression of files to skip]
# Runs mutation testing, and fails if mutants survive or too many time out unevaluated.
# With SHARD set to i/n, only the i-th of n parts of the files is mutated, so CI can split a
# large group across parallel jobs. Files are shared out by size, largest first.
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

shard=${SHARD:-1/1}
if [ "${shard#*/}" -gt 1 ]; then
	# Each file goes to the part with the least code so far; the others are skipped here.
	others=$(find "$path" -name '*.go' ! -name '*_test.go' | sed "s|^$path/||" | grep -Ev "${exclude:-^$}" |
		while read -r file; do echo "$(wc -c <"$path/$file") $file"; done | sort -k1,1nr -k2,2 |
		awk -v me="${shard%/*}" -v n="${shard#*/}" '
			{ best = 1; for (i = 2; i <= n; i++) if (load[i] < load[best]) best = i; load[best] += $1 }
			best != me { print $2 }
			best == me { mine++ }
			END { if (!mine) print "-" }')
	if printf '%s\n' "$others" | grep -qx -- -; then
		exit 0 # This part has no files from this package.
	fi
	skip=$(printf '%s\n' "$others" | sed -e 's/[.]/\\./g' -e 's#^#(^|/)#' -e 's#$#$#' | paste -sd'|' -)
	exclude=${exclude:+$exclude|}$skip
fi

# Results are printed as each mutant finishes, so a job stopped by its time limit still shows
# which mutants were slow.
log=$(mktemp)
trap 'rm -f "$log" "$log.status"' EXIT
{
	GOFLAGS=-count=1 go run github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0 unleash \
		--workers 2 --timeout-coefficient 30 --threshold-efficacy "$threshold" ${exclude:+--exclude-files "$exclude"} "$path" 2>&1
	echo $? >"$log.status"
} | tee "$log" | grep --line-buffered -E 'LIVED|TIMED OUT|Killed:|Timed out:|efficacy'
status=$(cat "$log.status")
output=$(cat "$log")
[ "$status" -eq 0 ] || { echo "mutation: $path is below $threshold% efficacy"; exit 1; }

killed=$(printf '%s\n' "$output" | sed -n 's/^Killed: \([0-9]*\),.*/\1/p')
lived=$(printf '%s\n' "$output" | sed -n 's/^Killed: [0-9]*, Lived: \([0-9]*\),.*/\1/p')
timed=$(printf '%s\n' "$output" | sed -n 's/^Timed out: \([0-9]*\),.*/\1/p')
total=$((killed + lived + timed))
if [ "$total" -eq 0 ] && [ "${shard#*/}" -gt 1 ]; then
	exit 0 # This part's files have nothing to mutate.
fi
if [ "$total" -eq 0 ] || [ $((timed * 100)) -gt $((total * max_timeout_percent)) ]; then
	echo "mutation: $timed of $total mutants in $path timed out, so the score isn't meaningful"
	exit 1
fi
