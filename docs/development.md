# Development

## Requirements

- Go 1.26 or newer (`go.mod`), at its latest patch release: `govulncheck` flags the standard
  library of older patches
- golangci-lint v2.16.0 (https://golangci-lint.run/welcome/install/)
- gno v1.9.0, built from source (needs git and make; on Linux or macOS, see Verify):

  ```sh
  git clone --depth 1 --branch v1.9.0 https://github.com/gnolang/gno.git gno-src
  make -C gno-src/gnovm install
  gno version
  ```

  `go install` puts the binary in `$(go env GOBIN)`, or `$(go env GOPATH)/bin` when `GOBIN` is
  empty; that folder must be on your `PATH`. Keep the `gno-src` folder: gno reads its standard
  library from there.

## Verify

```sh
go build ./...
go vet ./...
golangci-lint run
go test ./...
cd gno && gno lint ./... && gno test ./...
```

The Go tests replace the chain with fake data. One more test runs the provider against a local
chain. Install `gnodev` and `gnokey` from the same `gno-src` clone, start the chain in one
terminal and run the test in another:

```sh
make -C gno-src/contribs/gnodev install
make -C gno-src/gno.land install.gnokey
cd gno && gnodev local -no-web ./p/chit/v1 ./r/chit/v1
CHIT_GNODEV=1 go test -tags integration -run Gnodev ./provider/ ./agent/
```

The provider test opens a channel, pays three calls plus one that fails and is not charged,
settles, checks that a second settle sends nothing, closes the channel and checks the provider
then refuses it. The agent test creates a session for a fresh key, limited to the Chit realm.
The agent then pays three calls through a real provider, opening its channel from that
session, and closes the channel with it.

The Gno tests take a few seconds. The first run downloads the realm's dependencies
(`gno.land/p/nt/avl/v0` and the test helpers) from the `gnoland-1` RPC into the gno module
cache. On Windows, gno v1.9.0 fails that download with `bad pkg path`; run the Gno step on
Linux or macOS (CI runs it on Linux).
