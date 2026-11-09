# Testing Strategy

**Status:** Draft for review
**Related:** [architecture](ARCHITECTURE.md), [dashboard spec](DASHBOARD.md)

This describes the full system. The gates turn on from the start, because a 100% rule is easy to keep from an empty repository and very hard to retrofit. Coverage, the race detector, leak checks in the server, fuzzing, mutation testing and crash tests run today through the [Makefile](../Makefile). The layers and CI feature gates for services that don't exist yet are still to come, and the [architecture doc](ARCHITECTURE.md#build-status) tracks that.

## 1. What this guarantees

No test system can guarantee that software is 100% reliable. Coverage shows that a line ran, not that its result was correct. It also can't see code that was never written, such as a missing retry, and can't detect AWS changing its behavior.

So this plan makes specific, enforceable promises instead:

| Promise | How it's enforced |
|---|---|
| No code merges without being executed by a test | 100% coverage gate |
| Tests actually check results | Mutation testing |
| Unexpected inputs don't break it | Fuzz and property tests |
| Crashes don't lose acknowledged data | Crash tests |
| It behaves like AWS | SDK suites and parity tests |
| Features work together | Cross-service scenarios |
| A new feature can't skip any of this | Automated feature gates (section 6) |
| A bug can't quietly return | Mandatory regression test with each fix |

## 2. The 100% coverage rule

| Code | Tool | Measure | Required |
|---|---|---|---|
| Go, hand-written | Go coverage | Statements | 100% |
| Go, generated | Go coverage, using generated tests | Statements | 100% |
| Code generator | Go coverage | Statements | 100% |
| Docker guard | Go coverage | Statements | 100%, from its own tests |
| Dashboard (TypeScript) | Vitest | Lines, branches, functions, statements | 100% each |

Test helpers, fixtures and third-party code aren't counted. No directory is excluded, including generated code: the generator also writes a round-trip test for every operation and data shape.

**Go measures statements, not branches.** A condition such as `if a || b` counts as covered even if `b` never mattered. Mutation testing (section 3) closes that gap.

### Coverage is merged across test layers

Go can measure a real running binary, so integration tests count too. This also covers code such as `main()` that unit tests can't reach.

```sh
# Unit and component tests
go test -race -cover -covermode=atomic -coverpkg=./... ./... -args -test.gocoverdir="$PWD/cov/unit"

# Instrumented binary, exercised by integration tests
go build -cover -covermode=atomic -coverpkg=./... -o bin/nexus ./cmd/nexus
GOCOVERDIR="$PWD/cov/integration" bin/nexus up

# Merge and report
go tool covdata merge -i=cov/unit,cov/integration -o=cov/all
go tool covdata textfmt -i=cov/all -o=cov/all.txt
go tool cover -func=cov/all.txt
```

An instrumented binary writes coverage data only when it exits cleanly. Container tests therefore mount a coverage directory and stop NexusStack gracefully. Crash tests that kill the process with `SIGKILL` don't contribute coverage.

**A stricter rule for foundations.** `kernel/`, `guard/`, `policy/` and `providers/aws/protocols/` must reach 100% from their own package tests. Otherwise, a large integration test could run this code by accident and count it as tested with nothing checking the result.

### Reaching error paths

Most uncovered code is error handling, such as a failed disk write. Those paths are tested through injection rather than excluded:

| Dependency | Test replacement | Failures it can simulate |
|---|---|---|
| File system | `FS` interface | Disk full, permission denied, failed rename |
| Clock | Fake clock | Timeouts, TTLs and retries, with no sleeping |
| Container driver | Fake driver | Docker offline, image pull failure, killed container |
| Database | Fault wrapper | Busy database, failed commit |
| Network | Fault-injecting listener | Dropped connections, slow clients |

### Exceptions

The goal is zero. A line that truly can't execute, such as an impossible-state panic, can be excluded only with an entry in `coverage-exceptions.json` giving the file, line, reason and approver. An entry that no longer matches uncovered code fails the build, so the list can't go stale. Each new entry needs code owner approval, and the count appears in every build report. There's no way to lower the threshold or add an exclusion without that review.

