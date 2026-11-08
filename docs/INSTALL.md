# Install and Launch NexusStack with Docker

> **Mostly planned.** No image is published yet, so you'd build it from source for now (see the [README](../README.md)). Core mode, part of SQS, DynamoDB, STS and IAM, TLS, signature checks, and the `nexus healthcheck`, `status`, `ca` and `version` commands work today. S3, Lambda, Full mode and the `nexus doctor`, `ui`, `snapshot` and `runtimes` commands described here aren't built yet. `YOUR_RELEASE_HOST` is a placeholder.

## What you need

- Docker Desktop, or Docker Engine with the Compose plugin
- About 2 GB of free memory
- Free local ports 4750 and 4751

## Choose a mode

| Mode | Services | Docker socket access |
|---|---|---|
| **Core** (default) | S3, SQS, DynamoDB, SNS, STS, IAM and other services that run inside NexusStack | None |
| **Full** | Everything in Core, plus Lambda, RDS and ECS | Through the guard container only |

Start with Core unless you need the extra services. Access to the Docker socket is equivalent to root on your machine, so it shouldn't be granted without a reason.

## Install

```sh
mkdir nexusstack && cd nexusstack
curl -fsSLO https://YOUR_RELEASE_HOST/compose.yaml
docker compose up -d
```

To check that it's running:

```sh
docker compose ps
docker compose exec nexus nexus doctor
```

The `nexus` service should show `healthy` within a few seconds.

## Connect your tools

```sh
export AWS_ACCESS_KEY_ID=test
export AWS_SECRET_ACCESS_KEY=test
export AWS_DEFAULT_REGION=us-east-1

aws --endpoint-url http://localhost:4750 sqs create-queue --queue-name demo
aws --endpoint-url http://localhost:4750 sqs list-queues
```

**Always pass `--endpoint-url` to the AWS CLI, and never use real AWS keys with NexusStack.** AWS CLI 1.46.1 ignored the `AWS_ENDPOINT_URL` variable in our testing and sent its calls to real AWS. Dummy credentials are what make that mistake harmless: AWS simply rejects them.

In your application, set the endpoint in the SDK client's configuration. Check any tool that relies on `AWS_ENDPOINT_URL` before trusting it. To confirm where a tool is sending requests, block real AWS with an unusable proxy, which makes any stray call fail immediately:

```sh
HTTPS_PROXY=http://127.0.0.1:9 NO_PROXY=localhost,127.0.0.1 your-command
```

## Open the dashboard

```sh
docker compose exec nexus nexus ui
```

This prints a one-time link to `http://localhost:4751`. Open it to sign in. The link stops working after one use.

## Use TLS

To serve cloud APIs over HTTPS and HTTP/2, start NexusStack with TLS on, then give your tools its local CA certificate:

```sh
NEXUS_TLS=on docker compose up -d
docker compose exec -T nexus nexus ca > nexus-ca.pem

export AWS_CA_BUNDLE="$PWD/nexus-ca.pem"
aws --endpoint-url https://localhost:4750 sqs list-queues
```

The CA is created once per install. It can only issue certificates for local names (`localhost`, `nexus`, `*.nexus.localhost`, `127.0.0.1` and `::1`), so even a stolen key couldn't impersonate a real website. Avoid adding it to your system's trust store: pointing individual tools at the file is enough. The admin API stays on plain HTTP, so keep it on loopback.

## Require real signatures

By default, NexusStack accepts any credentials. For a shared instance, list the keys it should accept, as `key:secret` pairs separated by commas:

```sh
NEXUS_AWS_CREDENTIALS=AKIDEXAMPLE:examplesecret docker compose up -d
```

Requests must then be correctly signed by one of those keys. Use keys made up for NexusStack, never real AWS keys.

## Check the instance

```sh
docker compose exec nexus nexus status
```

This shows each service's coverage and any failing background tasks. It reads the admin token from the data directory, so it works only for someone who can already read that directory. The token is in `admin-token` there, if you call the admin API directly.

## Add Lambda, RDS and ECS

Download `compose.containers.yaml` next to `compose.yaml`, then run:

```sh
curl -fsSLO https://YOUR_RELEASE_HOST/compose.containers.yaml
docker compose -f compose.yaml -f compose.containers.yaml up -d
```

This starts a small guard container that holds the Docker socket and refuses unsafe requests, such as privileged containers or host folder mounts.

### Lambda runtimes

Lambda supports Node.js 22 and 24, Python, Java, Go and LLRT. Each runtime's image downloads the first time a function uses it, which makes that first run slower. To download them ahead of time:

```sh
docker compose -f compose.yaml -f compose.containers.yaml exec nexus nexus runtimes pull
```

