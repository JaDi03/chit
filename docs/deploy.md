# Deploy the realm

The package goes first, because the realm imports it. Both are uploaded with the `gnokey` from
the same `gno-src` clone (see [development.md](development.md)). Our deployment uses the
namespace `g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4`. To deploy your own copy, replace it with
your key's address everywhere under `gno/` (the two `gnomod.toml` files and the imports in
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