## 3. Checking that the tests are good

A test with no assertions can still reach 100% coverage, so these checks measure quality.

| Technique | Applies to | Target |
|---|---|---|
| **Mutation testing:** change the code on purpose and confirm that a test fails | Go with Gremlins, TypeScript with Stryker | At least 95% in `guard/`, `policy/` and auth; at least 90% in `kernel/`; at least 80% elsewhere |
| **Property tests** with `rapid`: check rules across random inputs | Queues, storage, snapshots, IAM | Rules below must always hold |
| **Fuzzing** with Go's native fuzzer | All parsers, SigV4, IAM policies, the guard's request filter, snapshot import | No crashes; each finding becomes a permanent test |
| **Race detector** | All Go tests | No data races |
| **Leak checks** with `goleak` | All Go tests | No leaked goroutines |

Mutation scores are a starting proposal, to be adjusted after the first real measurements.

**Example rules for property tests:**

- A snapshot restored is identical to the state that was saved.
- An SQS message is never delivered while it's within its visibility timeout.
- FIFO messages in one group never arrive out of order.
- A DynamoDB index always matches its table after any sequence of writes.
- An explicit IAM deny always wins, whatever else the policies say.
- Any event committed to the outbox is eventually delivered, even across restarts.

## 4. Test layers

| Layer | What it proves | When | Budget |
|---|---|---|---|
| **Unit** | One function or type behaves correctly | Every PR | Under 1 min |
| **Component** | One service works with a real kernel and SQLite | Every PR | Under 3 min |
| **SDK integration** | Official Go, JS, Python and Java SDKs and LLRT's SDK work against the real binary | Every PR | Under 5 min |
| **Cross-service scenarios** | Services trigger each other correctly | Every PR | Under 5 min |
| **Lambda runtime matrix** | Every runtime version behaves the same, apart from documented differences | PR for x86_64; merge for arm64 | Under 8 min |
| **Docker and guard** | Compose starts, and the guard refuses unsafe requests | Every PR | Under 3 min |
| **Infrastructure tools** | Terraform, CDK and SAM deploy sample stacks | Merge | Under 10 min |
| **Dashboard** | Components, plus Playwright end-to-end in both themes | Every PR | Under 5 min |
| **Crash and recovery** | Killing the process mid-write loses nothing acknowledged | Nightly | Under 20 min |
| **Upgrades** | State from every earlier release migrates correctly | Merge | Under 5 min |
| **Live AWS parity** | NexusStack still matches real AWS | Nightly, in an isolated account with a budget cap | Under 30 min |
| **Performance** | Throughput and startup stay above loose floors | Every PR; fails on a large regression | Under 10 min |

These budgets are targets, and PR tests run in parallel so that the whole gate stays under 15 minutes.

### Cross-service scenarios

Each connection between services gets an end-to-end test using real SDK calls. Fake clocks make these fast and repeatable.

```go
func TestS3UploadTriggersLambdaThenQueue(t *testing.T) {
    nx := nexustest.Start(t)                  // Isolated instance, random ports, removed on exit

    queue := nx.SQS.CreateQueue(t, "receipts")
    fn := nx.Lambda.Deploy(t, fixtures.ForwardToQueue(queue), runtime.NodeJS22)
    nx.S3.CreateBucket(t, "invoices", s3test.NotifyLambda(fn))

    nx.S3.Put(t, "invoices", "a.pdf", []byte("data"))

    msg := nx.SQS.Receive(t, queue, within(5*time.Second))
    require.Equal(t, "a.pdf", msg.JSON(t, "key"))
    nx.Traces.RequireSpans(t, msg.TraceID(), "S3.PutObject", "Lambda.Invoke", "SQS.SendMessage")
}
```

### Lambda runtime matrix