| Runtime | Set `Runtime` to | Your package needs |
|---|---|---|
| Node.js 22 | `nodejs22.x` | Your code, with a handler such as `index.handler` |
| Node.js 24 | `nodejs24.x` | Your code, with a handler such as `index.handler`. Handlers must be `async` or synchronous, because AWS dropped callback-style handlers on this version |
| Python | `python3.13` | Your code, with a handler such as `app.handler` |
| Java | `java21` | A JAR or zip, with a handler such as `com.example.Handler::handleRequest` |
| Go | `provided.al2023` | A compiled binary named `bootstrap`, built for the function's architecture |
| LLRT | `provided.al2023` | The LLRT `bootstrap` and your code. To have NexusStack add the `bootstrap`, tag the function `nexus:runtime=llrt` (local only; real AWS still needs it in the package) |

## Everyday commands

Add `-f compose.yaml -f compose.containers.yaml` to these if you're running Full mode.

| To do this | Run this | Your data |
|---|---|---|
| Pause it | `docker compose stop` | Kept |
| Resume it | `docker compose start` | Kept |
| Remove the containers | `docker compose down` | Kept in the volume |
| View logs | `docker compose logs -f nexus` | Not affected |
| Upgrade | `docker compose pull && docker compose up -d` | Kept, with a backup before migration |
| Save a snapshot | `docker compose exec nexus nexus snapshot save demo` | Copied to a snapshot |
| Restore a snapshot | `docker compose exec nexus nexus snapshot restore demo` | **Replaced** by the snapshot |
| Delete everything | `docker compose down -v` | **Permanently deleted** |

## Configuration

Set these in your shell or in a `.env` file next to `compose.yaml`.

| Setting | Default | Purpose |
|---|---|---|
| `NEXUS_IMAGE` | Pinned release | Use a different image, such as one from a private registry |
| `NEXUS_PROFILE` | `dev` | `dev`, `ci` (temporary state) or `durable` (safest writes) |
| `NEXUS_MEMORY` | `2g` | Memory limit for the `nexus` container |
| `NEXUS_TLS` | `off` | `on` serves cloud APIs over HTTPS |
| `NEXUS_AWS_CREDENTIALS` | Empty | `key:secret` pairs. If set, requests must be signed by one of them |

## Run in CI

```sh
docker run -d --name nexus --read-only --tmpfs /tmp --tmpfs /var/lib/nexus \
  -e NEXUS_BIND_MODE=container -e NEXUS_PROFILE=ci \
  -p 127.0.0.1:4750:4750 \
  ghcr.io/jyotipmishra/nexusstack:0.1.0
```

Pin the image to a digest in CI, so a pipeline always tests against the same build. State lives in memory and disappears with the container.

## Troubleshooting

| Problem | Fix |
|---|---|
| `port is already allocated` | Another program is using 4750 or 4751. Stop it, or change the left-hand port in `compose.yaml` and update `AWS_ENDPOINT_URL` to match. |
| `Could not connect to the endpoint URL` | Run `docker compose ps` to check that `nexus` is healthy, and check the endpoint URL you passed. |
| `InvalidClientTokenId` or `UnrecognizedClientException` | If `NEXUS_AWS_CREDENTIALS` is set, your access key isn't in that list. If it isn't set, your call went to real AWS, which rejected the dummy credentials: pass `--endpoint-url`, or set the endpoint in your SDK client. |
| `SignatureDoesNotMatch` | Your secret key doesn't match the one in `NEXUS_AWS_CREDENTIALS`. |
| `CERTIFICATE_VERIFY_FAILED` or `certificate signed by unknown authority` | Your tool doesn't trust the local CA. See [Use TLS](#use-tls). |
| `can be accessed by other users` | A secret file has loose permissions. Run `chmod 600` on it, or delete it to create a new one. |
| An S3 bucket name won't resolve | Set your client to path-style S3 addressing. Run `nexus doctor` for details. |
| "Lambda needs Docker access" | You're in Core mode. Start Full mode as shown above. |
| A function fails with an architecture error | Rebuild the package for your machine's architecture, or set the function's `Architectures` to match. |
| A handler that takes a `callback` works on Node.js 22 but fails on 24 | This matches AWS. Rewrite it as `async (event, context) => { ... }`, or stay on `nodejs22.x`. |
| A Java function runs out of memory | Raise `NEXUS_LAMBDA_MAX_MEMORY` and the function's `MemorySize`. |
| An LLRT function fails on a missing module | LLRT supports only part of the Node.js API. Replace that module, or use the Node.js runtime. |
| The dashboard says the sign-in link has expired | Run `docker compose exec nexus nexus ui` to get a new one. |
