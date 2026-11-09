# NexusStack

NexusStack runs cloud APIs on your machine, so you can build and test without a cloud account. It starts with AWS and is designed to support GCP and Azure later.

**Status:** early development. Today it has part of SQS, DynamoDB, STS and IAM, with the foundations for more services. See [what's built so far](docs/ARCHITECTURE.md#build-status).

## Try it

You need Docker and the AWS CLI. These are dummy credentials, and `--endpoint-url` is required: without it, the AWS CLI can send your calls to real AWS.

```sh
docker build -t nexus:dev .
NEXUS_IMAGE=nexus:dev docker compose -f deploy/compose.yaml up -d --wait

export AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_DEFAULT_REGION=us-east-1
aws --endpoint-url http://localhost:4750 sqs create-queue --queue-name demo
```

## Develop

You need Go, plus Docker for the image test.

| Command | What it does |
|---|---|
| `make` | Lint, all tests and the 100% coverage gate |
| `make check` | Run the feature gates |
| `make generate` | Regenerate service code from the AWS models |
| `make fuzz` | Fuzz the parsers |
| `make mutation` | Check that the tests catch deliberately broken code |
| `make perf` | Fail on a large performance regression |
| `make bench` | Run the performance benchmarks |
| `make docker-e2e` | Build the image, run it through Compose, and drive every service with the AWS CLI, including a restart |
| `make ci` | Run CI's checks locally for the groups your branch changes, including `make docker-e2e` |
| `make ci-quick` | The same without mutation testing and fuzzing, for each change while you build a batch |

To add an operation, run `go run ./cmd/nexus-dev new operation sqs ChangeMessageVisibility`, and follow what it prints.

## Docs

- [Architecture](docs/ARCHITECTURE.md)
- [Install guide](docs/INSTALL.md)
- [Testing strategy](docs/TESTING.md)
- [API coverage](docs/COVERAGE.md)
- [Dashboard spec](docs/DASHBOARD.md)

## License

NexusStack is licensed under the [Apache License 2.0](LICENSE). It includes third-party material, listed with its licenses in [NOTICE](NOTICE). This includes the AWS API models, the `model.json` file in each service folder, from [aws-sdk-go-v2](https://github.com/aws/aws-sdk-go-v2) at the commit in that folder's `model.source`.
