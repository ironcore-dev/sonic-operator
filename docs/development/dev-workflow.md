# Development workflow

## Build
```sh
make build
```

## Format and vet
```sh
make fmt
make vet
```

## Lint
```sh
make lint
```

## Tests
```sh
make test
```

The tests with the build tag `integration` run the agent against a real Redis and
the CRD schemas against envtest. CI runs them in their own job:
```sh
SONIC_TEST_REDIS_SERVER=$(command -v redis-server) make test-integration
```
Without `SONIC_TEST_REDIS_SERVER` every test starts a Redis container with Docker,
which takes several minutes longer.

Every driver of a transaction table group (`txn.Group`) must pass the shared suite
in `internal/agent/txn/txntest`: it crashes the driver at each step of a generation
and of the rollback, and checks that the switch is back where it was. See
`TestNetworkTransactionGroupSuite` for how to run a driver under it.

Two intent compiler tests are bounded by default and can be run in full:

- `INTENT_PROPERTY=full` runs the randomized trust-rule test of the intent compiler with all six seeds instead of three (about a minute more). Run it before merging a change of `internal/controller/intent_*.go`:
  `INTENT_PROPERTY=full go test ./internal/controller/ -run TestControllers -ginkgo.focus 'random interleavings'`
- `INTENT_SCALE=<subnets>x<switches>` (for example `300x10`) runs the scale test, which is skipped otherwise:
  `INTENT_SCALE=300x10 go test ./internal/controller/ -run TestControllers -ginkgo.focus 'Intent scale'`

## API docs
```sh
make docs
```

## Local docs preview (VitePress)
```sh
make startdocs
```

## Codegen and manifests
```sh
make generate
make manifests
```