One suite runs against every runtime version on both architectures, using an equivalent small function in each language. Node.js 22 and 24 run as separate entries, and a dedicated test confirms that a callback-style handler works on 22 and fails on 24, as it does on AWS. It covers the handler context, environment variables, error format, timeouts, memory limits, large payloads, `/tmp` reuse, warm reuse and SDK calls back into NexusStack. Adding a runtime profile adds it to the matrix automatically, so a new runtime can't skip these tests.

### Dashboard

- **Components:** Vitest and React Testing Library, at 100% coverage.
- **End-to-end:** Playwright runs each screen against a real instance in both themes.
- **Accessibility:** axe checks every screen in both themes, including contrast. Any violation fails the build.
- **Visual:** screenshot comparison in both themes, with changes approved in review.
- **Security:** script payloads stored in S3 objects, queue messages, table items and logs must never execute. A CSP violation at any point fails the test.

### Security tests

| Check | Expected result |
|---|---|
| Guard receives a privileged, host-mount or host-network request | Refused, in every variation we can generate |
| Wrong `Host` or `Origin` header, or no session | Rejected |
| Malicious object key (`../../etc/passwd`) | Stored safely; no file path is ever built from it |
| Function A polls the Runtime API for function B's work | Refused |
| Webhook to a metadata or private address | Blocked |
| Credentials in a request | Absent from all logs |
| Malicious snapshot archive | Rejected, with nothing written outside its directory |

CI also runs `govulncheck`, dependency and license scans, and an image scan. Any high-severity finding blocks a release.

## 5. Automation pipeline

```
 Commit ──> Pull request gate ──> Merge queue ──> main ──> Nightly ──> Release
            under 15 min          re-run on        |       deep tests   signed
                                  latest main      |                    builds
                                                   v
                                            Issue opened on failure
```

| Stage | Runs | On failure |
|---|---|---|
| **Pull request** | Lint, unit, component, SDK, scenarios, runtime matrix on x86_64, guard, dashboard, 100% coverage, mutation on changed code, feature gates | Can't merge |
| **Merge queue** | PR gate again on the latest `main`, plus arm64, infrastructure tools and upgrades | Removed from the queue |
| **Nightly** | Full mutation run, extended fuzzing, crash tests, live AWS parity, performance | Issue opened automatically, and `main` is marked red |
| **Release** | Everything above on the release commit, a fresh-install test from the published image, and a manual macOS Docker Desktop check | Release blocked |

**Rules that keep it trustworthy:**

- **No bypass.** Gates are required by branch protection, for administrators too.
- **Isolated tests.** Each test gets its own instance, random ports and temporary state, so they can run in parallel in any order.
- **Reproducible failures.** Random seeds are printed, and logs and traces are saved on failure.
- **Flaky tests are bugs.** Automatic retries are off. A flaky test is either fixed or quarantined with an owner and a 7-day deadline, and quarantined tests no longer count toward coverage, so the gate forces a resolution.

### What's in place today

The pipeline runs in [ci.yml](../.github/workflows/ci.yml) and [release.yml](../.github/workflows/release.yml). It differs from the plan above in these ways:

- **Passing CI can't be enforced yet.** GitHub requires a paid plan or a public repository for branch protection, so CI reports failures but can't block a merge. Until that changes, don't merge a pull request unless the `All checks passed` check is green. When it becomes possible, require that one check.
- **No merge queue,** which needs a GitHub organization.
- **Mutation testing and fuzzing run per group, not per changed line.** A pull request runs them only for the groups its files belong to, such as `dynamodb` for a DynamoDB change, `core` for shared code, or every group for a dependency change. Docs and dashboard changes run neither. The nightly run covers every group. Before pushing, run `make ci`, which runs CI's checks on your machine for the groups your branch changes: formatting, feature rules, tidy modules, tests and the 100% coverage gate, performance floors, mutation testing and fuzzing, the dashboard checks when the dashboard is affected, and the Docker image. `make hooks` makes every `git push` run it first, and `git push --no-verify` skips it once. `ALL=1 make ci` checks every group, as the nightly run does. The nightly run is paused for now to save Actions minutes: both workflows still have a "Run workflow" button, and `ALL=1 make ci` covers the same ground on your machine. While building a batch of changes, `make ci-quick` runs everything except mutation testing and fuzzing, which take most of the time. Run `make ci` once the batch is done, before pushing. Unit tests and the coverage gate still run for every group on every change, because the 100% gate needs all of them.
- **Performance checks catch large regressions only.** Shared CI machines vary too much to detect a 10% change reliably, so the floors in `test/perf` are set well below measured results. Memory isn't checked yet.
- **Some feature gates aren't active yet.** Dashboard screens and Lambda runtimes have no gate, because neither exists in the backend yet. The kernel gate requires a mutation entry for each package, on top of `testcloud`. Checking that a test calls an operation looks only at direct calls, and can't judge how good the test is. That's still a job for review.
- **Linux x86_64 only.** arm64 and macOS tests aren't running yet, although the image does build for arm64.

