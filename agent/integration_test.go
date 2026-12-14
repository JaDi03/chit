//go:build integration

package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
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
	"github.com/gnolang/gno/tm2/pkg/crypto/bip39"
	"github.com/gnolang/gno/tm2/pkg/crypto/keys"
	"github.com/gnolang/gno/tm2/pkg/sdk/auth"
	"github.com/gnolang/gno/tm2/pkg/std"

	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/provider"
)

// TestAgentAgainstGnodev runs the agent and the provider against a local
// gnodev (README, "Run the tests against a local chain"). gnodev funds its
// default test account, the owner here; the agent gets a fresh session key
// limited to the Chit realm.
func TestAgentAgainstGnodev(t *testing.T) {
	if os.Getenv("CHIT_GNODEV") == "" {
		t.Skip("set CHIT_GNODEV=1 with gnodev running")
	}
	net, err := chain.LookupNetwork("dev")
	if err != nil {
		t.Fatal(err)
	}
	master, err := gnoclient.SignerFromBip39(integration.DefaultAccount_Seed, net.ChainID, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	minfo, _ := master.Info()
	ownerAddr := minfo.GetAddress()
	rpc, err := rpcclient.NewHTTPClient(net.RPCURL)
	if err != nil {
		t.Fatal(err)
	}

	// the owner creates the agent's session: only the Chit realm, capped
	kb := keys.NewInMemory()
	entropy, _ := bip39.NewEntropy(256)
	mnemonic, _ := bip39.NewMnemonic(entropy)
	sinfo, err := kb.CreateAccount("agent", mnemonic, "", "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	mc := &gnoclient.Client{Signer: master, RPCClient: rpc}
	if _, err := mc.CreateSession(gnoclient.BaseTxCfg{GasFee: "10000000ugnot", GasWanted: 10_000_000}, auth.MsgCreateSession{
		Creator: ownerAddr, SessionKey: sinfo.GetPubKey(), ExpiresAt: time.Now().Add(time.Hour).Unix(),
		AllowPaths: []string{"vm/exec:" + net.Realm}, SpendLimit: std.MustParseCoins("200000000ugnot"),
	}); err != nil {
		t.Fatal(err)
	}
	session := gnoclient.SignerFromKeybase{Keybase: kb, Account: "agent", ChainID: net.ChainID, Master: ownerAddr}

	// gas of OpenChannel and Close signed by the session, for networks.json
	sc := &gnoclient.Client{Signer: session, RPCClient: rpc}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	res, err := sc.Call(gnoclient.BaseTxCfg{GasFee: net.OpenGasFee, GasWanted: net.OpenGasWanted}, vm.MsgCall{
		Caller: ownerAddr, Send: std.Coins{{Denom: "ugnot", Amount: 1000}}, PkgPath: net.Realm, Func: "OpenChannel",
		Args: []string{base64.StdEncoding.EncodeToString(pub), ownerAddr.String() + ":10000", strconv.FormatInt(time.Now().Add(3*time.Hour).Unix(), 10)},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("OpenChannel gas used %d", res.DeliverTx.GasUsed)
	m := regexp.MustCompile(`^\((\d+) uint64\)`).FindSubmatch(res.DeliverTx.Data)
	if m == nil {
		t.Fatalf("OpenChannel returned %q", res.DeliverTx.Data)
	}
	mid, _ := strconv.ParseUint(string(m[1]), 10, 64)
	res, err = sc.Call(gnoclient.BaseTxCfg{GasFee: net.CloseGasFee, GasWanted: net.CloseGasWanted}, vm.MsgCall{
		Caller: ownerAddr, PkgPath: net.Realm, Func: "Close",
		Args: []string{strconv.FormatUint(mid, 10), "0", base64.StdEncoding.EncodeToString(make([]byte, 64))},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Close gas used %d", res.DeliverTx.GasUsed)

	// the provider: charges 100 per call, paid to the owner for this test
	reader, err := chain.Dial(net, master, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	splits := ownerAddr.String() + ":10000"
	pstore, err := provider.OpenStore(filepath.Join(t.TempDir(), "chit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pstore.Close() }()
	prov, err := provider.New(provider.Config{Network: net, Splits: splits}, pstore, reader)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(prov.Protect(100, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("sunny"))
	})))
	defer srv.Close()

	// the agent, signing with its session only
	client, err := chain.Dial(net, session, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	a, err := New(Config{Network: net, MaxPrice: 100, ChannelDeposit: 1000}, store, client, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	for i := range 3 {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		resp, err := a.Pay(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "sunny" {
			t.Fatalf("call %d: %d %q", i+1, resp.StatusCode, body)
		}
	}
	rows, _ := store.Rows(context.Background(), net.ChainID, net.Realm)
	if len(rows) != 1 || rows[0].Acked != 300 {
		t.Fatalf("rows %+v", rows)
	}
	id := rows[0].ChannelID

	// the channel belongs to the owner, and its opening is found by hash
	ch, err := client.GetChannel(id)
	if err != nil || ch.Owner != ownerAddr.String() || ch.Capacity != 1000 {
		t.Fatalf("on chain: %+v %v", ch, err)
	}
	if got, err := client.OpenedChannel(rows[0].OpenTx); err != nil || got != id {
		t.Fatalf("OpenedChannel: %d %v", got, err)
	}
	if _, err := client.OpenedChannel(base64.StdEncoding.EncodeToString(make([]byte, 32))); err != chain.ErrTxNotFound {
		t.Fatalf("unknown tx: %v", err)
	}

	// chit close: the owner's session closes it and the provider is paid
	o := &Owner{Network: net, Store: store, Chain: client}
	tx, err := o.CloseChannel(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("close tx %s", tx)
	if ch, _ = client.GetChannel(id); ch.ClosedAt == 0 || ch.Settled != 300 {
		t.Fatalf("after close: %+v", ch)
	}
}
