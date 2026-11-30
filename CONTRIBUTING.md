# Contributing

Bug reports and pull requests are welcome on GitHub at
[joeycumines/ai-concurrency-shaper](https://github.com/joeycumines/ai-concurrency-shaper).

## Setup

You need Go (see `go.mod` for the minimum version) and GNU Make.

## Development

```sh
make build          # compile
make test           # run tests
make lint           # vet + staticcheck + deadcode
make all            # build, then lint + test
make help           # list all targets
```

## Transcoding proofs

`make proof-integration` drives the production stream converters through the
lifecycle simulator, and checks the abstract lifecycle model in
`internal/transcode/verification/` with [Quint](https://quint-lang.org) (TLC
backend, JDK 21 or newer; version pinned in `.tool-versions`) and Z3. The model
is hand-written: proving it says nothing about a converter that does not follow
it. An external tool that is not installed is skipped with a notice;
`PROOF_TEST_ARGS=-require-external-tools` makes that a failure, as CI does.

## License

By contributing, you agree that your contributions will be licensed under the
GNU General Public License v3 (see [LICENSE](LICENSE)).
