# Chit

Pay-per-call channels for AI agents on Gno.land. An agent signs a receipt for each API call
off-chain, and the provider collects all of them in a single on-chain transaction.

Status: under construction for the Gnome Tavern hackathon. Nothing here is deployed yet.

## Layout

- `gno/p/chit/v1`: the receipt package. It encodes and verifies the receipt an agent signs
  for each call, rejects unusable channel keys, computes what a new receipt adds to a channel,
  validates revenue splits, and gives the settle deadline (expiry, or one hour after the owner
  closes the channel, whichever comes first). It holds no state and moves no funds. The signed byte format is in the
  package comment of `receipt.gno`.

## Requirements

- Go 1.25.9 or newer (`go.mod`)
- golangci-lint v2.16.0 (https://golangci-lint.run/welcome/install/)
- gno v1.8.1, built from https://github.com/gnolang/gno/tree/v1.8.1 (see the `gno` job in
  `.github/workflows/ci.yml` for the exact install command)

## Verify

```sh
go build ./...
go vet ./...
golangci-lint run
cd gno && gno lint ./... && gno test ./...
```

The Gno tests take a few seconds and need no network.

## License

MIT, see [LICENSE](LICENSE).
