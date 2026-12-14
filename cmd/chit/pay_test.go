package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"

	"github.com/JaDi03/chit/agent"
	"github.com/JaDi03/chit/chain"
)

const ownerAddr = "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5"

// withChain makes run use c instead of dialing a node, and counts dials.
func withChain(t *testing.T, c agent.Chain) *int {
	t.Helper()
	dials := 0
	old := dial
	dial = func(chain.Network, gnoclient.Signer) (agent.Chain, error) {
		dials++
		return c, nil
	}
	t.Cleanup(func() { dial = old })
	return &dials
}

func payArgs(home, db string, extra ...string) []string {
	return append([]string{"-network", "dev", "-db", db, "-home", home, "-key", "session", "-owner", ownerAddr}, extra...)
}

// The owner's limits are checked before any file, key or node is touched.
func TestPayNeedsTheOwnersLimits(t *testing.T) {
	dials := withChain(t, nil)
	db := filepath.Join(t.TempDir(), "agent.db")
	for _, extra := range [][]string{
		{"pay", "http://127.0.0.1:1/"},
		{"-max-price", "0", "-deposit", "100", "mcp"},
		{"-max-price", "-5", "-deposit", "100", "pay", "http://127.0.0.1:1/"},
		{"-max-price", "200", "-deposit", "100", "mcp"},
		{"-max-price", "100", "-deposit", "100", "-max-channels", "0", "mcp"},
		{"-max-price", "100", "-deposit", "100", "-open-gas-wanted", "-1", "mcp"},
		{"-max-price", "1e3", "-deposit", "2000", "mcp"},
	} {
		if err := run(payArgs(t.TempDir(), db, extra...), io.Discard, io.Discard); err == nil {
			t.Errorf("%v accepted", extra)
		}
	}
	if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) || *dials != 0 {
		t.Fatalf("agent.db or the node was touched: %v, %d dials", err, *dials)
	}
}

// A wrong password stops chit before it reaches the node, and is never
// written anywhere.
func TestWrongPasswordStopsBeforeTheNode(t *testing.T) {
	home := sessionKey(t, "session", "right-pass-1234")
	dials := withChain(t, newEnv(t).chain)
	t.Setenv("CHIT_KEY_PASSWORD", "wrong-pass-5678")
	var out, errOut bytes.Buffer
	err := run(payArgs(home, filepath.Join(t.TempDir(), "agent.db"), "-max-price", "100", "-deposit", "1000", "mcp"), &out, &errOut)
	if err == nil || *dials != 0 {
		t.Fatalf("%v, %d dials", err, *dials)
	}
	for _, s := range []string{err.Error(), out.String(), errOut.String()} {
		if strings.Contains(s, "wrong-pass") || strings.Contains(s, "right-pass") {
			t.Fatalf("password written: %q", s)
		}
	}
}

// Owner, step 2: the owner pays one call from the terminal. The API's answer
// goes to stdout, what was paid to stderr.
func TestPayFromTheTerminal(t *testing.T) {
	e := newEnv(t)
	home := sessionKey(t, "session", "pass-1234")
	withChain(t, e.chain)
	t.Setenv("CHIT_KEY_PASSWORD", "pass-1234")
	db := filepath.Join(t.TempDir(), "agent.db")
	var out, errOut bytes.Buffer
	if err := run(payArgs(home, db, "-max-price", "100", "-deposit", "1000", "pay", e.api.URL), &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if out.String() != `{"tempC":19}` || !strings.Contains(errOut.String(), "paid 100 ugnot to "+e.splits+" on channel 1 (total 100)") {
		t.Fatalf("stdout %q\nstderr %q", out.String(), errOut.String())
	}
	// above the owner's -max-price nothing is paid
	out.Reset()
	err := run(payArgs(home, db, "-max-price", "99", "-deposit", "1000", "pay", e.api.URL), &out, io.Discard)
	if !errors.Is(err, agent.ErrPriceTooHigh) || out.Len() != 0 || e.served.Load() != 1 || e.chain.opens.Load() != 1 {
		t.Fatalf("%v, %d served, %d opens", err, e.served.Load(), e.chain.opens.Load())
	}
}

// One agent per agent.db: chit pay refuses while chit mcp holds it.
func TestPayWhileAnotherAgentRuns(t *testing.T) {
	e := newEnv(t)
	home := sessionKey(t, "session", "pass-1234")
	withChain(t, e.chain)
	t.Setenv("CHIT_KEY_PASSWORD", "pass-1234")
	db := filepath.Join(t.TempDir(), "agent.db")
	store, err := agent.OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	held, err := agent.New(agent.Config{Network: e.net, MaxPrice: 100, ChannelDeposit: 1000, Logger: quiet()}, store, e.chain, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	err = run(payArgs(home, db, "-max-price", "100", "-deposit", "1000", "pay", e.api.URL), io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "another agent") || e.served.Load() != 0 {
		t.Fatalf("%v", err)
	}
}

func TestPayRequestShapes(t *testing.T) {
	ctx := t.Context()
	for _, c := range []struct{ method, body string }{{"DELETE", ""}, {"GET", "x"}} {
		if _, err := newRequest(ctx, "http://127.0.0.1/", c.method, c.body, "application/json"); err == nil {
			t.Errorf("%v accepted", c)
		}
	}
	req, err := newRequest(ctx, "http://127.0.0.1/", "post", `{"a":1}`, "application/json")
	if err != nil || req.Method != "POST" || req.GetBody == nil || req.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%v %+v", err, req)
	}
}
