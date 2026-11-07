# Every target CI runs is here, so a failure can be reproduced locally.
MODULE := github.com/jyotipmishra/nexusstack
# The test harness isn't product code, so it's the one thing not counted.
EXCLUDE := $(MODULE)/internal/nexustest/
# These must reach 100% from their own tests, not as a side effect of a large test.
FOUNDATIONS := ./kernel/... ./providers/aws/protocols/... ./internal/tools/...

.PHONY: all generate check lint test race coverage fuzz bench perf mutation docker-smoke clean

all: lint check coverage

generate:
	go run ./cmd/nexus-codegen providers/aws/models/sqs.json sqs providers/aws/generated/sqs
	go run ./cmd/nexus-codegen providers/aws/models/sts.json sts providers/aws/generated/sts
	go run ./cmd/nexus-codegen providers/aws/models/iam.json iam providers/aws/generated/iam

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

fuzz:
	go test -run=^$$ -fuzz=FuzzParseAuthorization -fuzztime=$(or $(FUZZTIME),20s) ./providers/aws
	go test -run=^$$ -fuzz=FuzzAuthenticate -fuzztime=$(or $(FUZZTIME),20s) ./providers/aws
	go test -run=^$$ -fuzz=FuzzServe -fuzztime=$(or $(FUZZTIME),20s) ./providers/aws/protocols/awsjson
	go test -run=^$$ -fuzz=FuzzServe -fuzztime=$(or $(FUZZTIME),20s) ./providers/aws/protocols/awsquery
	go test -run=^$$ -fuzz=FuzzHostAllowed -fuzztime=$(or $(FUZZTIME),20s) ./ingress
	go test -run=^$$ -fuzz=FuzzParse -fuzztime=$(or $(FUZZTIME),20s) ./providers/aws/services/iam/policy
	go test -run=^$$ -fuzz=FuzzOpenNeverEscapes -fuzztime=$(or $(FUZZTIME),20s) ./kernel/blob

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
	./scripts/mutation.sh 90 ./providers/aws '(codegen|generated|protocols|services)/'
	./scripts/mutation.sh 90 ./kernel/blob
	./scripts/mutation.sh 90 ./kernel/scheduler
	./scripts/mutation.sh 90 ./kernel/events
	./scripts/mutation.sh 90 ./kernel/supervisor
	./scripts/mutation.sh 90 ./providers/aws/protocols/awsjson
	./scripts/mutation.sh 90 ./providers/aws/protocols/awsquery
	./scripts/mutation.sh 90 ./providers/aws/awserr
	./scripts/mutation.sh 90 ./ingress
	./scripts/mutation.sh 80 ./providers/aws/services/sqs
	./scripts/mutation.sh 80 ./providers/aws/services/sts
	./scripts/mutation.sh 80 ./providers/aws/services/iam
	./scripts/mutation.sh 90 ./providers/aws/services/iam/policy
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
