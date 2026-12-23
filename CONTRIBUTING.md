# Contributing

Issues and pull requests are welcome in English or Japanese. 日本語での Issue や Pull Request も歓迎します。

## Ways to help

- **Accounting policy examples.** Describe how a business should book an event, with small round numbers. You do not need to write Go. Use the "Accounting scenario" issue form.
- **Translations.** Most design documents are in Japanese. English translations go in `docs/en/`.
- **Bug reports.** Include the command, the policy and event files, and what you expected.
- **Code.** For anything larger than a small fix, open an issue first. The project says no to features that belong upstream. See the [design principles](docs/en/vision.md#deciding-on-new-features).

## Data and sources

Use synthetic data only. Never include data, documents or code from your employer or customers, in issues, tests or examples. Do not copy text from accounting standards that restrict reuse.

## Development

You need Go 1.26 or later.

```sh
go vet ./...
go test -race ./...
```

Tests that need PostgreSQL are skipped unless you point them at a disposable database. CI always runs them.

```sh
docker run -d --rm --name osl-test -e POSTGRES_PASSWORD=test -p 5432:5432 postgres:17-alpine
OPENSUBLEDGER_TEST_URL='postgres://postgres:test@localhost:5432/postgres?sslmode=disable' go test -race -count=1 ./...
docker stop osl-test
```

To test recovery with Temporal, run `docker compose build app` and then `scripts/test-temporal.sh`.

The gRPC and event contract is in `proto/`. After changing it, run [Buf](https://buf.build/docs/installation) in the repository root:

```sh
buf format -w
buf lint
buf breaking --against '.git#branch=main'
buf generate
```

Commit the generated code in `gen/`. Breaking changes are allowed while the package is `v1alpha1`. Explain them in the pull request.

## Pull requests

- Keep one change per pull request and add a test that fails without it.
- Keep accounting decisions in Go and invariants in the database. Do not duplicate the same logic in both.
- Never weaken append-only records, balanced entries, duplicate protection or period locks.
- Record a change to those rules or to the event contract as an [ADR](docs/adr).
- Before the first stable release, change the contract and the database schema directly. Do not add migrations or compatibility layers.
- Update the Japanese document when behavior changes. Update the English one too if you can, or say in the pull request that you did not.

By submitting a contribution, you agree to license it under the [Apache License 2.0](LICENSE).

Please follow the [code of conduct](CODE_OF_CONDUCT.md).
