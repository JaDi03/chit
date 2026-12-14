package provider

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/gnolang/gno/gnovm/pkg/gnolang"

	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/x402"
)

// H50: a slow request keeps its channel; the same receipt sent later, at any
// time, is refused until the first request ends, and it is counted once.
func TestSlowRequestKeepsItsChannel(t *testing.T) {
	e := newEnv(t)
	entered, release := make(chan struct{}), make(chan struct{})
	e.h = e.p.Protect(price, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		e.calls.Add(1)
		close(entered)
		<-release
		_, _ = w.Write([]byte("ok"))
	}))
	h := e.header(testChain, testRealm, 1, 100)
	done := make(chan int)
	go func() { done <- e.pay(h).Code }()
	<-entered
	*e.now = e.now.Add(10 * time.Minute)
	e.expect(e.pay(h), http.StatusConflict, x402.ReasonChannelBusy)
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("slow request: %d", code)
	}
	if e.calls.Load() != 1 || e.confirmed(1) != 100 {
		t.Fatalf("calls %d, confirmed %d", e.calls.Load(), e.confirmed(1))
	}
}

// H51: an informational answer before an error does not charge the call.
func TestInformationalThenErrorIsNotCharged(t *testing.T) {
	for _, final := range []int{http.StatusInternalServerError, http.StatusOK} {
		e := newEnv(t)
		e.h = e.p.Protect(price, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", "</style.css>; rel=preload")
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(final)
		}))
		rec := e.pay(e.header(testChain, testRealm, 1, 100))
		charged := e.confirmed(1) == 100
		hasHeader := rec.Header().Get(x402.HeaderResponse) != ""
		if want := final < 400; charged != want || hasHeader != want {
			t.Fatalf("103 then %d: charged %v, payment header %v", final, charged, hasHeader)
		}
	}
}

// H52: reads of unknown channels cannot lock out channels already known.
func TestKnownChannelsIgnoreTheReadCap(t *testing.T) {
	e := newEnv(t)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	*e.now = e.now.Add(20 * time.Minute)
	for i := range 60 {
		e.payFrom(e.header(testChain, testRealm, uint64(100+i), 100), "198.51.100."+strconv.Itoa(i)+":1")
	}
	e.expect(e.payFrom(e.header(testChain, testRealm, 500, 100), "203.0.113.9:1"), http.StatusTooManyRequests, x402.ReasonTooManyChannelReads)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 200)), http.StatusOK, "")
}

// H52: an IPv6 client cannot multiply its cap by changing the low 64 bits.
func TestIPv6ClientsShareTheirSlash64(t *testing.T) {
	e := newEnv(t)
	for i := range 10 {
		e.expect(e.payFrom(e.header(testChain, testRealm, uint64(100+i), 100), "[2001:db8:1:2::"+strconv.Itoa(i+1)+"]:1"),
			http.StatusPaymentRequired, x402.ReasonUnknownChannel)
	}
	e.expect(e.payFrom(e.header(testChain, testRealm, 200, 100), "[2001:db8:1:2:ffff::1]:1"), http.StatusTooManyRequests, x402.ReasonTooManyChannelReads)
	e.expect(e.payFrom(e.header(testChain, testRealm, 201, 100), "[2001:db8:1:3::1]:1"), http.StatusPaymentRequired, x402.ReasonUnknownChannel)
}

// H53: a channel opened right after someone asked for its id is accepted.
func TestNewChannelIsSeenAtOnce(t *testing.T) {
	e := newEnv(t)
	e.expect(e.pay(e.header(testChain, testRealm, 2, 100)), http.StatusPaymentRequired, x402.ReasonUnknownChannel)
	pub := e.key.Public().(ed25519.PublicKey)
	e.chain.set(e.channelWith(2, pub, e.splits, 1000))
	e.expect(e.pay(e.header(testChain, testRealm, 2, 100)), http.StatusOK, "")
}

// H54: splits must be written the one way GetChannel returns them, and the
// realm can never be a receiver.
func TestNewRefusesNonCanonicalSplits(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "chit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	net := chain.Network{ChainID: testChain, Realm: testRealm}
	a := addr(t, 1)
	self := gnolang.DerivePkgBech32Addr(testRealm).String()
	for _, s := range []string{a + ":010000", a + ":+10000", a + ": 10000", self + ":10000", a + ":5000," + self + ":5000"} {
		if _, err := New(Config{Network: net, Splits: s}, store, &fakeChain{}); err == nil {
			t.Errorf("splits %q accepted", s)
		}
	}
}

// The realm address the check uses matches the chain: gnodev sent the
// deposit of a channel to this address.
func TestRealmAddressMatchesTheChain(t *testing.T) {
	got := gnolang.DerivePkgBech32Addr("gno.land/r/g1chqgyh0n3ah0u2z3nm6j2v26373evnwtsffhf4/chit/v1").String()
	if got != "g1fa6hwpnpp3l5qlaw2uv402n64rhyhsu768svw3" {
		t.Fatalf("realm address %s", got)
	}
}

// H55: a second store on the same file is refused, so it can never drop the
// first one's pending receipts.
func TestSecondOpenStoreFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chit.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if s2, err := OpenStore(path); !errors.Is(err, ErrStoreInUse) {
		if s2 != nil {
			_ = s2.Close()
		}
		t.Fatalf("second store on the same file: %v", err)
	}
	_ = s.Close()
	s3, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen after close: %v", err)
	}
	_ = s3.Close()
}

// H60: a refresh so long that a close would be seen after the settle window
// is refused.
func TestNewRefusesLongRefresh(t *testing.T) {
	e := newEnv(t)
	cfg := Config{Network: chain.Network{ChainID: testChain, Realm: testRealm}, Splits: e.splits, Refresh: time.Hour + time.Second}
	if _, err := New(cfg, e.store, e.chain); err == nil {
		t.Fatal("refresh over 1 hour accepted")
	}
	cfg.Refresh = time.Hour
	if _, err := New(cfg, e.store, e.chain); err != nil {
		t.Fatalf("refresh of 1 hour: %v", err)
	}
}

// H61: if the receipt cannot be confirmed after the call was served, the
// failure is logged and the channel stays busy until a restart drops it.
func TestConfirmFailureKeepsTheChannelUntilRestart(t *testing.T) {
	e := newEnv(t)
	path := e.store.path
	e.h = e.p.Protect(price, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = e.store.db.Close()
		_, _ = w.Write([]byte("ok"))
	}))
	if rec := e.pay(e.header(testChain, testRealm, 1, 100)); rec.Code != http.StatusOK {
		t.Fatalf("served call: %d", rec.Code)
	}
	_ = e.store.Close() // the process ends
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if cum, _, _ := s.Confirmed(context.Background(), 1); cum != 0 {
		t.Fatalf("confirmed %d without a working store", cum)
	}
	if _, err := s.Reserve(context.Background(), 1, 100, make([]byte, 64), price); err != nil {
		t.Fatalf("restart did not free the channel: %v", err)
	}
}
