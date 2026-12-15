# Chit

Pay-per-call channels for AI agents on Gno.land. An agent can pay an API hundreds of times
off-chain, and the chain sees only two transactions: one to open the channel and one to collect.
That one collect is atomic and can split the money between up to four receivers, so an author,
a host and a data provider all get paid in the same transaction, or none of them does.

Status: built for the Gnome Tavern hackathon. The package and the realm run on the `onyx-1`
testnet; `gnoland-1` (mainnet) is not deployed yet.

An agent that pays for each API call with an on-chain transfer pays a fee and waits for a block
every time. With Chit, the agent's owner locks a deposit once in a channel for one API. The
agent then pays each call with a signed receipt that travels in the HTTP request, and the API
collects the latest receipt when it wants, in one transaction. The money stays in the owner's
wallet until a channel opens, and after that only the realm holds it. Chit speaks the open
HTTP 402 protocol (`x402` v2) with its own payment scheme,
[`chit`](docs/scheme-chit.md).

Try it without a wallet: the [live demo](https://chit.wipdev.xyz) opens real channels on
`onyx-1` against two example APIs, pays them off-chain and closes them.

## What makes Chit different

- **One transaction for hundreds of calls.** Each receipt carries the running total, so the
  API settles only the latest one and the realm pays what it adds above the settled amount
  (`Payable` in [gno/p/chit/v1/amount.gno](gno/p/chit/v1/amount.gno)).
- **Up to four receivers, paid in the same transaction.** A channel fixes its receivers and
  their shares when it opens (`MaxReceivers` in
  [gno/p/chit/v1/split.gno](gno/p/chit/v1/split.gno)), and one `Settle` pays all of them at
  once, or none if it fails (`payReceivers` in [gno/r/chit/v1/chit.gno](gno/r/chit/v1/chit.gno)).
  On `onyx-1`, one close paid 17600 and 4400 ugnot to two receivers in transaction
  [`0o1Azfu...`](https://gnoscan.io/transactions/details?txhash=0o1AzfuDsbqAsTPn2QX67UirX%2FFqBGfmePMSepTijKU%3D&chainId=onyx-1)
  (Events tab).
- **No vault and no operator.** The owner's coins stay in their own wallet until the agent opens
  a channel; from then on only the realm holds them. Chit takes no fee: the realm sends the
  whole amount to the receivers.
- **The agent never holds the owner's key.** It pays with a session key that the chain limits
  to a spending cap, an expiry and the Chit realm.
- **An API starts charging with one line per route.** No contract to deploy and no sign-up:
  `go get`, then `p.Protect(price, handler)` (`Protect` in
  [provider/provider.go](provider/provider.go)).
- **Three ways to pay.** From your own Go code (`agent` package), from the terminal
  (`chit pay <url>`), or from a desktop chatbot over MCP (`chit mcp`), all with the same
  session and limits ([cmd/chit](cmd/chit)).
- **A receipt is only good where it was signed.** The signed bytes include the network and the
  realm, so a receipt for `onyx-1` pays nothing on `gnoland-1` (`EncodeReceipt` in
  [gno/p/chit/v1/receipt.gno](gno/p/chit/v1/receipt.gno)).

## How it works

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/how-it-works-dark.png">
  <img src="docs/images/how-it-works-light.png" alt="Sequence diagram: the owner creates a session key on Gno.land once; the agent opens one channel per API on chain; each call is paid off-chain with a signed receipt; the API settles on chain; the owner closes and reclaims the rest.">
</picture>

The owner sets the limits once, the agent opens one channel per API, and every call after that
is paid off-chain. The agent never holds the owner's main key: its session key can spend only up
to its cap, until it expires, and only on the Chit realm. The 24-hour window between Close and
Reclaim lets the provider settle a newer receipt before unused funds return to the owner.

## What the code guarantees

- A receipt pays only on the network and the realm it was signed for: the signed bytes include
  the chain ID and the realm path (`EncodeReceipt` and `VerifyReceipt` in
  [gno/p/chit/v1/receipt.gno](gno/p/chit/v1/receipt.gno)), and the realm checks them against
  its own (`collect` in [gno/r/chit/v1/chit.gno](gno/r/chit/v1/chit.gno)).
- A channel never pays more than its deposit, and never pays the same amount twice: each
  receipt pays only what it adds above the settled total (`Payable` in
  [gno/p/chit/v1/amount.gno](gno/p/chit/v1/amount.gno)).
- The coins go only to the receivers fixed when the channel opened, so anyone may submit a
  `Settle` (`Settle` and `payReceivers` in [gno/r/chit/v1/chit.gno](gno/r/chit/v1/chit.gno)).
- Only the owner, or the owner's session, closes a channel and takes back the rest (`mustOwn`,
  `Close` and `Reclaim` in the same file).
- The agent never pays above the owner's `MaxPrice`, never pays an offer for another network or
  realm, and keeps at most `MaxChannels` open (`PayUpTo`, `offer` and `channelFor` in
  [agent/agent.go](agent/agent.go)).
- The session's cap, expiry and allowed realm are enforced by the chain's session accounts,
  not by Chit's code.

One thing the realm cannot enforce: receipts carry no time, so after a close the agent's client
must stop signing: `chit close` stops the agent signing on that channel before it closes it on
chain. Details in [docs/realm.md](docs/realm.md).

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
transaction uploaded. `chain/networks.json` already points `onyx-1` at this realm. To deploy
your own copy, follow [docs/deploy.md](docs/deploy.md).

## Quick start

Charge for an API: add the Go package and wrap each paid route with its price in ugnot.

```sh
go get github.com/JaDi03/chit
```

```go
mux.Handle("/weather", p.Protect(1000, weather))
```

Setup, collecting with `SettleAll` and keeping `chit.db` safe: [docs/provider.md](docs/provider.md).

Pay for an API: the owner creates the agent's session once (command in
[docs/agent.md](docs/agent.md)), then pays from the terminal:

