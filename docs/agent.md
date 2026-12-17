# Pay for an API

## The owner's session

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
  -broadcast -chainid onyx-1 -remote https://rpc.onyx.testnets.gno.land:443 owner
```

The cap covers channel deposits, the gas of each transaction and the storage each channel
takes.

## The Go package

Shortened from `agent/example_test.go`:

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

## The `chit` command

The owner uses the `chit` command, which signs with the same session, even while the agent
runs:

```sh
go install github.com/JaDi03/chit/cmd/chit@latest
export CHIT_KEY_PASSWORD=...   # the agent-session key's password
chit -network onyx-1 -key agent-session -owner g1... channels
chit -network onyx-1 -key agent-session -owner g1... close 12
chit -network onyx-1 -key agent-session -owner g1... reclaim
```

In PowerShell, set the password with `$env:CHIT_KEY_PASSWORD = "..."`. The defaults are
`-network gnoland-1` and `-db agent.db`.

`close` stops the agent signing on that channel, then closes it on chain with the latest
receipt the API served. The rest of a channel returns to the owner 24 hours
after it ends (its close or its expiry), with `reclaim` or with `ReclaimDue` running about once
an hour in the agent's process. `onyx-1` and `gnoland-1` carry gas for opening and closing
measured on each network with four receivers; `reclaim` uses the close gas, which covered the
reclaims measured on `gnoland-1`. The chain
charges the fee of a transaction that runs and fails (out of gas, for example), so after one an
opening holds its place in `-max-channels` and a `reclaim` is not sent again for 24 hours. A
transaction the node refuses before running it (fee below the gas price, balance too low)
costs nothing and can be sent again at once. To use other gas, set `OpenGasWanted`,
`OpenGasFee`, `CloseGasWanted` and `CloseGasFee` on the `chain.Network`, or give `chit`
`-open-gas-wanted`, `-open-gas-fee`, `-close-gas-wanted` and `-close-gas-fee`.
Without gas, `close` changes nothing and says so.

## Pay from the terminal or a chatbot

`chit pay` and `chit mcp` are an agent of their own, with the owner's limits as flags.
`-max-price` (the most one call may cost) and `-deposit` (what each new channel locks) are
required, and `-max-channels` defaults to 10. On networks without measured gas, add
`-open-gas-wanted` and `-open-gas-fee` for opening channels.

```sh
chit -network onyx-1 -key agent-session -owner g1... -max-price 1000 -deposit 100000 pay https://api.example.com/weather
```

The API's answer goes to standard output, so it can be piped. What the call paid, to whom and
on which channel goes to standard error. `-method POST -body '{...}'` sends a JSON body.

`chit mcp` serves the same payments to a chatbot on your computer over MCP (stdio). In the
chatbot's MCP settings, add a server that runs `chit` with these arguments, and give it the
password in its environment:

```json
{
  "command": "chit",
  "args": ["-network", "onyx-1", "-key", "agent-session", "-owner", "g1...", "-max-price", "1000", "-deposit", "100000", "mcp"],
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
