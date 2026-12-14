# Chit

Pay-per-call channels for AI agents on Gno.land. An agent signs a receipt for each API call
off-chain, and the provider collects all of them in a single on-chain transaction.

Status: under construction for the Gnome Tavern hackathon. Nothing here is deployed yet.

## Requirements

- Go 1.25.9 or newer (`go.mod`)
- golangci-lint v2.16.0 (https://golangci-lint.run/welcome/install/)

## Verify

```sh
go build ./...
go vet ./...
golangci-lint run
```

## License

MIT, see [LICENSE](LICENSE).
