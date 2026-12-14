# The `chit` payment scheme

`chit` is an x402 v2 payment scheme for Gno.land. The payer locks ugnot once in a channel held
by the Chit realm. After that, every call is paid with a signed receipt that carries the
running total paid on the channel. The API checks the receipt itself, with no transaction per
call. Later it collects the latest receipt in one `Settle` transaction.

The Go package `provider` speaks this scheme on the server side. The message types are in
`x402/x402.go`.

## 402 response

An unpaid request gets `402` with a `PAYMENT-REQUIRED` header (base64 JSON, as x402 v2
defines it). The `accepts` entry looks like this:

```json
{
  "scheme": "chit",
  "network": "gno:gnoland-1",
  "amount": "100",
  "asset": "ugnot",
  "payTo": "g1...",
  "maxTimeoutSeconds": 60,
  "extra": {
    "paymentFlow": "authorization",
    "realm": "gno.land/r/g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4/chit/v1",
    "splits": "g1...:10000",
    "minLifeSeconds": "600"
  }
}
```

- `amount` is the price of one call, in ugnot.
- `network` is `gno:` plus the chain ID.
- `payTo` is the first receiver.
- `splits` is the exact receivers string the channel must have been opened with. That is up to
  4 addresses with their shares in basis points, adding up to 10000.
- `minLifeSeconds` is how long before its end a channel stops being accepted.

## Payment

The payer repeats the request with a `PAYMENT-SIGNATURE` header. It holds the `accepts` entry
unchanged, plus this payload:

```json
{ "channelId": "7", "cumulative": "300", "signature": "<base64, 64 bytes>" }
```

`cumulative` is the total paid on the channel, this call included. Numbers are decimal strings
with no sign and no leading zeros.

## Commitment format

The signature is Ed25519, made with the channel's key, over these bytes:

```
"CHIT_V1/receipt"
u16 big-endian len(chainID) || chainID
u16 big-endian len(realm)   || realm
u64 big-endian channelID
u64 big-endian cumulative
```

The chain ID and the realm path are part of the signed bytes, so a receipt signed for testnet
never verifies on mainnet, or in another realm. The same encoding lives in
`gno/p/chit/v1/receipt.gno` and `receipt/receipt.go`. Both are tested against the same vector.

## Verification

The API, before it serves the call:

1. Decodes the header: at most 4096 bytes, strict base64, no unknown JSON fields.
2. Checks that the `accepts` entry is exactly the one this route asks for.
3. Reads the channel from the realm (`GetChannel`), or from its local copy if that copy is
   less than 5 minutes old.
4. Checks that the channel pays exactly the configured receivers.
5. Checks that the channel ends more than `minLifeSeconds` from now. A channel ends at its
   close or its expiry, whichever comes first.
6. Checks that the key is not of small order, then checks the signature.
7. Checks that `cumulative` is at most the channel's capacity. It must also be at least the
   price above the larger of two totals: the last total it confirmed, and the total already
   settled on chain.

## Storage and payment flow

The flow is `authorization`: the call is paid only if it is served. The receipt is written to
SQLite as pending before the API runs, so it is never held only in memory. After the API
answers:

- A status below 400 confirms the receipt.
- A status of 400 or more, or a crash of the API code, drops it. The payer may send the same
  total again and is not charged twice.
- If the process stops while a receipt is pending, the next start drops it.

The `PAYMENT-RESPONSE` header comes with every served call. Its `transaction` is empty,
because a receipt moves no funds by itself.

## Double spending

Each channel takes one paid call at a time. A second call that arrives while the first is
being served gets `409` with `channel_busy` and `Retry-After: 1`, however long the first one
takes. Each pending receipt carries a random token, and only the request that stored it can
confirm or drop it. The total check and the
write happen in one SQLite transaction. That is why the same receipt, sent twice or by two
requests at once, is counted once.

The API checks a receipt's signature with the key it stored for the channel before it reads
the chain about that channel, since a channel ID always names the same key. A stranger who
knows a channel ID but not its key gets `402` and costs the API no chain read. The key holder
can make the API read a stored channel at most once every 10 seconds. A channel the realm no
longer has (it was reclaimed) is marked as gone and never read or settled again. Only IDs the
API has never seen are read before a signature can be checked, within the per-client cap.

## Expiry

Receipts carry no time. The channel's end, read from the realm, is what limits them. The API
stops accepting `minLifeSeconds` before the end. After the end, the realm still lets anyone
settle a valid receipt for 24 hours. Then the owner can call `Reclaim` and take back what was
not paid out.

## Settlement

`Settle` reads the channel from the chain first. It sends the latest confirmed receipt only if
that receipt is above the settled total and the 24 hours have not run out. The realm pays the
receivers their shares in the same transaction. A retry after a timeout reads the chain again,
so it never pays twice. The realm would refuse a second payment anyway: its rule is that a
receipt must be above the settled total.

## Trust model

- The payer trusts the realm to hold the funds and to pay out only against receipts it signed.
  The provider holds no funds.
- The API trusts the realm's answer only after checking it. A small-order key, malformed
  splits, settled above capacity, or a deadline that does not match the end are all refused.
- The receipts the API stores are worth money. Anyone who reads the SQLite file can settle
  them, but only to the receivers fixed when the channel opened.
- A receipt is a bearer authorization for its channel until it is confirmed. Send it only over
  HTTPS.

## Errors

| Status | `error` | Meaning |
|---|---|---|
| 400 | `invalid_payload`, `invalid_x402_version` | The header cannot be read |
| 402 | `invalid_payment_requirements` | `accepted` is not what this route asks for |
| 402 | `unknown_channel`, `wrong_receivers`, `channel_ended` | The channel cannot pay this API |
| 402 | `invalid_signature`, `total_too_low`, `insufficient_funds` | The receipt is not valid for this call |
| 409 | `channel_busy` | Another call on the channel is being served |
| 429 | `too_many_channel_reads` | Too many channel reads from this client |
| 503 | `chain_unavailable` | The chain could not be read |
| 500 | `payment_store_failed` | The receipt could not be stored; the API was not called |
