# Charge for an API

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

## Collect

To collect, call `SettleAll` with a client that signs with your gnokey key
(`ExampleProvider_SettleAll` in the same file). It sends one `Settle` transaction per channel
with new receipts, and you pay its gas. A channel stays settleable until 24 hours after it
ends (its close or its expiry), so run it more often than that, for example once an hour.
Run it in the same process as your API, with the same `Provider`: `OpenStore` locks
`chit.db` through a `chit.db.lock` file next to it until `Close`, and a second `OpenStore` on
that file fails, from this process or another. Keep `chit.db` on a local disk, where that lock
holds.

Keep `chit.db` private and backed up: the receipts in it are the money you are owed. The network settings (chain ID, RPC URL, realm path, gas for `Settle`) are in
`chain/networks.json`. `onyx-1` carries `Settle` gas worked out from transactions measured on
that network with one and four receivers. Gas for `gnoland-1` is not measured yet, so set `SettleGasWanted` and `SettleGasFee` on the `chain.Network` before
calling `SettleAll` there.

The wire format of the payment headers is in [scheme-chit.md](scheme-chit.md).
