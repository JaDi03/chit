package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gnolang/gno/gnovm/pkg/gnolang"
	"github.com/gnolang/gno/tm2/pkg/crypto/bip39"
	"github.com/gnolang/gno/tm2/pkg/crypto/keys"

	"github.com/JaDi03/chit/agent"
	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/provider"
	"github.com/JaDi03/chit/receipt"
)

const price = 100

// fakeChain is the realm as the agent and the provider see it.
type fakeChain struct {
	mu       sync.Mutex
	net      chain.Network
	channels map[uint64]chain.Channel
	byTx     map[string]uint64
	next     uint64
	opens    atomic.Int32
}

func (f *fakeChain) GetChannel(id uint64) (chain.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.channels[id]
	if !ok {
		return chain.Channel{}, chain.ErrNotFound
	}
	return ch, nil
}

func (f *fakeChain) OpenChannel(pub []byte, splits string, expiresAt, deposit int64, onSigned func(string) error) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens.Add(1)
	f.next++
	tx := "tx" + strconv.FormatUint(f.next, 10)
	if err := onSigned(tx); err != nil {
		return 0, err
	}
	id := f.next
	f.channels[id] = chain.Channel{ID: id, PubKey: pub, Splits: splits, Capacity: deposit,
		ExpiresAt: expiresAt, Deadline: receipt.Deadline(expiresAt, 0)}
	f.byTx[tx] = id
	return id, nil
}

func (f *fakeChain) OpenedChannel(tx string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.byTx[tx]
	if !ok {
		return 0, chain.ErrTxNotFound
	}
	return id, nil
}

func (f *fakeChain) Close(uint64, int64, []byte) (string, error) {
	return "", errors.New("not used")
}

func (f *fakeChain) Reclaim(uint64, int64, []byte) (string, error) {
	return "", errors.New("not used")
}

type env struct {
	net    chain.Network
	chain  *fakeChain
	splits string
	api    *httptest.Server
	served atomic.Int32
}

// newEnv runs a real provider charging price on the dev network, over a
// fake chain.
func newEnv(t *testing.T) *env {
	t.Helper()
	net, err := chain.LookupNetwork("dev")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{net: net, splits: gnolang.DerivePkgBech32Addr("gno.land/r/test/api").String() + ":10000"}
	e.chain = &fakeChain{net: net, channels: map[uint64]chain.Channel{}, byTx: map[string]uint64{}}
	pstore, err := provider.OpenStore(filepath.Join(t.TempDir(), "chit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pstore.Close() })
	p, err := provider.New(provider.Config{Network: net, Splits: e.splits, Logger: quiet()}, pstore, e.chain)
	if err != nil {
		t.Fatal(err)
	}
	e.api = httptest.NewServer(p.Protect(price, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		e.served.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tempC":19}`)
	})))
	t.Cleanup(e.api.Close)
	return e
}

// agent returns an agent with the owner's limits on a fresh agent.db.
func (e *env) agent(t *testing.T, maxPrice int64) *agent.Agent {
	t.Helper()
	db := filepath.Join(t.TempDir(), "agent.db")
	store, err := agent.OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	a, err := agent.New(agent.Config{Network: e.net, MaxPrice: maxPrice, ChannelDeposit: 1000, Logger: quiet()}, store, e.chain, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// sessionKey makes a fresh key in a new keybase and returns its home.
func sessionKey(t *testing.T, name, password string) string {
	t.Helper()
	home := t.TempDir()
	kb, err := keys.NewKeyBaseFromDir(home)
	if err != nil {
		t.Fatal(err)
	}
	entropy, err := bip39.NewEntropy(256)
	if err != nil {
		t.Fatal(err)
	}
	mnemonic, err := bip39.NewMnemonic(entropy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kb.CreateAccount(name, mnemonic, "", password, 0, 0); err != nil {
		t.Fatal(err)
	}
	kb.CloseDB()
	return home
}
