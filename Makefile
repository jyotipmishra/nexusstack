# Every target CI runs is here, so a failure can be reproduced locally.
MODULE := github.com/jyotipmishra/nexusstack
# The test harness isn't product code, so it's the one thing not counted.
EXCLUDE := $(MODULE)/internal/nexustest/
# These must reach 100% from their own tests, not as a side effect of a large test.
FOUNDATIONS := ./kernel/... ./providers/aws/protocols/... ./internal/tools/...

.PHONY: all ci hooks generate check lint test race coverage test-group coverage-merge foundations fuzz bench perf mutation docker-smoke clean

all: lint check coverage

# Runs CI's checks on this machine for the groups this branch changes. See scripts/ci-local.sh.
ci:
	./scripts/ci-local.sh

# Makes every git push run "make ci" first. "git push --no-verify" skips it.
hooks:
	git config core.hooksPath .githooks

# Each service folder holds its AWS model, and its generated code goes in its api/ folder.
generate:
	for dir in providers/aws/services/*/; do \
		go run ./cmd/nexus-codegen "$${dir}model.json" api "$${dir}api" || exit 1; \
	done

# Feature gates: a new operation, connection, parser or kernel package can't skip its tests.
check:
	go run ./cmd/nexus-dev check

lint:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi
	go vet ./...

test:
	go test ./...

race:
	go test -race ./...

# Merges unit, component and end-to-end coverage, including what the real binaries execute.
coverage:
	rm -rf cov && mkdir -p cov/unit cov/e2e cov/all
	NEXUS_E2E_COVERDIR="$(CURDIR)/cov/e2e" go test -race -covermode=atomic -coverpkg=$(MODULE)/... ./... -args -test.gocoverdir="$(CURDIR)/cov/unit"
	go tool covdata merge -i=cov/unit,cov/e2e -o=cov/all
	go tool covdata textfmt -i=cov/all -o=cov/all.txt
	go run ./cmd/covergate cov/all.txt coverage-exceptions.json $(EXCLUDE)
	go test -covermode=atomic -coverprofile=cov/foundations.txt $(FOUNDATIONS)
	go run ./cmd/covergate cov/foundations.txt coverage-exceptions.json

# CI runs the tests in parallel groups (see scripts/group.sh), one job each, then merges their
# coverage and applies the same 100% gate. Locally, "make coverage" does it all in one go.
test-group:
	./scripts/group.sh test $(GROUP)

coverage-merge:
	rm -rf cov/all && mkdir -p cov/all
	go tool covdata merge -i=$$(ls -d cov/*/unit cov/*/e2e | paste -sd, -) -o=cov/all
	go tool covdata textfmt -i=cov/all -o=cov/all.txt
	go run ./cmd/covergate cov/all.txt coverage-exceptions.json $(EXCLUDE)

foundations:
	go test -covermode=atomic -coverprofile=cov/foundations.txt $(FOUNDATIONS)
	go run ./cmd/covergate cov/foundations.txt coverage-exceptions.json

# GROUP limits fuzzing and mutation testing to one group's packages, as CI's parallel jobs do.
fuzz:
	./scripts/fuzz.sh FuzzParseAuthorization ./providers/aws
	./scripts/fuzz.sh FuzzAuthenticate ./providers/aws
	./scripts/fuzz.sh FuzzServe ./providers/aws/protocols/awsjson
	./scripts/fuzz.sh FuzzServe ./providers/aws/protocols/awsquery
	./scripts/fuzz.sh FuzzServe ./providers/aws/protocols/restxml
	./scripts/fuzz.sh FuzzHostAllowed ./ingress
	./scripts/fuzz.sh FuzzParse ./providers/aws/services/iam/policy
	./scripts/fuzz.sh FuzzParse ./providers/aws/services/dynamodb/expr
	./scripts/fuzz.sh FuzzParse ./providers/aws/services/dynamodb/partiql
	./scripts/fuzz.sh FuzzOpenNeverEscapes ./kernel/blob

bench:
	go test -run=^$$ -bench=. -benchmem ./providers/aws/services/sqs ./kernel/events ./kernel/blob

# Fails on a large performance regression. See test/perf for the limits and why they're loose.
perf:
	NEXUS_PERF=1 go test -count=1 -v ./test/perf

# Foundations must score at least 90%, everything else 80%. GOFLAGS forces a real baseline:
# a cached test run looks instant, which makes nearly every mutant time out, and the tool
# leaves timed-out mutants out of its score. The script fails if too many go unevaluated.
mutation:
	./scripts/mutation.sh 90 ./kernel/store
	./scripts/mutation.sh 90 ./kernel/clock
	./scripts/mutation.sh 90 ./kernel/secret
	./scripts/mutation.sh 90 ./kernel/tlsca
	./scripts/mutation.sh 90 ./providers/aws '(awserr|codegen|protocols|services)/'
	./scripts/mutation.sh 90 ./kernel/blob
	./scripts/mutation.sh 90 ./kernel/scheduler
	./scripts/mutation.sh 90 ./kernel/events
	./scripts/mutation.sh 90 ./kernel/supervisor
	./scripts/mutation.sh 90 ./providers/aws/protocols/awsjson
	./scripts/mutation.sh 90 ./providers/aws/protocols/awsquery
	./scripts/mutation.sh 90 ./providers/aws/protocols/restxml
	./scripts/mutation.sh 90 ./providers/aws/awserr
	./scripts/mutation.sh 90 ./ingress
	./scripts/mutation.sh 80 ./providers/aws/services/sqs 'api/'
	./scripts/mutation.sh 80 ./providers/aws/services/sts 'api/'
	./scripts/mutation.sh 80 ./providers/aws/services/iam '(api|policy)/'
	./scripts/mutation.sh 90 ./providers/aws/services/iam/policy
	./scripts/mutation.sh 80 ./providers/aws/services/dynamodb '(api|attr|expr|partiql)/'
	./scripts/mutation.sh 90 ./providers/aws/services/dynamodb/partiql
	./scripts/mutation.sh 90 ./providers/aws/services/dynamodb/attr
	./scripts/mutation.sh 90 ./providers/aws/services/dynamodb/expr
	./scripts/mutation.sh 80 ./providers/aws/services/dynamodbstreams 'api/'
	./scripts/mutation.sh 80 ./providers/aws/services/s3 'api/'
	./scripts/mutation.sh 80 ./admin
	./scripts/mutation.sh 80 ./internal/tools/devtool

docker-smoke:
	docker build -t nexus:dev .
	NEXUS_IMAGE=nexus:dev docker compose -f deploy/compose.yaml up -d --wait
	# The unusable proxy makes any call aimed at real AWS fail instead of leaving the machine.
	HTTPS_PROXY=http://127.0.0.1:9 NO_PROXY=localhost,127.0.0.1 AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_DEFAULT_REGION=us-east-1 \
		aws --endpoint-url http://localhost:4750 sqs create-queue --queue-name smoke
	docker compose -f deploy/compose.yaml down -v

clean:
	rm -rf cov
