# Chit

Pay-per-call channels for AI agents on Gno.land. An agent signs a receipt for each API call
off-chain, and the provider collects all of them in a single on-chain transaction.

Status: under construction for the Gnome Tavern hackathon. Nothing here is deployed yet.

## Layout

- `gno/p/chit/v1`: the receipt package. It encodes and verifies the receipt an agent signs
  for each call, rejects unusable channel keys, computes what a new receipt adds to a channel,
  validates revenue splits, and gives a channel's end (its close or its expiry) and its settle
  deadline (24 hours after the end). It holds no state and moves no funds. The signed byte format is in the package comment of `receipt.gno`.
- `gno/r/chit/v1`: the channels realm, the only holder of channel funds. The owner opens a
  channel with ugnot for one provider, anyone can submit the latest receipt with `Settle` and
  the coins go to the channel's receivers. `Settle` works until 24 hours after the channel
  ends.
  - `Close`: only the owner, once, before the channel expires. It pays the receivers the
    receipt it is given, if that adds to what was already settled. If the owner closes with an
    older receipt, the provider can still settle the latest one during the next 24 hours.
  - `Reclaim`: only the owner, from 24 hours after the channel ends. It pays the receivers the
    receipt it is given, if that adds to what was already settled, then returns the rest to
    the owner and deletes the channel. After that nothing can be settled.
  - Receipts carry no time, so the realm cannot refuse one the agent signs after a close:
    `Settle` pays it during the 24 hours. The agent client must stop signing when the owner
    closes the channel; the realm does not enforce it.

  A session key of the owner can open, close and reclaim for them.
  `GetChannel` returns one channel's key, receivers, amounts and times for providers and agent
  clients (read it with `vm/qeval`). `Render` shows a summary of the realm, one channel, or up
  to 50 channels of an owner.

If the network restricts `ugnot` transfers (the `bank` parameter `restricted_denoms`), every
call that moves coins fails: `OpenChannel` for an owner who is not exempt, `Settle`, a `Close`
that pays a receipt, and a `Reclaim` that pays a receipt or returns a rest. A `Close` with
nothing to pay, and a `Reclaim` of a fully paid channel, still work.
The funds stay in the realm until the restriction is lifted or the realm is exempted. If that
happens after a channel's settle deadline, the provider can no longer settle that channel,
and the unsettled amount goes to the owner when they `Reclaim`, unless the receipt they pass
to `Reclaim` pays it.

## Requirements

- Go 1.25.9 or newer (`go.mod`)
- golangci-lint v2.16.0 (https://golangci-lint.run/welcome/install/)
- gno v1.8.1, built from source (needs git and make; on Linux or macOS, see Verify):

  ```sh
  git clone --depth 1 --branch v1.8.1 https://github.com/gnolang/gno.git gno-src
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
cd gno && gno lint ./... && gno test ./...
```

The Gno tests take a few seconds. The first run downloads the realm's dependencies
(`gno.land/p/nt/avl/v0` and the test helpers) from the `gnoland-1` RPC into the gno module
cache. On Windows, gno v1.8.1 fails that download with `bad pkg path`; run the Gno step on
Linux or macOS (CI runs it on Linux).

## License

MIT, see [LICENSE](LICENSE).
