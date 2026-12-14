//go:build integration

package provider

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/gno.land/pkg/integration"
	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	rpcclient "github.com/gnolang/gno/tm2/pkg/bft/rpc/client"
	"github.com/gnolang/gno/tm2/pkg/std"

	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/receipt"
	"github.com/JaDi03/chit/x402"
)

// TestAgainstGnodev runs the provider against a local gnodev that loads
// gno/p/chit/v1 and gno/r/chit/v1 (README, "Run the provider tests against a
// local chain"). gnodev funds its default test account, whose public test
// mnemonic the gno integration package exports.
func TestAgainstGnodev(t *testing.T) {
	if os.Getenv("CHIT_GNODEV") == "" {
		t.Skip("set CHIT_GNODEV=1 with gnodev running")
	}
	net, err := chain.LookupNetwork("dev")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gnoclient.SignerFromBip39(integration.DefaultAccount_Seed, net.ChainID, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	client, err := chain.Dial(net, signer, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := signer.Info()
	owner := info.GetAddress().String()

	// the owner opens a channel paying themselves, with a fresh agent key
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	splits := owner + ":10000"
	gc := &gnoclient.Client{Signer: signer, RPCClient: rpcOf(t, net)}
	res, err := gc.Call(gnoclient.BaseTxCfg{GasFee: "10000000ugnot", GasWanted: 90_000_000}, vm.MsgCall{
		Caller: info.GetAddress(), Send: std.Coins{{Denom: "ugnot", Amount: 5000}}, PkgPath: net.Realm, Func: "OpenChannel",
		Args: []string{base64.StdEncoding.EncodeToString(pub), splits, strconv.FormatInt(time.Now().Add(3*time.Hour).Unix(), 10)},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`\((\d+) uint64\)`).FindSubmatch(res.DeliverTx.Data)
	if m == nil {
		t.Fatalf("OpenChannel returned %q", res.DeliverTx.Data)
	}
	id, _ := strconv.ParseUint(string(m[1]), 10, 64)

	store, err := OpenStore(filepath.Join(t.TempDir(), "chit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	p, err := New(Config{Network: net, Splits: splits}, store, client)
	if err != nil {
		t.Fatal(err)
	}
	status := http.StatusOK
	srv := httptest.NewServer(p.Protect(100, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	})))
	defer srv.Close()

	pay := func(cum int64) int {
		sig, _ := receipt.Sign(key, net.ChainID, net.Realm, id, cum)
		req := x402.PaymentPayload{X402Version: 2, Payload: x402.Receipt{
			ChannelID: strconv.FormatUint(id, 10), Cumulative: strconv.FormatInt(cum, 10),
			Signature: base64.StdEncoding.EncodeToString(sig),
		}}
		r0, _ := http.Get(srv.URL)
		var pr x402.PaymentRequired
		_ = x402.Decode(r0.Header.Get(x402.HeaderRequired), &pr)
		_ = r0.Body.Close()
		req.Accepted = pr.Accepts[0]
		h, _ := x402.Encode(req)
		r, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		r.Header.Set(x402.HeaderSignature, h)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	for i, want := range []int{200, 200} {
		if got := pay(int64(100 * (i + 1))); got != want {
			t.Fatalf("call %d: %d", i+1, got)
		}
	}
	status = http.StatusInternalServerError
	pay(300) // failed: not charged
	status = http.StatusOK
	if got := pay(300); got != 200 {
		t.Fatalf("retry after failure: %d", got)
	}

	sr := p.Settle(context.Background(), client, id)
	if sr.Err != nil || sr.Amount != 300 {
		t.Fatalf("settle: %+v", sr)
	}
	ch, err := client.GetChannel(id)
	if err != nil || ch.Settled != 300 {
		t.Fatalf("on chain after settle: %+v %v", ch, err)
	}
	t.Logf("settle tx %s", sr.Tx)
	if again := p.Settle(context.Background(), client, id); again.Err != nil || again.Tx != "" {
		t.Fatalf("second settle sent a tx: %+v", again)
	}

	// the owner closes; the provider sees End and stops accepting
	_, err = gc.Call(gnoclient.BaseTxCfg{GasFee: "10000000ugnot", GasWanted: 90_000_000}, vm.MsgCall{
		Caller: info.GetAddress(), PkgPath: net.Realm, Func: "Close",
		Args: []string{strconv.FormatUint(id, 10), "300", base64.StdEncoding.EncodeToString(make([]byte, 64))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ch, _ = client.GetChannel(id); ch.ClosedAt == 0 || ch.End() != ch.ClosedAt {
		t.Fatalf("after close: %+v", ch)
	}
	p.cfg.Refresh = time.Nanosecond
	if got := pay(400); got != http.StatusPaymentRequired {
		t.Fatalf("closed channel accepted: %d", got)
	}
}

func rpcOf(t *testing.T, net chain.Network) *rpcclient.RPCClient {
	t.Helper()
	c, err := rpcclient.NewHTTPClient(net.RPCURL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
