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
- `provider`: the Go package an API adds to charge per call (see "Charge for an API" below).
  `receipt`, `x402` and `chain` hold the receipt check in Go, the HTTP payment headers and the
  realm client it uses. The wire format is in [docs/scheme-chit.md](docs/scheme-chit.md).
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

## Charge for an API

```sh
go get github.com/JaDi03/chit
```

Wrap each paid route with its price in ugnot. Shortened from `provider/example_test.go`,
which checks every error:

```go
net, _ := chain.LookupNetwork("gnoland-1")
reader, _ := chain.Dial(net, nil, 10*time.Second)
store, _ := provider.OpenStore("chit.db")
p, _ := provider.New(provider.Config{
	Network: net,
	Splits:  "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5:10000",
}, store, reader)

mux.Handle("/weather", p.Protect(1000, weather))
```

`Splits` names who gets paid, with shares in basis points that add up to 10000, written as
`g1...:bps` with no leading zeros. `New` refuses any other spelling, because the realm stores
splits in this form and a channel must match it exactly. An agent that calls `/weather` without
paying gets `402` with the price. When it calls again with a signed receipt, the package checks
the receipt against the channel on chain and writes it to `chit.db` before your handler runs.
The receipt only counts if your handler answers with a status below 400. On a 4xx, a 5xx or a
panic the agent is not charged and may send the same receipt again.

Each channel takes one paid call at a time: a second call on it gets `409` until the first
one returns, however long that takes. A server timeout does not stop a handler that hangs, so
give your handler's own work a deadline (for example `context.WithTimeout` on its outside calls).

To collect, call `SettleAll` with a client that signs with your gnokey key
(`ExampleProvider_SettleAll` in the same file). It sends one `Settle` transaction per channel
with new receipts, and you pay its gas. A channel stays settleable until 24 hours after it
ends (its close or its expiry), so run it more often than that, for example once an hour.
Run it in the same process as your API, with the same `Provider`: `OpenStore` locks
`chit.db` through a `chit.db.lock` file next to it until `Close`, and a second `OpenStore` on
that file fails, from this process or another. Keep `chit.db` on a local disk, where that lock
holds.

Keep `chit.db` private and backed up: the receipts in it are the money you are owed. The network settings (chain ID, RPC URL, realm path, gas for `Settle`) are in
`chain/networks.json`. Gas for `onyx-1` and `gnoland-1` is not measured yet, so set
`SettleGasWanted` and `SettleGasFee` on the `chain.Network` before calling `SettleAll` there.

## Requirements

- Go 1.26 or newer (`go.mod`), at its latest patch release: `govulncheck` flags the standard
  library of older patches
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
CHIT_GNODEV=1 go test -tags integration -run TestAgainstGnodev ./provider/
```

It opens a channel, pays three calls plus one that fails and is not charged, settles, checks
that a second settle sends nothing, closes the channel and checks the provider then refuses it.

The Gno tests take a few seconds. The first run downloads the realm's dependencies
(`gno.land/p/nt/avl/v0` and the test helpers) from the `gnoland-1` RPC into the gno module
cache. On Windows, gno v1.8.1 fails that download with `bad pkg path`; run the Gno step on
Linux or macOS (CI runs it on Linux).

## License

MIT, see [LICENSE](LICENSE).
