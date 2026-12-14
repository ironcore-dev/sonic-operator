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
