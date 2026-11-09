#!/bin/sh
# Runs on this machine the checks CI runs for this branch, so a push is already known to
# pass. Like CI, it mutation-tests and fuzzes only the groups the branch changes, compared
# with origin/main and including uncommitted files. Tests and the 100% coverage gate always
# cover everything.
#
# Usage: ci-local.sh
#   BASE=<ref>     compare with another branch than origin/main
#   ALL=1          mutation-test and fuzz every group, as the nightly run does
#   FUZZTIME=<d>   how long to fuzz each target (20s, as on pull requests)
#   NO_DOCKER=1    skip the Docker image check, which needs Docker running
#   QUICK=1        skip mutation testing and fuzzing, the slow checks, while building a
#                  batch of changes. Run without it before pushing: CI runs them.
set -eu
cd "$(dirname "$0")/.."

started=$(date +%s)
step() { printf '\n==> %s\n' "$1"; }
fail() {
	printf '\nFAILED: %s\n' "$1" >&2
	exit 1
}

if [ -z "${ALL:-}" ]; then
	base=${BASE:-origin/main}
	git fetch -q origin main 2>/dev/null || echo "Couldn't fetch origin; comparing with the local copy of $base."
	from=$(git merge-base "$base" HEAD) || fail "can't compare with $base"
	CHANGED=$({
		git diff --name-only "$from"
		git ls-files --others --exclude-standard
	} | sort -u)
	export CHANGED
	echo "Changed groups: $(./scripts/group.sh changed | paste -sd' ' -)"
fi
plan=$(./scripts/group.sh plan)
mutation=$(echo "$plan" | jq -r '[.mutation[].group] | unique | .[]')
fuzz=$(echo "$plan" | jq -r '.fuzz[]')
if [ -n "${QUICK:-}" ]; then
	mutation='' fuzz=''
fi

step "Formatting and go vet"
make lint || fail "formatting or go vet"

step "Feature rules (every operation declared, documented and tested)"
make check || fail "feature rules"

step "Go module files are tidy"
cp go.mod go.mod.ci-local && cp go.sum go.sum.ci-local
go mod tidy
tidy=yes
cmp -s go.mod go.mod.ci-local && cmp -s go.sum go.sum.ci-local || tidy=no
mv go.mod.ci-local go.mod && mv go.sum.ci-local go.sum
[ "$tidy" = yes ] || fail "go.mod or go.sum isn't tidy: run go mod tidy"

step "Tests, end-to-end tests and 100% coverage (also checks generated code is current)"
# The unusable proxy makes any call aimed at real AWS fail instead of leaving the machine.
HTTPS_PROXY=http://127.0.0.1:9 NO_PROXY=localhost,127.0.0.1 make coverage || fail "tests or coverage"

step "Performance floors"
make perf || fail "performance floors"

for group in $mutation; do
	step "Test strength: $group"
	make mutation GROUP="$group" || fail "mutation testing in $group"
done

for group in $fuzz; do
	step "Random input: $group"
	FUZZTIME=${FUZZTIME:-20s} make fuzz GROUP="$group" || fail "fuzzing in $group"
done

if [ -n "${ALL:-}" ] || printf '%s\n' "$CHANGED" | grep -qE '^(ui/|admin/|ingress/|providers/aws/aws\.go|docs/DASHBOARD\.md)'; then
	step "Dashboard checks, unit tests and browser tests"
	(
		cd ui
		npm ci --silent
		npm run format:check
		npm run lint
		npm run typecheck
		npm test
		npm run licenses
		npm audit --audit-level=moderate
		npm run e2e
	) || fail "dashboard checks"
fi

if [ -n "${NO_DOCKER:-}" ]; then
	printf '\nSkipped the Docker image check, as NO_DOCKER asked. CI still runs it.\n'
elif docker info >/dev/null 2>&1; then
	step "Docker image runs every service, as users run it"
	make docker-e2e || fail "Docker image"
else
	fail "Docker isn't running. Start it, or set NO_DOCKER=1 to skip this check"
fi

printf '\nAll local checks passed in %s minutes.\n' $((($(date +%s) - started + 59) / 60))
if [ -n "${QUICK:-}" ]; then
	printf 'Mutation testing and fuzzing were skipped, as QUICK asked. Run make ci before pushing.\n'
fi
