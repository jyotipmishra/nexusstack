# NexusStack Architecture Design

**Status:** Draft for review
**Date:** 2026-11-07
**Source:** the original NexusStack blueprint, kept outside this repository

NexusStack runs cloud APIs locally so developers and CI pipelines can build and test against them without a cloud account. It starts with AWS and is designed so that GCP and Azure can be added later without rewriting the core.

Numbers in this document are **targets to validate**, not measurements. Nothing has been built yet.

**Related:** [visual architecture map](https://claude.ai/artifact/EYnDm9r7B2TL6guTgr1cgi) ([local copy](architecture-map.html)), [install guide](INSTALL.md), [dashboard spec](DASHBOARD.md), [testing strategy](TESTING.md), [Compose files](../deploy/).

---

## Build status

Milestone M0 is in progress. This section reflects what's actually been run.

| Part | Status |
|---|---|
| Provider and service contracts, clock, per-service SQLite store, migrations | Built |
| Ingress with Host and Origin checks, body limit and panic containment | Built |
| Admin API | Health and readiness need no token. `/api/v1/status` requires a token kept in a private file, compared in constant time. Runs on plain HTTP, so it must stay on loopback |
| Code generator for the AWS JSON protocol | Built, covering SQS and DynamoDB, including JSON timestamps, doubles and unions |
| Code generator for REST-XML | Built, covering all 112 S3 operations: routes from each operation's HTTP trait, and members bound to the path, query string, headers, prefixed headers and body. Every operation's request and response round-trips in generated tests |
| SQS | All 23 operations at `partial`: queues (create, get URL, list, delete, purge), messages (send, receive, delete, change visibility, each singly or in batches of up to 10), queue attributes (get and set), tags, permissions and listing dead-letter source queues. Messages carry up to 10 attributes and the AWSTraceHeader system attribute, with the checksums SDKs verify, and receives return the attributes and system attributes asked for. Every queue attribute is kept, with AWS's defaults: a new queue is encrypted with SQS-owned keys and takes messages up to 1 MiB, which the maximum message size can lower. A message received as often as the redrive policy allows moves to the dead-letter queue on its next receive, keeping its ID, attributes and sent time, and redrive policies are checked against the dead-letter queue's redrive allow policy. A received message can stay hidden for up to 12 hours. Permissions are statements in the queue's policy, which is kept but not enforced yet. FIFO queues keep each message group in order, holding a group back while one of its messages is in flight, and deduplicate for five minutes by ID or by content, within the queue or the group. Sends return sequence numbers, and a repeated receive attempt ID returns the messages that attempt received. A FIFO queue's dead-letter queue must be FIFO too, and S3 refuses FIFO queues as notification destinations, as on AWS. Message move tasks redrive a dead-letter queue's messages back to the queues they came from, or to another queue of the same type, on the scheduler at the requested rate, and can be listed and cancelled. Long polling and message expiry work. Still to come: enforcing queue policies, once IAM evaluates them |
| STS | `GetCallerIdentity`, `AssumeRole` and `GetSessionToken`, at `partial`. Issued credentials work across services, act in the role's account, need their session token and expire on time. Roles aren't checked until emulated IAM exists |
| IAM | 111 of 180 operations at `partial`: roles, users and groups (create, get, list, update, delete), group membership, instance profiles holding a role, service-linked roles, OIDC and SAML identity providers, login profiles with passwords checked against the account's password policy and kept only as salted hashes, the account alias, managed and inline policies on all three, managed policies with up to five versions, access keys (create, list, activate or deactivate, delete), tags on roles, users and policies, permissions boundaries, and listing the entities a policy reaches. Policy documents are validated as AWS validates them, and deletes are refused while anything still depends on what's deleted, as on AWS. Policies, boundaries and tags are kept but not evaluated yet, IAM access keys don't authenticate requests yet, and STS doesn't check that a role exists yet. Still to come: MFA devices, SSH keys and certificates, the account summary and credential report, and policy simulation |
| DynamoDB | 48 of 62 operations at `partial`: tables, items, Query and Scan, UpdateTable, batch and transactional reads and writes, PartiQL statements, batches and transactions, backups and point-in-time recovery, resource policies, Contributor Insights settings, global tables of both versions with synchronous replication across regions, vector indexes with exact SearchVectors, TTL with expiry, tags, DescribeLimits and DescribeEndpoints. Supports global and local secondary indexes, idempotent transactions with per-item cancellation reasons, the legacy parameters that predate expressions, the full expression language (condition, filter, key condition, projection and update), exact 38-digit numbers, conditional writes, pagination, parallel scans and consumed capacity. Streams record every change, including TTL deletions. No global tables yet |
| DynamoDB Streams | All 4 operations at `partial`: ListStreams, DescribeStream, GetShardIterator and GetRecords. Reads the changes DynamoDB records, kept for 24 hours. Each stream has one shard |
| AWS Query protocol | Built: form-encoded requests and XML responses, as STS and IAM use, including maps, binary data and unions |
| AWS REST-XML protocol | Built, as S3 uses: routing by method, path and query, with `x-id` telling apart operations that share a route; streaming bodies; S3-style XML errors with request IDs |
| S3 | 98 of 112 operations at `partial`: buckets (create, delete, head, list, location), objects (put, get, head, copy, delete, batch delete, and both list versions), multipart uploads (create, upload part, upload part copy, complete, abort, list parts, list uploads), versioning (enable or suspend, list versions) tagging (get, put and delete, for buckets and for each object version), bucket policies (get, put, delete and public status), CORS (get, put and delete), the bucket settings for default encryption, object ownership and the public access block, lifecycle rules (get, put and delete), ACLs for buckets and objects (get and put, as canned ACLs, grant headers or an XML policy), the transfer acceleration, request payment and access logging settings, static website hosting, Object Lock (bucket configuration with default retention, and each version's retention and legal hold), event notifications to SQS queues, replication between buckets, object attributes, restoring archived objects, and the analytics, inventory, metrics and Intelligent-Tiering configurations, which are kept but don't yet produce analyses, reports, metrics or tier moves. Objects also take annotations (put, get, delete and list): named UTF-8 payloads of up to 1 MiB, up to 1,000 per version, which go when their version does. A bucket's ABAC status is kept, and while it's on, the bucket tagging API can't change its tags. UpdateObjectEncryption moves a version from SSE-S3 to a KMS key, or to another key, without rewriting it. GetObjectTorrent returns a BitTorrent metainfo file describing an object in 256 KiB pieces. A bucket with a website configuration is served at `<bucket>.s3-website.nexus.localhost`, as S3's website endpoint serves it: index and error documents, redirects and routing rules, HTML error pages, and only objects anyone may read. Object Lock protects versions as on S3: a retained or held version can't be deleted or have its retention weakened, governance mode gives way to a bypass, compliance mode to nothing, and lifecycle rules skip protected versions. Event notifications are written to the outbox in the same transaction as the change they report, and the event bus delivers them to SQS at least once, in S3's event format, starting with S3's test event when a queue is configured. Replication works the same way: a new version is marked PENDING and queued in the outbox with the write, and the event bus copies it to the destination bucket, keeping its version ID, then marks it COMPLETED, or FAILED if the destination is gone. An archived object can be restored: the restore finishes on the scheduler after the tier's least time on AWS, and the copy can be read until it expires. Access logging validates its target, but logs aren't delivered yet. As on AWS, a new bucket encrypts with SSE-S3, owns every object written to it, and blocks public access: new objects get the bucket's default encryption, and public ACLs and public bucket policies are refused while the block is on. Lifecycle rules run once a day at midnight UTC on the kernel's scheduler, as on S3: objects expire, versioned objects get delete markers, old versions and orphaned markers are removed, storage classes change, and stale multipart uploads are aborted. Policies are validated as S3 validates them and kept exactly as sent, but requests aren't checked against them yet. Browsers' CORS preflight requests are answered from the bucket's rules, and responses to cross-origin requests that a rule allows carry the CORS headers. With versioning, every write adds a version, deletes add delete markers, and reads, copies and deletes can name a version. A multipart object refers to its parts rather than copying them, and reads span them. Bucket names are global across accounts and each bucket lives in one region; requests through another region are redirected. Objects support ranges, conditional reads and writes, response overrides, user metadata, tags, storage classes, and every checksum the standard library offers, with CRC64NVME added when none is sent, as S3 does. aws-chunked uploads with trailing checksums work. Path-style and virtual-hosted-style (`<bucket>.s3.nexus.localhost`) addressing both work. Single uploads go up to 5 GiB. Still to come: enforcing policies and ACLs, presigned URLs, and notifications to SNS, Lambda and EventBridge once those exist. The other 14 operations wait on features NexusStack doesn't have yet: directory buckets (CreateSession, ListDirectoryBuckets, RenameObject), S3 Tables for the metadata table configurations (9 operations), Lambda for WriteGetObjectResponse, and a SQL engine with event streams for SelectObjectContent, which AWS has closed to new customers |
| CloudFormation | Not started. Designed in [section 6](#cloudformation), and planned for right after M1 |
| AWS provider | Verifies SigV4 signatures when `NEXUS_AWS_CREDENTIALS` is set. Otherwise it accepts any credentials, so dummy ones work. S3 bodies are checked against their declared hash as they stream, so large uploads aren't held in memory. A browser's CORS preflight carries no credentials, so an unsigned `OPTIONS` request goes to S3 as an anonymous caller, which S3 answers from the bucket's CORS rules and nothing else. Requests to a bucket's website endpoint are anonymous too, and S3 serves them only objects anyone may read. Presigned URLs, and signed aws-chunked uploads when signatures are checked, aren't supported yet |
| Local CA and TLS | Built. `NEXUS_TLS=on` serves cloud APIs over HTTPS and HTTP/2, using a per-install CA limited to local names. It's off by default |
| Fake second provider (`testcloud`) | Built, and runs through the real server |
| Docker image and Core mode Compose file | Built and tested locally |
| Coverage gate, fuzzing and mutation testing | Built and run locally |
| CI | Runs on every pull request, on `main` and nightly, and passes on Linux x86_64. arm64 tests aren't running yet |
| Release workflow | Written, but hasn't run. A version tag runs the full pipeline, then publishes the image |
| Event bus and outbox | Built, and running in the server. S3 publishes its event notifications through it, which SQS delivers to queues, and replicates objects through it |
| Supervisor | Built, and it runs the event bus. Readiness reports a task that keeps failing. It covers background tasks only: a service whose requests keep panicking isn't marked degraded yet |
| Scheduler | Built, and it runs in the server. SQS uses it to remove expired messages |
| Blob store | Built. S3 keeps object contents in it, so a copy shares its source's contents, and collects unreferenced blobs every hour |
| `nexus-dev` and feature gates | Built, and run in CI. See [what the gates check](TESTING.md#6-adding-a-new-feature) and the generated [coverage table](COVERAGE.md) |
| Performance floors | Built, and run in CI. They catch large regressions only, because CI machines vary |
| **Not started in M0** | Container driver, snapshots, telemetry, the CLI's other commands |

**Measured on the development machine (x86_64 Mac):**

| Measure | Result | Target |
|---|---|---|
| `SendMessage` at service level, without HTTP | About 173 µs (about 5,800 per second) | No target yet |
| Send, receive and delete at service level | About 552 µs (about 1,800 per second) | No target yet |
| Idle memory in Docker | About 10 MB, with one service | Under 150 MB |
| Image size | 17 MB | No target |
| `SendMessage` through the AWS SDK, HTTP and SQLite | About 2,200 per second, p50 0.4 ms, p99 1.1 ms | p99 under 5 ms, excluding disk I/O |
| In-process startup with one service | About 4 ms | Under 1 s |
| Blob writes of 1 MB, each flushed to disk | About 22 MB per second, against about 200 on CI's Linux machine, so flushing is much slower on macOS. It's deliberate, so a power loss can't leave a damaged blob under a valid name | No target yet |
| Event delivery with one publisher pausing 200 µs between writes | Kept up, at about 1,500 events per second | No target yet |
| Event delivery with one publisher in a tight loop | A backlog builds during the burst (about 9,600 writes per second, 500 delivered per second). It then clears at about 14,000 per second | No target yet |

These are single runs with one service, so they're encouraging but not a verdict. The first spike's question about pure-Go SQLite is answered well enough to continue, though performance under concurrent load and with HTTP overhead hasn't been measured. The Lambda spike hasn't been run.

---

## 1. Summary of the design

Five decisions shape everything else:

1. **One Go binary with a shared kernel.** Services run inside the process unless they truly need a separate runtime. Lambda, RDS, ECS and EKS use containers. S3, SQS and DynamoDB don't, so they work without Docker and start instantly.
2. **Three layers, with one neutral layer.** Wire protocols and service behavior are provider-specific. Storage, queues, timers, containers and events are neutral building blocks. We do not try to create a universal "storage API" over S3, GCS and Azure Blob, because that would make all three inaccurate.
3. **Generate the API surface from official models.** Parsers, serializers and validation come from AWS's published Smithy models. Humans write behavior only. This is what makes hundreds of operations maintainable.
4. **Secure by default, with explicit opt-in for anything risky.** It binds to loopback only, the admin API is authenticated, and user code never touches the Docker socket. Privileged features such as EKS require a deliberate opt-in.
5. **Scale by running more instances, not by sharing one.** Each developer or CI job gets its own instance. This avoids most multi-tenant security and noisy-neighbor problems.

---

## 2. Requirements

### Functional

- Accept unmodified AWS SDK, CLI, Terraform and CDK traffic.
- Emulate each supported operation closely enough that application tests behave as they would on AWS.
- Connect services together: S3 notifications, DynamoDB Streams to Lambda, SNS to SQS, and so on.
- Save, restore and reset state.
- Provide a CLI and a web dashboard.

### Non-functional targets

| Goal | Target |
|---|---|
| Startup, no container engines | p95 under 1 s |
| Idle memory | Under 150 MB |
| Added latency, in-process services | p99 under 5 ms, excluding the operation's own disk I/O |
| Lambda warm invocation | Under 10 ms of platform overhead, excluding user code |
| Crash recovery | No acknowledged write lost on process crash; restart under 3 s |
| Install to first successful call | Under 2 minutes |
| Platforms | macOS and Linux on x86_64 and arm64; Windows via WSL2 first |

### What "scalable" means here

An emulator doesn't need to absorb production traffic. It needs to scale in four other ways:

| Dimension | How the design handles it |
|---|---|
| Number of services and operations | Code generation and a uniform service contract |
| Concurrency on one machine | Bounded queues, per-service limits, one database per service |
| Parallel CI | Ephemeral instances with random ports and no shared state |
| Teams | Shared snapshots, and one instance per user or pipeline on a server |

### Assumptions (please correct these)

- A small team, so simplicity beats theoretical flexibility.
- Go for the core and React for the dashboard, as in the blueprint.
- Primary use is development and automated tests. It is never a production runtime.

---

## 3. High-level architecture

```
  AWS SDK / CLI / Terraform / CDK            nexus CLI        Web dashboard
               |                                  |                 |
               v  data plane (127.0.0.1:4750)     v  admin (127.0.0.1:4751)
  +-------------------------------------+   +---------------------------+
  | INGRESS                             |   | ADMIN API                 |
  | TLS, Host/Origin checks, limits     |   | Token auth, state, health |
  +------------------+------------------+   +-------------+-------------+
                     v                                    |
  +-------------------------------------+                 |
  | PROVIDER PACK (aws)  later: gcp, az |                 |
  | 1. Detect provider and service      |                 |
  | 2. Decode wire protocol (generated) |                 |
  | 3. Authenticate (SigV4)             |                 |
  | 4. Middleware: trace, IAM, chaos    |                 |
  | 5. Service logic (hand-written)     |<----------------+
  | 6. Encode response and errors       |
  +------------------+------------------+
                     v
  +----------------------------------------------------------------------+
  | KERNEL (provider-neutral; no cloud-specific imports allowed)         |
  | Resource registry | Metadata store | Blob store | Queue primitive    |
  | Event bus + outbox | Scheduler | Container driver | Telemetry        |
  | Supervisor | Snapshots | Policy engine interface                     |
  +-----------+-----------------------+-----------------------+----------+
              v                       v                       v
        SQLite (WAL),         Content-addressed        Docker / Podman
        one DB per service    blobs on disk            (Lambda, RDS, ECS, EKS)
```

### Data flow: `PutObject` that triggers a Lambda

1. Ingress checks the Host header and limits, then assigns a request ID and trace.
2. The AWS pack identifies S3 and decodes the `rest-xml` request using generated code.
3. SigV4 is checked and IAM middleware evaluates the request according to the current mode.
4. The S3 service streams the body to a temporary file and hashes it, then fsyncs and renames it into the blob store.
5. One SQLite transaction writes the object metadata **and** an outbox event, then the client gets its 200.
6. The dispatcher reads the outbox and invokes the Lambda service with at-least-once delivery.

If the process dies after step 5, the event still fires on restart. This is the same guarantee model AWS gives, and it avoids a whole class of lost-event bugs.

---

## 4. Multi-cloud design

This is the design's most important long-term decision.

### Where the provider boundary sits

| Layer | Examples | Shared across clouds? |
|---|---|---|
| Wire protocol and auth | SigV4 and XML; Google OAuth and gRPC; Azure AD and ARM | No |
| Service behavior | S3 versioning, GCS generations, Azure Blob leases | No |
| Primitives | Blob store, metadata store, queues, timers, containers, events | **Yes** |

Each provider pack writes its own service behavior on top of shared primitives. GCS and S3 share a blob store, but not a "bucket API". Their differences are the very thing users are testing against.

### The contracts

```go
// A provider pack: everything specific to one cloud.
type Provider interface {
    Name() string                                // "aws", "gcp", "azure"
    Match(r *http.Request) (ServiceRef, bool)    // Does this request belong to us?
    Services() []ServiceFactory
    Authenticator() Authenticator                // SigV4, OAuth2, AAD
    Errors() ErrorEncoder                        // Provider-shaped error bodies
}

// A service, in any provider. Same lifecycle for all of them.
type Service interface {
    Descriptor() ServiceDescriptor               // Name, operations, conformance levels
    Start(ctx context.Context, k Kernel) error
    Stop(ctx context.Context) error
    Health(ctx context.Context) HealthStatus
    Snapshot() SnapshotParticipant
}

// Works for AWS (account/region), GCP (project/location)
// and Azure (subscription/resource group/location).
type Scope struct {
    Provider string
    Path     []ScopeSegment                      // Ordered key/value pairs
}

// Neutral identity for any resource. The native ARN or URI is stored alongside it.
type ResourceRef struct {
    Scope   Scope
    Service string
    Type    string
    ID      string
    Native  string
}
```

Events between services use the [CloudEvents](https://cloudevents.io) envelope internally, with the provider-native payload as the data. Each pack formats what its own consumers expect.

### How to keep the boundary honest

- **Automated import rule.** CI fails if `kernel/` imports anything under `providers/`.
- **A fake third provider in tests.** `providers/testcloud` is a tiny non-AWS provider that uses a different auth scheme and scope shape. If a kernel change only works for AWS, its tests break.
- **A real spike before freezing the kernel.** Build a minimal GCS or Azure Blob service on the kernel, then throw it away. This is cheap now and expensive to discover later.

### Known future differences

| Topic | AWS | GCP | Azure |
|---|---|---|---|
| Client routing | `AWS_ENDPOINT_URL` | Per-service `*_EMULATOR_HOST` and custom endpoints | Custom endpoints; ARM resource IDs |
| Transport | HTTP/1.1 and HTTP/2 | Heavy gRPC, so HTTP/2 is mandatory | HTTPS, because SDK bearer tokens generally require TLS |
| API models | Smithy | Protobuf and Discovery documents | OpenAPI |
| Identity | SigV4, IAM | OAuth2, JWT | AAD tokens, RBAC |

Ingress therefore supports HTTP/2 and TLS from day one, and code generation is built per provider rather than around Smithy alone.

---

## 5. Kernel components

### Storage

| Data | Choice | Reason |
|---|---|---|
| Metadata | Pure-Go SQLite, WAL mode, **one database per service** | SQLite allows one writer per database; a DynamoDB load test shouldn't stall SQS |
| Blobs | Content-addressed files (`blobs/ab/cd/<sha256>`) | Immutable, so snapshots are cheap, duplicates collapse and hashes are already needed for ETags |
| Events | Outbox table in each service's database | Event and state commit atomically |

All access goes through a `MetadataStore` interface, so a shared-server deployment could use another backend later without touching service code.

**Durability profiles:**

| Profile | Settings | Use |
|---|---|---|
| `dev` (default) | WAL, `synchronous=NORMAL` | Survives a process crash; a power loss may drop the last commits |
| `ci` | Temporary directory, deleted on exit | Speed and clean starts |
| `durable` | WAL, `synchronous=FULL` | Shared or long-lived instances |

### Changes from the blueprint's storage plan

- **SQS/SNS: replace ring buffers with SQLite plus an in-memory index.** A ring buffer overwrites old data and suits strict arrival order. SQS needs retention, out-of-order deletes, visibility timeouts, delays, FIFO groups and DLQs. Use a SQLite table as the source of truth, with an in-memory heap ordered by `visible_at` for fast polling.
- **DynamoDB: use SQLite alone at first.** The blueprint's separate key-value engine plus SQLite indexes means a crash can leave them disagreeing. In one store, item, GSI entries and stream records commit together. Replace it only if benchmarks demand it.
- **S3: don't mirror objects as plain paths.** S3 keys can collide with filesystem rules (`a` and `a/b`, for instance), and versioning needs more than one body per key.

### Container driver

```go
type ContainerDriver interface {
    Ensure(ctx context.Context, spec ContainerSpec) (Handle, error)
    Stop(ctx context.Context, h Handle) error
    List(ctx context.Context, owner OwnerLabel) ([]Handle, error)
    Logs(ctx context.Context, h Handle) (io.ReadCloser, error)
}
```

Docker and Podman implementations come first. `ContainerSpec` deliberately has no fields for privileged mode, host mounts or host networking. The one exception is a separate, explicitly gated method for EKS (see section 8).

Every container is labelled with its owner and instance ID, so orphans are found and removed at startup.

### Other kernel services

- **Resource registry:** a list of every resource across services. It powers the dashboard, `nexus status` and snapshots.
- **Scheduler:** durable timers for TTLs, lifecycle rules, visibility timeouts and EventBridge schedules. A controllable clock lets tests jump forward instead of sleeping for an hour.
- **Telemetry:** OpenTelemetry in-process, with logs and spans stored locally and optional OTLP export.
- **Supervisor:** starts each service, contains its panics, restarts it with backoff and reports its state.

---

## 6. AWS provider pack

### Request routing

The blueprint only covers `X-Amz-Target` and S3. AWS actually has several protocols: `query`, `ec2`, `json`, `rest-json`, `rest-xml` and `rpc-v2-cbor`. Routing checks these in order:

1. The service name in the SigV4 credential scope, which is the most reliable signal
2. The `X-Amz-Target` header
3. The Host header, including virtual-hosted S3
4. Path rules from the Smithy models

The chosen hostname pattern is `<bucket>.s3.nexus.localhost`. The blueprint's `*.localhost.nexusstack.local` has two problems: `.local` is reserved for multicast DNS, and a TLS wildcard only covers one label, so it wouldn't match `bucket.s3...`. `*.localhost` resolved to loopback on this Mac when tested, but it must be tested on every target platform, with path-style S3 as the fallback.

### Code generation

```
Smithy models --> nexus-codegen --> Types, serializers, validators, operation stubs, coverage data
```

Every operation has a declared conformance level:

| Level | Meaning |
|---|---|
| `full` | Behavior verified against AWS |
| `partial` | Works, with documented gaps |
| `stub` | Accepts the call and stores data, without side effects |
| `none` | Returns a clear "not implemented in NexusStack" error |

**An unsupported operation never silently succeeds.** A fake success creates tests that pass locally and fail in production, which is the worst failure an emulator can have. The coverage table is published with every release.

### Lambda execution model

This resolves the blueprint's conflict between "isolated container per invocation" and "reuse warm containers". It should match real AWS:

- One environment handles **one invocation at a time**.
- An environment **may be reused** for later invocations of the **same function version**.
- It is **never shared** across functions or versions.
- `NEXUS_LAMBDA_REUSE=false` forces a fresh container each time, for tests that need that isolation.

NexusStack implements the Lambda Runtime API. Runtime containers poll it for work, the same way they do on AWS, so standard base images work unmodified. Warm pools are capped by the memory limit and idle containers are evicted.

### Lambda runtimes

The first release supports five runtimes: **Node.js (22 and 24), Python, Java, Go and LLRT**. All five speak the same Runtime API, so the service has one invocation path. Adding a runtime means adding a profile, not writing a new executor.

| Runtime | `Runtime` value on the function | Container image | Handler | Packaging |
|---|---|---|---|---|
| **Node.js 22** | `nodejs22.x` | `public.ecr.aws/lambda/nodejs:22` | `index.handler` | Zip or image, CommonJS or ES modules |
| **Node.js 24** | `nodejs24.x` | `public.ecr.aws/lambda/nodejs:24` | `index.handler` | Zip or image, CommonJS or ES modules |
| **Python** | `python3.13` | `public.ecr.aws/lambda/python:3.13` | `app.handler` | Zip or image |
| **Java** | `java21` | `public.ecr.aws/lambda/java:21` | `com.example.Handler::handleRequest` | Zip, JAR or image |
| **Go** | `provided.al2023` | `public.ecr.aws/lambda/provided:al2023` | Ignored; runs `bootstrap` | Zip containing a compiled `bootstrap` |
| **LLRT** | `provided.al2023` | `public.ecr.aws/lambda/provided:al2023` | `index.handler` | Zip containing the LLRT `bootstrap`, or a layer |

Versions are a starting point. Confirm them against AWS's supported list when building, because AWS retires runtimes over time.

```go
// All runtime differences live in data. There is no per-language execution code.
type RuntimeProfile struct {
    ID         string            // "nodejs22.x"
    Images     map[Arch]string   // Pinned by digest, per architecture
    Bootstrap  BootstrapRule     // Where the entry point comes from
    Validate   func(Package) error // Fails early with a clear message
    MinMemory  int               // Warn below this
    Debug      DebugProfile      // How a debugger attaches, or why it can't (see "Live debugging")
}
```

**Runtime-specific behavior:**

- **Node.js and Python:** the simplest cases. Packages with native modules must match the function's architecture, so a mismatch gets a specific error instead of a confusing import failure.
- **Node.js 24:** AWS no longer supports callback-style handlers (`(event, context, callback)`) on this version, while Node.js 22 still does. A handler that works on 22 can therefore fail on 24, and NexusStack must show that difference rather than hide it. Because it uses AWS's own base images, the behavior comes from AWS's runtime, and the shared suite checks it on both versions.
- **Java:** the JVM makes cold starts much slower, so it benefits most from warm reuse. NexusStack warns if the memory limit is below a practical JVM minimum (proposed: 512 MB). SnapStart settings are accepted but have no effect at first, and that's documented as a coverage gap.
- **Go:** there's no dedicated Go runtime. AWS retired `go1.x`, so functions use `provided.al2023` with a compiled `bootstrap`. A function that asks for `go1.x` gets an error that names the replacement, and a zip with no executable `bootstrap` is rejected at creation.
- **LLRT:** this needs special care.
    - It isn't an AWS-managed runtime. On AWS, you deploy it as a custom runtime with its own `bootstrap`, so NexusStack does the same and adds no fake `Runtime` value. Deployments then work on real AWS unchanged.
    - As a convenience, the opt-in function tag `nexus:runtime=llrt` injects a pinned, checksum-verified `bootstrap` when the package doesn't include one. Because AWS ignores this tag, a package relying on it will fail there, so NexusStack logs a warning.
    - LLRT implements only part of the Node.js API and is marked experimental by its maintainers. NexusStack runs what LLRT itself provides. It doesn't paper over the gaps, so a package that fails here should fail the same way on AWS.

**Rules that apply to all five:**

| Concern | Behavior |
|---|---|
| **Keeping calls local** | Functions get `AWS_ENDPOINT_URL` pointing at NexusStack, so SDK calls inside a function can't reach real AWS by accident |
| **Credentials** | Temporary dummy credentials for the function's execution role, so emulated IAM can evaluate its calls |
| **Isolation** | Read-only root filesystem with a writable `/tmp`, plus dropped capabilities and CPU, memory and PID limits |
| **Separation between functions** | The Runtime API identifies each caller by its container IP on `nexus-runtime`, so one function can't take another's invocations |
| **Memory** | The limit is the smaller of the function's `MemorySize` and `NEXUS_LAMBDA_MAX_MEMORY`, with a warning if the function's value is reduced |
| **Architecture** | Runs natively when the function's architecture matches the host; otherwise gives a clear error, unless emulation is explicitly enabled |
| **Images** | Pulled on first use, or ahead of time with `nexus runtimes pull`. An air-gapped bundle includes all of them |

**Testing:** one shared conformance suite runs against every runtime version, including both Node.js versions, on x86_64 and arm64. It covers the handler context, environment variables, error format, timeouts, memory limits, large payloads, `/tmp` reuse, warm reuse and an SDK call back into NexusStack. Cold and warm timings are published per runtime and platform.

### Live debugging (planned for M5)

A developer sets a breakpoint in VS Code, then triggers the function as usual, through the app, a test or an event. Execution stops at the breakpoint inside the real NexusStack environment, with the real event, and with SDK calls still going to NexusStack. It's built last, after the services, but the hooks it needs are part of the Lambda design in M2, so nothing has to be reworked.

**How each runtime is debugged:**

| Runtime | Debugger | How NexusStack starts it | VS Code attaches with |
|---|---|---|---|
| Node.js 22 and 24 | V8 inspector | Sets `NODE_OPTIONS=--inspect` through Lambda's `AWS_LAMBDA_EXEC_WRAPPER` | Built-in Node.js debugger |
| Python | debugpy | Adds debugpy from a read-only tools volume, and starts it from the exec wrapper | Python extension |
| Java | JDWP | Sets `JAVA_TOOL_OPTIONS` with the JDWP agent | Java debugger extension |
| Go | Delve | Starts the `bootstrap` under `dlv exec --headless`. The function needs a debug build (`-gcflags=all=-N -l`) | Go extension, in remote mode |
| LLRT | None known | Not supported at first | Not supported at first |

These standard protocols also work with JetBrains IDEs and other editors, so VS Code isn't required. The details, especially whether AWS's base images accept the exec wrapper as expected, will be confirmed in a spike before building. Support for LLRT depends on it adding a debugger protocol. Until then, NexusStack says clearly that LLRT functions can't be debugged.

**The workflow:**

```sh
nexus lambda debug create-order --source ./src --watch
```

1. **Prepares the function:** limits it to one container, so every invocation reaches the debugged one, and lifts its timeout (15 minutes by default), so pausing at a breakpoint doesn't kill it.
2. **Starts the debugger** in the container. The debug port is published on `127.0.0.1` only.
3. **Writes an attach entry** to `.vscode/launch.json`, mapping `/var/task` in the container to the local source folder, with source maps for TypeScript.
4. **Syncs code changes** with `--watch`, copying them in through the Docker API with no host folder mounted, so a change applies without redeploying.
5. **Restores the function** when stopped with Ctrl-C or `nexus lambda debug --stop`, or after 30 minutes idle.

The dashboard shows a "Debugging" badge on the function, with a button to stop.

**What M2 must include, so this needs no rework:**

| Hook | Why it's needed |
|---|---|
| `Debug` in each runtime profile | Per-runtime settings live in data, like everything else about runtimes |
| Container driver: environment and entry point overrides, and port publishing | Starting a runtime under its debugger |
| Guard policy allowing published ports on `127.0.0.1` only | A debug port must never reach the network |
| A read-only tools volume | Delivers debugpy and Delve without changing the function's package |
| Per-function overrides for timeout and pool size | Pausing at a breakpoint without the function being killed or bypassed |

**Security:** an open debug port lets anyone who can reach it run code in that container, and these protocols have no authentication of their own. So:

- Debugging is off unless requested for a specific function, through the token-protected admin API.
- The guard refuses to publish a debug port anywhere but loopback.
- A session ends automatically after 30 minutes idle, and appears in `nexus status`, the dashboard and the logs.
- A central policy setting can turn debugging off entirely, for teams that want that.

**Things developers should know:**

- While execution is paused, whatever invoked the function is waiting. A synchronous caller may time out, and an event source may retry and deliver the event again.
- Debugging runs slower than a normal invocation, so timings during a session aren't representative.

**Testing:** for each supported runtime, an automated test attaches a real debugger client over that runtime's protocol, sets a breakpoint, invokes the function, then checks that execution stopped there and that a variable can be read. A feature gate requires every runtime profile to declare debug support, or to state why it has none, so a new runtime can't skip the question.

### CloudFormation

CloudFormation is what CDK, SAM and many teams' own templates deploy through, so it decides whether "deploy the real app locally" works. It's a service of its own, built on the others: it never stores resources itself, it calls the emulated services to create them.

```
  CreateStack / change sets (awsQuery)
        |
        v
  Template engine  -- parse JSON or YAML, apply transforms (SAM), resolve parameters,
        |             conditions, mappings and intrinsic functions, build the dependency graph
        v
  Stack runner     -- a durable state machine on the kernel scheduler; creates, updates and
        |             deletes resources in dependency order, in parallel where the graph allows,
        |             and rolls back on failure
        v
  Resource handlers, one per type (AWS::S3::Bucket, AWS::SQS::Queue, ...)
        |             call the emulated service in-process, as the stack's role
        v
  S3, SQS, DynamoDB, IAM, Lambda, ...
```

**How it works**

- **Templates.** JSON and YAML, including the short YAML forms (`!Ref`, `!Sub`, `!GetAtt`). Parameters with their constraints, `Conditions`, `Mappings`, `Outputs` and exports. Intrinsic functions: `Ref`, `Fn::GetAtt`, `Fn::Sub`, `Fn::Join`, `Fn::Split`, `Fn::Select`, `Fn::If` and the other condition functions, `Fn::FindInMap`, `Fn::GetAZs`, `Fn::Base64`, `Fn::Cidr`, `Fn::ImportValue`, and the pseudo parameters (`AWS::Region`, `AWS::AccountId`, `AWS::StackName` and the rest). A template that uses something unsupported is rejected when it's validated, never half-deployed.
- **Resource handlers.** Each resource type has a handler with create, update, delete and read, and declares which property changes need a replacement, as the CloudFormation resource schemas do. Handlers call services through the same Go interfaces their API uses, so a bucket made by a stack is exactly a bucket made by the SDK. A type without a handler fails validation with a clear "not supported yet" error.
- **Stack lifecycle.** Stacks, events, change sets, updates with replacement, rollback on failure, `DeletionPolicy` and `UpdateReplacePolicy`, `DependsOn`, stack policies, termination protection, nested stacks, and drift detection by reading each resource back. State lives in SQLite and progress is driven by the scheduler, so a restart resumes a stack mid-deployment instead of leaving it stuck.
- **Custom resources.** Lambda-backed custom resources are invoked through the emulated Lambda, with the response URL served by NexusStack itself, so CDK's custom resources work.
- **SAM.** The `AWS::Serverless-2016-10-31` transform expands into plain resources before deployment, as AWS does.
- **CDK.** `cdk bootstrap` creates its staging bucket, ECR repository, IAM roles and SSM parameter through ordinary handlers. Then `cdk deploy` uploads assets to the emulated S3 and deploys the synthesized template. No CDK-specific code is needed beyond those handlers.
- **Speed.** Resources become ready as soon as their service says so, which is usually at once, so a stack that takes minutes on AWS deploys in seconds.

**Conformance and testing**

The conformance table covers resource types as well as API operations, with each type's supported properties and gaps. Every handler needs a unit test for create, update with and without replacement, delete and rollback, plus a template in the end-to-end suite deployed through the real AWS CLI. CDK and SAM sample apps run in CI, as section 7 describes.

**Order of work**

The engine starts right after M1, covering the services that already exist: S3, SQS, DynamoDB, IAM and STS. From then on, a service isn't finished until its resource types have handlers, so CloudFormation coverage grows with the services instead of arriving all at once in M3. M3 then completes it with nested stacks, custom resources, SAM and the CDK sample app.

### Scope recommendation

The blueprint names 14 services in its table, plus 4 pasted into the Cognito row, and says "12" in the licensing section. It also **omits services that most workloads need:**

| Missing | Why it matters |
|---|---|
| **STS** | SDKs and Terraform commonly call it; `AssumeRole` and `GetCallerIdentity` are near-universal |
| **API Gateway** | Used in the blueprint's own tracing example; the usual front door to Lambda |
| **KMS and Secrets Manager** | Common in any security-conscious application |
| **CloudFormation** | Required for CDK and SAM deployments |

Proposed order, with each stage usable on its own:

| Stage | Services | Done when |
|---|---|---|
| **M0 Kernel** | Ingress, kernel, code generation, CLI, testcloud, CI with all test gates | An SDK call round-trips through a generated service, with the 100% coverage gate active |
| **M1 Core** | STS, IAM (audit mode), S3, SQS, DynamoDB | Official SDK suites pass; Terraform applies a sample stack |
| **M1.5 CloudFormation engine** | Templates, intrinsic functions, stacks, change sets, rollback, and resource handlers for the M1 services | The AWS CLI deploys, updates and deletes a template of buckets, queues, tables and roles. Every later service adds its resource types |
| **M2 Serverless** | Lambda (Node.js 22 and 24, Python, Java, Go, LLRT), SNS, EventBridge, CloudWatch, API Gateway | A sample event-driven app runs unchanged, and every runtime version passes the shared suite |
| **M3 Application** | Step Functions, Cognito, KMS, Secrets Manager; CloudFormation nested stacks, custom resources and SAM | CDK and SAM deploy the sample app |
| **M4 Containers and data** | RDS, ECS, Fargate | A containerized app with a real database runs |
| **M5 Developer experience** | Live Lambda debugging from VS Code, for Node.js, Python, Java and Go | A breakpoint in each supported runtime stops a real invocation, confirmed by automated tests |
| **Phase 2** | EKS, VPC, CloudFront, Auto Scaling, Beanstalk | Decide based on user demand |

M5 comes after the services, as requested. If the Phase 2 services go ahead, it can stay ahead of them or move after them.

VPC deserves particular caution: accepting the API calls is easy, but truly enforcing security groups across Docker networks is a large project. Start with the API plus simple network isolation, and label it `partial`.

---

## 7. Reliability

### Failure handling

| Failure | Behavior |
|---|---|
| A service panics | Supervisor contains it, returns a 500 in AWS format and restarts with backoff; other services keep running |
| A service keeps crashing | Marked `degraded`; its calls fail fast with a clear error rather than hanging |
| Whole process crashes | On restart: SQLite recovers, the outbox resumes, labelled containers are adopted or removed |
| Docker unavailable | In-process services keep working; container services return a clear error; retried in the background |
| Disk full | Writes fail with an actionable error; the dashboard warns at a threshold; quotas are configurable |
| Overload | Bounded queues return AWS-style throttling errors, so SDK retry logic behaves normally |
| Older state on upgrade | Versioned migrations with an automatic backup first; a newer state version refuses to run on an older binary |

The blueprint uses "circuit breaker" to mean "restart crashed engines". Those are two mechanisms: a **supervisor** restarts things, and a **circuit breaker** stops sending calls to something failing. The design uses both.

### Snapshots

1. Pause writes briefly at a service boundary.
2. Copy each database with SQLite's online backup.
3. Write a manifest listing databases, blob hashes, schema versions and NexusStack version.
4. Package the result as a compressed, optionally encrypted archive.

Because blobs are immutable, unchanged blobs need no copying. The format is a versioned, documented contract, since teams will keep these files for a long time.

### Testing

All code must reach 100% coverage, enforced in CI from the first commit, with mutation testing to confirm that the tests check real behavior. CI also blocks a new feature that's missing its required tests. The [testing strategy](TESTING.md) has the full rules, and these are the main layers:

| Layer | Runs | Purpose |
|---|---|---|
| Unit and fuzz tests | Every commit | Fuzz all parsers, since they accept untrusted input |
| Official SDK suites (Go, JS, Python, Java), plus the SDK bundled with LLRT | Every PR | Real client compatibility |
| Lambda runtime conformance suite (every runtime version, x86_64 and arm64) | Every PR | Same behavior across runtimes, apart from documented differences |
| Recorded AWS fixtures | Every PR | Parity checks with no credentials or cost |
| Terraform, CDK and SAM sample stacks | Every PR | The way people really use this |
| Crash tests that kill the process mid-write | Nightly | Proves the durability claims |
| Live parity against real AWS | Nightly, in an isolated account with a budget cap | Detects AWS behavior changes |

Live parity is limited to a dedicated account, and those credentials exist only in that CI job.

---

## 8. Security

### Two separate concerns

**Emulated IAM** tests whether your application's policies are correct. **NexusStack security** protects the machine it runs on. Emulated IAM is not a security boundary for NexusStack itself.

### Threat model

| Threat | Mitigation |
|---|---|
| **A malicious website calls the local API** through the developer's browser (DNS rebinding, CSRF) | Host allowlist, Origin checks, no permissive CORS by default, separate admin port with a token |
| **Docker socket abuse**, since socket access is effectively root on the host | Core mode has no socket access at all. Full mode gives it only to the guard sidecar, which inspects each request; never mounted into `nexus` or user containers; rootless Docker and Podman supported |
| **Container escape from user code** | Dropped capabilities, `no-new-privileges`, default seccomp, CPU, memory and PID limits, per-instance networks |
| **Exposure on the network** | Binds to `127.0.0.1` only; a non-loopback bind requires TLS and authentication, and refuses to start without them. The one exception is `NEXUS_BIND_MODE=container`, where the published port on the host is limited to loopback |
| **SSRF through webhooks** (SNS HTTP subscriptions, Lambda egress) | Egress policy blocks link-local metadata addresses and, by default, private ranges |
| **Real cloud credentials leak** | Log redaction of credentials and tokens; `nexus run` injects dummy credentials so real ones aren't sent in the first place |
| **Tests accidentally hit real AWS** | **Confirmed risk:** AWS CLI 1.46.1 ignored `AWS_ENDPOINT_URL` in testing and called real AWS. `nexus run` must therefore not trust that variable: it injects dummy credentials, sets every endpoint form the tool supports, and blocks real AWS hosts through a proxy variable, so a stray call fails instead of leaving the machine. `nexus doctor` warns about real-looking credentials |
| **Stolen local CA key** | Per-install CA, name-constrained to NexusStack hostnames, key file `0600`; not installed in the system trust store by default (use `AWS_CA_BUNDLE`) |
| **Debug ports**, which let anyone who can reach them run code in a function's container | Off unless requested per function through the admin API; the guard publishes them on loopback only; sessions end after 30 minutes idle and are shown in status, the dashboard and logs; can be turned off by central policy |
| **Malicious input to parsers** | Generated parsers, size limits, XML entity expansion disabled, continuous fuzzing |
| **Path traversal through object keys** | Content-addressed storage means user input never forms a file path |
| **Malicious snapshot files** | Manifest and hash checks; safe extraction; signature checks for team snapshots |
| **Compromised release or dependency** | Signed releases, SBOM, build provenance, pinned image digests, `govulncheck` in CI |

### Signature checks

Signatures are off by default, because a local tool needs to work with dummy credentials. Setting `NEXUS_AWS_CREDENTIALS` makes every request prove it holds a listed secret key, which suits shared instances and catches clients signing incorrectly. In that mode:

- The signature must cover `host`, `x-amz-date` and every other `x-amz-*` header, so `X-Amz-Target` can't be changed without invalidating it.
- The body must match its declared hash, and requests more than 15 minutes old or ahead are rejected, as on AWS.
- Verification is tested against the official AWS signer with random requests, and against two independent clients: the Go SDK and the AWS CLI.

This isn't emulated IAM. It proves who is calling, not what they're allowed to do.

### Secure defaults

| Setting | Default |
|---|---|
| Listen address | Loopback only |
| Admin API | Token required for everything except health checks, created at first start with `0600` permissions. A file other users can read is refused |
| Dashboard login | One-time URL from `nexus ui` |
| Telemetry to any outside service | Off; no account required |
| Privileged containers | Refused unless `--allow-privileged` is set |
| Third-party plugins | Not supported in v1; compiled-in only |

**EKS requires special handling.** k3s runs only on Linux and generally needs a privileged container, so it can't truly be "embedded" in the binary on macOS, as the blueprint implies. Running it means accepting a privileged container on the developer's machine. It should be an explicit opt-in, and the docs should say why. The design standardizes on k3s run in a container, dropping the blueprint's `kind` and `Minikube` alternatives.

### Emulated IAM

Three modes, so teams can adopt it gradually:

| Mode | Behavior |
|---|---|
| `off` (default) | No evaluation, for the easiest first run |
| `audit` | Evaluates and logs what **would** be denied, but allows the call |
| `enforce` | Denies, with AWS-shaped errors |

The blueprint's "Explicit Deny > Allow > Implicit Deny" is correct but not complete. Real evaluation also involves resource policies, permission boundaries, session policies, SCPs, conditions and variables. Start with identity and resource policies plus common conditions, and publish what isn't covered, because a false "allowed" gives false confidence. `audit` mode is also a useful product feature in itself: it helps generate least-privilege policies.

### Enterprise features

| Need | Approach |
|---|---|
| SSO, SCIM | In the separate commercial control plane, not in the local binary |
| Audit log | Append-only structured log of admin actions and policy decisions, exportable |
| Central policy | Signed org config that can lock settings, such as allowed images or forbidding privileged mode |
| Air-gapped use | Offline bundle containing the binary and images, plus private registry support |
| Compliance | Published threat model, SBOMs, a vulnerability disclosure process and an external penetration test before the enterprise launch |

---

## 9. Ease of use

### Docker is the primary install

`docker compose up -d` is the supported way to install. The steps are in [INSTALL.md](INSTALL.md), and the files are in [deploy/](../deploy/).

| Mode | Command | Docker socket |
|---|---|---|
| **Core** (default) | `docker compose up -d` | None |
| **Full** (adds Lambda, RDS, ECS) | `docker compose -f compose.yaml -f compose.containers.yaml up -d` | Held only by the guard |

Running in a container changes four parts of the design:

- **The guard.** Allowing `nexus` to create containers directly would mean a bug in it could start a privileged container on the host. So a small `guard` sidecar holds the socket and inspects each request body, refusing privileged mode, host mounts, host networking and anything without the NexusStack owner label. Generic socket proxies filter by endpoint and can't check request bodies, so we build this ourselves, using the same image.
- **Network separation.** `nexus-control` connects only `nexus` and the guard. User containers join `nexus-runtime`, so they can reach NexusStack's APIs but not the guard. `nexus-runtime` has no internet access by default.
- **No host paths.** `nexus` and sibling containers don't share a filesystem view, so Lambda code is copied in through the Docker API instead of bind mounted.
- **Port binding.** `nexus` listens on all interfaces inside its container, and Compose publishes the ports on `127.0.0.1` only.

The guard reduces the risk but doesn't remove it: a compromised guard has full socket access. It's kept small, heavily fuzzed and unreachable from user containers for that reason.

### CLI

The same binary also runs directly without Docker, and it's available inside the container.

```sh
nexus up                           # Starts in about a second
nexus run -- terraform apply       # Injects endpoint and dummy credentials
nexus run -- npm test              # Works with any tool
nexus status                       # Services, resources, health
nexus doctor                       # Diagnoses Docker, ports, credentials, disk
nexus snapshot save demo           # Save state
nexus snapshot restore demo        # Restore state
nexus reset                        # Clean slate
nexus ui                           # Prints a one-time dashboard sign-in link
nexus lambda debug create-order --watch   # Live debugging from VS Code (planned for M5)
```

- **Few code changes.** Applications set one endpoint in their client configuration. `AWS_ENDPOINT_URL` can avoid even that, but only for tools confirmed to honor it (see the threat model).
- **Errors that explain the fix.** For example: "Lambda needs Docker, which isn't running. Start Docker Desktop, then retry."
- **Optional config.** A `nexus.yaml` can be committed to a repo for shared seed data and enabled services. Zero config must always work.
- **CI integrations.** A GitHub Action, a Testcontainers module and a Docker image with random ports and ephemeral state.
- **Lazy services.** Services start on first use, so a developer using only S3 pays only for S3.

### Dashboard

The dashboard uses React, Vite and Tailwind, embedded in the binary, and speaks only to the admin API. Data edits go through the same service logic as SDK calls, so a dashboard write can't bypass validation or skip triggering events.

It launches with a light theme (white and blue) and a dark theme (dark and green). Because it displays untrusted stored data, it's treated as a security-sensitive surface. See the [dashboard spec](DASHBOARD.md) for themes, layout and security rules.

---

## 10. Observability

The blueprint proposes embedding Grafana Loki and Tempo. **This design replaces that, for two reasons:**

1. **Licensing.** Loki and Tempo have been licensed under AGPL-3.0 since 2021. Embedding them in the binary conflicts with an Apache 2.0 core and a proprietary enterprise edition. This needs legal confirmation, but the risk is high enough to avoid.
2. **Weight.** They would work against the startup and memory targets.

Instead:

- Logs and trace spans go to a size-capped local store, and the dashboard provides log tailing and trace waterfalls.
- `X-Amz-Trace-Id` and W3C trace context propagate across every service hop.
- OTLP export lets anyone send data to their own Grafana, Jaeger or Datadog. A `nexus up --with-grafana` option can run Grafana's images as separate containers.
- NexusStack also reports its own metrics at the admin API in Prometheus format.

The health endpoints move to the admin port (`/health`, `/ready`), keeping the data plane purely AWS-shaped.

---

## 11. Code structure

```
nexusstack/
  cmd/nexus/              CLI and server entry point
  kernel/                 Neutral primitives; must not import providers/
    store/ blob/ queue/ events/ scheduler/ container/ telemetry/ supervisor/ snapshot/
  ingress/                TLS, HTTP/2, Host and Origin checks, limits
  admin/                  Admin API and health
  policy/                 Policy engine interface
  providers/
    aws/                  One folder per cloud; gcp/ and azure/ follow the same shape
      aws.go  sigv4.go    Request routing and signature checks shared by every service
      codegen/            Smithy-based generator
      protocols/          Wire protocols (awsjson, awsquery, ...)
      awserr/             AWS-shaped errors
      services/
        sqs/              Everything for one service lives in its folder:
          model.json        AWS API model it is generated from
          model.source      Commit of the model in aws-sdk-go-v2
          conformance.json  Which operations are implemented and how they're tested
          sqs.go            Hand-written behavior, with its tests beside it
          api/              Generated by `make generate`; never hand-edited
          testdata/         Fixtures, including the migration checksums
        sts/  iam/  s3/  dynamodb/  lambda/ ...
    testcloud/            Fake provider that keeps the boundary honest
  test/
    e2e/                  Real SDK and binary tests, one file per service
    perf/                 Performance floors
  ui/                     React dashboard
  guard/                  Docker socket filter, kept small
  deploy/                 Docker Compose files
  docs/
```

A contributor working on one service should find everything for it in `providers/<cloud>/services/<name>/`, plus its end-to-end tests in `test/e2e/<name>_test.go`. Code shared across one cloud's services sits beside `services/`, and code shared across clouds belongs in `kernel/`.

The enterprise edition lives in a **separate private repository** that imports public interfaces. The open-source core never depends on it, which keeps the licensing boundary clean.

---

## 12. Key decisions and trade-offs

| Decision | Chosen | Alternative | What we give up |
|---|---|---|---|
| Service placement | In-process, containers when necessary | Every service in a container (blueprint's wording) | One panic could affect others, so we need the supervisor. We gain a fast start and no Docker requirement. |
| Provider abstraction | Shared primitives only | Universal cloud API | Some repeated logic across providers. We gain accuracy. |
| API surface | Generated from models | Handwritten | Up-front generator cost, which delays the first service. It pays off quickly at this scale. |
| Metadata storage | SQLite per service | Single SQLite; Postgres; custom engine | Cross-service transactions, replaced by the outbox. |
| Delivery guarantee | At-least-once | Exactly-once | Consumers can see duplicates, which also matches AWS. |
| Isolation for teams | One instance per user or job | Shared multi-tenant server | Slightly more resource use. We avoid a big security surface. |
| Plugins | Compiled-in | Dynamic third-party plugins | No community plugins at first, and much less supply chain risk. |
| Test coverage | 100% enforced, plus mutation testing | A lower threshold on critical code only | Slower feature work and more test upkeep. No untested code merges. |
| Docker access | Socket-free core, guard for full mode | Mount the socket into `nexus` | One more container and component to build. A bug in `nexus` can't directly start a privileged container. |
| Observability | Built-in store and OTLP | Embedded Grafana stack | Less powerful querying. We gain a clean license and small footprint. |
| Scope | Staged releases | 14 to 18 services at once | Later full coverage, in exchange for depth and reliability. |

---

## 13. Risks

| Risk | Impact | Response |
|---|---|---|
| **Scope.** The API surface is vast, and depth is what earns trust. | High | Staged milestones; publish coverage honestly |
| **Behavior drift** as AWS changes | High | Regenerate models regularly; nightly parity tests |
| **Pure-Go SQLite performance** under write load | Medium | Benchmark during M0; the store interface permits a swap |
| **Docker differences** across Desktop, Colima, Podman and Linux | Medium | Test matrix; `nexus doctor` |
| **Lambda warm target** may be hard on macOS, since Docker runs in a VM | Medium | Measure early; publish results per platform |
| **LLRT changes**, since it's experimental upstream | Medium | Pin the version and checksum; test each upgrade; keep it in the shared suite |
| **Runtime and architecture matrix** multiplies test time (6 runtime versions on 2 architectures) | Medium | Shared suite and cached images; full matrix on merge if PR times grow too long |
| **Debugger support may break** when AWS updates its base images, and LLRT may never be debuggable | Medium | Attach a real debugger in CI for every supported runtime; say clearly where debugging isn't available |
| **Licensing mistakes** in embedded dependencies | High | Automated license scan in CI |

### What to revisit as this grows

- Replace SQLite for DynamoDB if benchmarks fall short.
- Add a shared metadata backend if on-server team use becomes common.
- Add out-of-process plugins if a real community forms.
- Move specific services out of process if crash isolation proves insufficient.

---

## 14. Decisions needed from the project owner

| # | Question | Recommendation |
|---|---|---|
| 1 | Is the staged scope acceptable, starting with STS, IAM, S3, SQS and DynamoDB? | Yes. Depth earns trust. |
| 2 | Team size and timeline? | Needed to turn milestones into dates. |
| 3 | Should Lambda reuse containers by default? | Yes, matching AWS behavior. |
| 4 | Confirm AGPL concerns and trademark use of AWS names with a lawyer? | Yes, before any public launch. |
| 5 | Which provider next, GCP or Azure? | Not needed now; run the throwaway spike on one of them during M0. |

---

## 15. Next steps

1. Review this document and settle section 14.
2. Fix the source blueprint, or mark this document as the replacement.
3. Install Go, which isn't currently on the development machine.
4. Run three short spikes to test the riskiest assumptions:
   - Pure-Go SQLite write throughput, per-service databases and crash recovery
   - Generating one service (SQS, using the `json` protocol) from Smithy models
   - Lambda warm invocation overhead through Docker on macOS
5. Begin M0.