```sh
go install github.com/JaDi03/chit/cmd/chit@latest
chit -network onyx-1 -key agent-session -owner g1... -max-price 1000 -deposit 100000 pay https://api.example.com/weather
```

or gives a chatbot on their computer the same payments over MCP:

```json
{
  "command": "chit",
  "args": ["-network", "onyx-1", "-key", "agent-session", "-owner", "g1...", "-max-price", "1000", "-deposit", "100000", "mcp"],
  "env": { "CHIT_KEY_PASSWORD": "..." }
}
```

The Go package for your own agent, closing and reclaiming channels, and what the chatbot tools
return: [docs/agent.md](docs/agent.md).

## Verify

Needs Go 1.26 or newer, golangci-lint and gno v1.9.0.

```sh
git clone https://github.com/JaDi03/chit.git
cd chit
go build ./...
go vet ./...
golangci-lint run
go test ./...
cd gno && gno lint ./... && gno test ./...
```

How to install them, the test against a local chain with `gnodev`, and a note for Windows:
[docs/development.md](docs/development.md).

## Layout

- `gno/p/chit/v1`: the receipt package (encoding, signature check, amounts, splits, deadlines).
- `gno/r/chit/v1`: the channels realm, the only holder of channel funds.
- `provider`: the Go package an API adds to charge per call.
- `agent`: the Go package an AI agent uses to pay.
- `cmd/chit`: the owner's command: list, close and reclaim channels, `pay` and `mcp`.
- `receipt`, `x402`, `chain`: the receipt check in Go, the HTTP payment headers, and the realm
  client with the network settings (`chain/networks.json`).
- `docs`: [realm.md](docs/realm.md), [provider.md](docs/provider.md), [agent.md](docs/agent.md),
  [scheme-chit.md](docs/scheme-chit.md) (wire format), [development.md](docs/development.md),
  [deploy.md](docs/deploy.md).

## License

MIT, see [LICENSE](LICENSE).
