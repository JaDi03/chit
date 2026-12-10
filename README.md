# Chit

Chit lets a person or an AI agent pay for an API one call at a time without paying a network fee on every call, on [Gno.land](https://gno.land).

Paying a few cents for one API call does not work when each payment is its own blockchain transaction, because the fee can cost more than the call. With Chit, the payer deposits once and opens a channel to the seller. Each call is paid with a signed note (a "chit") that never touches the chain. The seller later collects everything in one transaction, and that transaction pays each partner of the seller their share straight to their wallet.

This repository is at its first commit: it holds the workspace and the web app shell. The Gno contracts and the payment middleware are not written yet.

## Quick start

Prerequisites: [Node.js](https://nodejs.org/) 24 (see `.nvmrc`) and [pnpm](https://pnpm.io/) 11.

```bash
pnpm install
pnpm dev        # web app on http://localhost:3000
```

Checks that CI runs on every pull request:

```bash
pnpm lint && pnpm typecheck && pnpm build
```

## Project structure

```
apps/web/       Next.js web app
packages/sdk/   TypeScript SDK (chit encoding, signing, HTTP 402 middleware)
```

## Tech stack

- **[Gno.land](https://docs.gno.land/)**: the chain where deposits, channels and settlement live.
- **[Next.js](https://nextjs.org/)**: the web app.
- **[TypeScript](https://www.typescriptlang.org/)**: the SDK and the web app.
- **[pnpm workspaces](https://pnpm.io/workspaces)**: one repository for the app and the SDK.

## License

[Apache-2.0](LICENSE). Copyright 2026 JaDi03 (see [NOTICE](NOTICE)).
