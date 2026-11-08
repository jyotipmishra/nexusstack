#!/bin/sh
# Splits the work into groups that CI runs in parallel: "core" for everything shared,
# "e2e" for the end-to-end tests, and one group per service folder. Adding a service
# folder adds its group; nothing here needs editing.
#
# Usage:
#   group.sh of <package>      The group a package belongs to.
#   group.sh packages <group>  The packages whose tests belong to a group.
#   group.sh plan              JSON for CI: the groups with tests, mutation targets and fuzz targets.
#                              A group with a lot of code to mutate is split into parts.
#   group.sh test <group>      Runs a group's tests, writing coverage data to cov/<group>.
set -eu
module=github.com/jyotipmishra/nexusstack

group_of() {
	pkg=${1#./}
	case $pkg in
	providers/aws/services/*)
		rest=${pkg#providers/aws/services/}
		echo "${rest%%/*}"
		;;
	test/e2e | test/e2e/*) echo e2e ;;
	*) echo core ;;
	esac
}

services() {
	for dir in providers/aws/services/*/; do
		basename "$dir"
	done
}

packages() {
	case $1 in
	e2e) echo ./test/e2e ;;
	core)
		go list ./... | sed "s|^$module|.|" | while read -r pkg; do
			[ "$(group_of "$pkg")" = core ] && echo "$pkg"
		done
		;;
	*)
		[ -d "providers/aws/services/$1" ] || { echo "no such group: $1" >&2; exit 1; }
		echo "./providers/aws/services/$1/..."
		;;
	esac
}

# json_list prints its arguments as a JSON array of strings.
json_list() {
	printf '['
	sep=''
	for item in "$@"; do
		printf '%s"%s"' "$sep" "$item"
		sep=','
	done
	printf ']'
}

# groups_in lists the distinct groups of the packages that Makefile lines matching a pattern
# name in their last field that looks like a package.
groups_in() {
	grep -E "$1" Makefile | grep -oE '\./[A-Za-z0-9_/.-]+' | grep -v '^\./scripts/' | while read -r pkg; do
		group_of "$pkg"
	done | sort -u
}

# Mutation testing a group takes time in proportion to its code, so a group gets one part
# per this many bytes of non-test, non-generated Go.
mutation_bytes_per_part=65536

# parts prints how many parallel parts a group's mutation testing is split into.
parts() {
	case $1 in
	core) root=. ;;
	*) root=providers/aws/services/$1 ;;
	esac
	bytes=$(find "$root" -name '*.go' ! -name '*_test.go' ! -path '*/api/*' ! -path './providers/aws/services/*' ! -path './test/*' ! -path './ui/*' -exec cat {} + | wc -c)
	echo $(((bytes + mutation_bytes_per_part - 1) / mutation_bytes_per_part))
}

# mutation_jobs prints the mutation matrix: one {"group", "shard"} entry per part of each group.
mutation_jobs() {
	printf '['
	sep=''
	for group in $(groups_in 'scripts/mutation\.sh'); do
		n=$(parts "$group")
		i=1
		while [ "$i" -le "$n" ]; do
			printf '%s{"group":"%s","shard":"%s/%s"}' "$sep" "$group" "$i" "$n"
			sep=','
			i=$((i + 1))
		done
	done
	printf ']'
}

case ${1:-} in
of) group_of "$2" ;;
packages) packages "$2" ;;
plan)
	# shellcheck disable=SC2046 # The lists are words by design.
	printf '{"tests":%s,"mutation":%s,"fuzz":%s}\n' \
		"$(json_list core e2e $(services))" \
		"$(mutation_jobs)" \
		"$(json_list $(groups_in 'scripts/fuzz\.sh'))"
	;;
test)
	group=$2
	rm -rf "cov/$group" && mkdir -p "cov/$group/unit" "cov/$group/e2e"
	# shellcheck disable=SC2046 # The package list is words by design.
	NEXUS_E2E_COVERDIR="$PWD/cov/$group/e2e" go test -race -covermode=atomic -coverpkg="$module/..." \
		$(packages "$group") -args -test.gocoverdir="$PWD/cov/$group/unit"
	;;
*)
	echo "usage: group.sh of <package> | packages <group> | plan | test <group>" >&2
	exit 2
	;;
esac
