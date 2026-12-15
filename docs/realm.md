# The package and the realm

## `gno/p/chit/v1`: the receipt package

It encodes and verifies the receipt an agent signs for each call, rejects unusable channel
keys, computes what a new receipt adds to a channel, validates revenue splits, and gives a
channel's end (its close or its expiry) and its settle deadline (24 hours after the end). It
holds no state and moves no funds. The signed byte format is in the package comment of
`receipt.gno`.

## `gno/r/chit/v1`: the channels realm

The realm is the only holder of channel funds. The owner opens a channel with ugnot for one
provider, anyone can submit the latest receipt with `Settle` and the coins go to the channel's
receivers. `Settle` works until 24 hours after the channel ends.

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

## When the network restricts ugnot transfers

If the network restricts `ugnot` transfers (the `bank` parameter `restricted_denoms`), every
call that moves coins fails: `OpenChannel` for an owner who is not exempt, `Settle`, a `Close`
that pays a receipt, and a `Reclaim` that pays a receipt or returns a rest. A `Close` with
nothing to pay, and a `Reclaim` of a fully paid channel, still work.
The funds stay in the realm until the restriction is lifted or the realm is exempted. If that
happens after a channel's settle deadline, the provider can no longer settle that channel,
and the unsettled amount goes to the owner when they `Reclaim`, unless the receipt they pass
to `Reclaim` pays it.
