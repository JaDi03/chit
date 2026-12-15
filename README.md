# Chit

Pay-per-call channels for AI agents on Gno.land. An agent signs a receipt for each API call
off-chain, and the provider collects all of them in a single on-chain transaction.

Status: built for the Gnome Tavern hackathon. The package and the realm run on the `onyx-1`
testnet; `gnoland-1` (mainnet) is not deployed yet.

## Deployments

On `onyx-1` (Gno v1.9.0-rc.2), deployed from the code in this repository and enabled by the
network's package checker on 2026-12-15:

- Realm: [`gno.land/r/g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4/chit/v1`](https://onyx.testnets.gno.land/r/g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4/chit/v1),
  uploaded at block 1871648 in transaction
  [`132062766E966102C084C4C72F7B40630FDD9B3F262401D731196CFB9496C186`](https://gnoscan.io/transactions/details?txhash=EyBidm6WYQLAhMTHL3tAYw%2Fdmz8mJAHXMRls%2B5SWwYY%3D&chainId=onyx-1).
- Package: [`gno.land/p/g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4/chit/v1`](https://onyx.testnets.gno.land/p/g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4/chit/v1),
  uploaded at block 1871601 in transaction
  [`E6D020399A7664324CE669DE0110B724D02A633CE828190B91B2798F928278DC`](https://gnoscan.io/transactions/details?txhash=5tAgOZp2ZDJM5mneARC3JNAqYzzoKBkLkbJ5j5KCeNw%3D&chainId=onyx-1).

Each page links to the source that runs on chain, and GnoScan lists the files each
transaction uploaded. `chain/networks.json` already points `onyx-1` at this realm.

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
- `agent`: the Go package an AI agent uses to pay those APIs, and `cmd/chit`, the owner's
  command to list, close and reclaim the agent's channels, pay an API from the terminal, or
  let a chatbot pay through MCP (see "Pay for an API" below).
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

## Pay for an API

The agent pays from a session account of its owner. A session is a key of its own with a
spending cap, an expiry, and a list of what it may call: here only the Chit realm. The coins
leave the owner's wallet only when the agent opens a channel. The owner creates it once with
`gnokey`, replacing `owner` with their key name:

```sh
gnokey add agent-session
gnokey list    # copy the gpub1... public key of agent-session
gnokey maketx session create -pubkey <gpub1...> -expires-at 30d \
  -allow-paths vm/exec:gno.land/r/g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4/chit/v1 \
  -spend-limit 50000000ugnot -gas-fee 1000000ugnot -gas-wanted 3000000 \
  -broadcast -chainid gnoland-1 -remote https://rpc.gno.land:443 owner
```

The cap covers channel deposits, the gas of each transaction and the storage each channel
takes. Shortened from `agent/example_test.go`:

```go
signer, _ := agent.SessionSigner("", "agent-session", password, ownerAddress, net.ChainID)
client, _ := chain.Dial(net, signer, 30*time.Second)
store, _ := agent.OpenStore("agent.db")
a, _ := agent.New(agent.Config{Network: net, MaxPrice: 1000, ChannelDeposit: 100_000},
	store, client, "agent.db")

resp, err := a.Pay(ctx, req)
```

`Pay` sends the request. On a `402` it takes the chit offer for its own network and realm,
never one the API names elsewhere, and refuses a price above `MaxPrice`. If it has no channel
with that API, it opens one with `ChannelDeposit` and a fresh receipt key, then sends the
request again with a receipt for the running total. Each channel lasts 7 days unless you set
`ChannelLife`, and at most `MaxChannels` (10) are open at once.

A few rules keep the owner's money safe:

- Receipts go only over HTTPS (plain HTTP only to localhost), and never follow a redirect.
- Before a receipt is sent, it and its channel key are written to `agent.db`. A call with no
  answer, or one that failed with 400 or more, sends the same receipt next time, and the API
  charges it once.
- One call adds at most one price to what the API can collect. When the API refuses a receipt
  sent again as too low, the next receipt goes on top of it. When it refuses a new receipt as
  too low, it may hold an earlier receipt the agent sent and never heard back about (for
  example before a dearer call): the agent tries the price on top of up to 3 such receipts,
  lowest first, on the same channel only. If none fits, the call is refused, and a channel too
  full for it is set aside so the next call opens another. Closing a channel pays only the
  highest receipt the API served; if the API holds a higher one, it can still settle it
  before the channel's settle deadline. Any other refusal comes back to you as a
  `RefusedError`.
- The API saying a channel ended is checked on chain: the agent leaves a channel only when the
  realm shows it closed, expired or used up. A channel still being opened is looked up by its
  transaction before another is opened, and it counts toward `MaxChannels` until it is found,
  refused, or too close to its expiry for the realm to take it.

`agent.db` holds each channel's key unencrypted. Anyone who reads it can pay that channel's
API up to its deposit, and nobody else, so keep it private: on Linux and macOS the file is
created readable only by you. One `Agent` runs per file.

The owner uses the `chit` command, which signs with the same session, even while the agent
runs:

```sh
go install github.com/JaDi03/chit/cmd/chit@latest
export CHIT_KEY_PASSWORD=...   # the agent-session key's password
chit -key agent-session -owner g1... channels
chit -key agent-session -owner g1... close 12
chit -key agent-session -owner g1... reclaim
```

In PowerShell, set the password with `$env:CHIT_KEY_PASSWORD = "..."`. The defaults are
`-network gnoland-1` and `-db agent.db`.

`close` stops the agent signing on that channel, then closes it on chain with the latest
receipt the API served. The rest of a channel returns to the owner 24 hours
after it ends (its close or its expiry), with `reclaim` or with `ReclaimDue` running about once
an hour in the agent's process. Gas for `onyx-1` and `gnoland-1` is not measured yet: set
`OpenGasWanted`, `OpenGasFee`, `CloseGasWanted` and `CloseGasFee` on the `chain.Network` there,
and give `chit` the gas for `close` and `reclaim` with `-close-gas-wanted` and `-close-gas-fee`.
Without gas, `close` changes nothing and says so.

### Pay from the terminal or a chatbot

`chit pay` and `chit mcp` are an agent of their own, with the owner's limits as flags.
`-max-price` (the most one call may cost) and `-deposit` (what each new channel locks) are
required, and `-max-channels` defaults to 10. On networks without measured gas, add
`-open-gas-wanted` and `-open-gas-fee` for opening channels.

```sh
chit -key agent-session -owner g1... -max-price 1000 -deposit 100000 pay https://api.example.com/weather
```

The API's answer goes to standard output, so it can be piped. What the call paid, to whom and
on which channel goes to standard error. `-method POST -body '{...}'` sends a JSON body.

`chit mcp` serves the same payments to a chatbot on your computer over MCP (stdio). In the
chatbot's MCP settings, add a server that runs `chit` with these arguments, and give it the
password in its environment:

```json
{
  "command": "chit",
  "args": ["-key", "agent-session", "-owner", "g1...", "-max-price", "1000", "-deposit", "100000", "mcp"],
  "env": { "CHIT_KEY_PASSWORD": "..." }
}
```

`chit mcp` checks the password when it starts, before it reaches the network. The chatbot then
has two tools. `chit_quote` asks an API its price and pays nothing. `chit_pay` sends the API a
GET and pays at most `max_price`, or `-max-price` when the model leaves it out, and never more
than `-max-price`. A `max_price` below 1 is refused. Your chatbot decides how it asks you to
approve each tool call; Chit adds no prompt of its own.

`chit_pay` returns the API's answer only when the API asked for a chit payment, and only if it
is text, cut at 64 KiB. For any other URL, both tools give the model the same short refusal,
whether something answered there or nothing did, so the model cannot use them to look around
your network. The full error goes to the log. Logs go to standard error, never to the MCP
stream. To pay an API with a POST, use `chit pay`.

One agent runs per `agent.db`, so `chit pay` refuses to start while `chit mcp` or your own
agent holds the file. `channels`, `close` and `reclaim` still work.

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

## Deploy the realm

The package goes first, because the realm imports it. Both are uploaded with the `gnokey` from
the same `gno-src` clone. Our deployment uses the namespace
`g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4`. To deploy your own copy, replace it with your key's
address everywhere under `gno/` (the two `gnomod.toml` files and the imports in
`gno/r/chit/v1`) and in the `realm` fields of `chain/networks.json`. On `onyx-1` and
`gnoland-1` the network refuses an upload unless the signing key may use that namespace
(`gno.land/r/sys/names`) and has signed the network's CLA (`gno.land/r/sys/cla`).

First run each upload with `-simulate only`: it sends nothing and prints the gas used, the
storage deposit and a suggested fee for that network. On a local gnodev v1.9.0 the package
used 40,118,038 gas and 39,248 bytes of storage (3,924,800 ugnot of deposit), and the realm
97,833,169 gas and 43,374 bytes (4,337,400 ugnot). Then send it, on `onyx-1` for example:

```sh
cd gno
gnokey maketx addpkg -pkgdir ./p/chit/v1 \
  -pkgpath gno.land/p/g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4/chit/v1 \
  -gas-wanted 50000000 -gas-fee 60000ugnot -max-deposit 5000000ugnot \
  -broadcast -chainid onyx-1 -remote https://rpc.onyx.testnets.gno.land:443 <key>
```

On `onyx-1` and `gnoland-1` an uploaded package stays inactive (`inert`) until the network's
package checker enables it. Look up its path at https://gpas.onyx.testnets.gno.land or
https://gpas.gno.land and wait for `passed`. Then upload the realm the same way, with
`-pkgdir ./r/chit/v1`, its `gno.land/r/...` path, `-gas-wanted 120000000` and
`-gas-fee 140000ugnot`. The key needs enough ugnot for both deposits and fees when the checker
runs, or the verdict is `not enough gnot for storage`.

## License

MIT, see [LICENSE](LICENSE).