## 6. Adding a new feature

The process is automated so that doing it correctly is the easy path.

```sh
nexus-dev new operation sqs ChangeMessageVisibility
```

This creates a handler and its test, in `op_change_message_visibility.go` and its test file, leaving the operation at level `none`. Until someone implements it, the operation returns a clear "not implemented" error. When it has real behavior, declare it in the service's `conformance.json`, naming the tests that prove it, then run `nexus-dev coverage`. SDK tests for a service go in `test/e2e/<service>_test.go`.

### Requirements enforced by CI

`nexus-dev check` reads the source code rather than trusting declarations. For example, a declared operation fails if its handler only returns "not implemented", a handler with no declaration fails, and a named test must actually call the operation. A pull request fails if any of these are missing:

| When you add | CI requires |
|---|---|
| Any code | 100% coverage and a passing mutation check on the changed lines |
| An operation marked `partial` | SDK test in at least one language, error case tests, and documented gaps |
| An operation marked `full` | SDK tests in all four languages, error case tests, a recorded AWS fixture and a live parity test |
| A connection between services | An entry in the connection registry, plus a scenario test that exercises it |
| A parser or file format | A fuzz target with a seed corpus |
| A dashboard screen | A route registry entry, which automatically adds axe, both-theme and script-injection tests |
| A Lambda runtime | A runtime profile, which automatically adds it to the matrix |
| A kernel change | Passing tests in `testcloud`, the fake provider, proving nothing became AWS-only |
| A state format change | A migration, a lock file that rejects edits to released migrations, and an upgrade test using data from the previous release |

### Requirements enforced in review

- **Bug fixes** include a test that fails without the fix. The PR template asks for it, and reviewers confirm it.
- **Test quality:** tests check behavior rather than internal details, so refactoring doesn't break them.

## 7. Trade-offs

| Cost | How we manage it |
|---|---|
| A 100% gate can encourage shallow tests written only to hit the number | Mutation testing catches them |
| It takes longer to ship each feature | Scaffolding, shared test helpers and fake dependencies reduce the effort |
| Tests are tempting to couple to internals | Test through public interfaces and review for it |
| CI cost grows with the matrix | PRs run a smaller set; arm64 and slow suites run at merge |
| Live AWS tests cost money and need credentials | An isolated account, a budget cap, and credentials available only to that job |

## 8. Build order

| Milestone | Testing work |
|---|---|
| **M0** | CI, coverage gate, race and leak checks, `nexustest` harness, fake dependencies, `testcloud`, `nexus-dev` scaffolding, mutation and fuzz jobs |
| **M1** | SDK suites, recorded fixtures, property tests, crash tests, live parity |
| **M2** | Runtime matrix, cross-service scenarios, connection registry, Docker and guard tests |
| **Dashboard start** | Vitest, Playwright, axe, visual and script-injection tests |
| **Before first release** | Fresh-install test, upgrade tests, performance baselines, release pipeline |

**Assumption:** the pipeline is described for GitHub Actions and its merge queue, though it would translate to another CI system. Tool choices need confirming when M0 starts.
