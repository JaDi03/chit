package agent

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gnolang/gno/gnovm/pkg/gnolang"

	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/provider"
	"github.com/JaDi03/chit/receipt"
	"github.com/JaDi03/chit/x402"
)

const (
	testChain = "dev"
	testRealm = "gno.land/r/test/chit/v1"
	price     = 100
	owner     = "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5"
)

var testNet = chain.Network{ChainID: testChain, Realm: testRealm, CloseGasWanted: 1, CloseGasFee: "1ugnot"}

func receiver(name string) string {
	return gnolang.DerivePkgBech32Addr("gno.land/r/test/" + name).String()
}

// fakeChain is the realm as the agent and the provider see it.
type fakeChain struct {
	mu       sync.Mutex
	channels map[uint64]chain.Channel
	byTx     map[string]uint64
	next     uint64
	opens    atomic.Int32
	closes   []int64
	reclaims []int64
	// openErr, when set, is returned by OpenChannel after onSigned
	openErr  error
	lastOpen string
	// lost, when set, drops the OpenChannel: no answer and not on chain yet
	lost bool
	// behind, when set, answers like a node that has not seen the channels
	behind bool
	// lookupErr, when set, is what OpenedChannel answers
	lookupErr error
	// reclaimErr, when set, is what Reclaim answers; reclaimTries counts the
	// Reclaim transactions sent
	reclaimErr   error
	reclaimTries int
}

func newFakeChain() *fakeChain {
	return &fakeChain{channels: map[uint64]chain.Channel{}, byTx: map[string]uint64{}}
}

func (f *fakeChain) GetChannel(id uint64) (chain.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.channels[id]
	if !ok || f.behind {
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
	f.lastOpen = tx
	if err := onSigned(tx); err != nil {
		return 0, err
	}
	if f.lost {
		return 0, errors.New("rpc timeout")
	}
	if f.openErr != nil && errors.Is(f.openErr, chain.ErrTxFailed) {
		return 0, f.openErr
	}
	id := f.next
	f.channels[id] = chain.Channel{ID: id, Owner: owner, PubKey: pub, Splits: splits, Capacity: deposit,
		ExpiresAt: expiresAt, Deadline: receipt.Deadline(expiresAt, 0)}
	f.byTx[tx] = id
	return id, f.openErr
}

func (f *fakeChain) OpenedChannel(tx string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupErr != nil {
		return 0, f.lookupErr
	}
	id, ok := f.byTx[tx]
	if !ok {
		return 0, chain.ErrTxNotFound
	}
	return id, nil
}

func (f *fakeChain) pay(id uint64, total int64, sig []byte) error {
	ch := f.channels[id]
	if total > ch.Settled {
		if err := receipt.Verify(ch.PubKey, testChain, testRealm, id, total, sig); err != nil {
			return err
		}
		ch.Settled = total
	}
	f.channels[id] = ch
	return nil
}

func (f *fakeChain) Close(id uint64, total int64, sig []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.pay(id, total, sig); err != nil {
		return "", err
	}
	ch := f.channels[id]
	ch.ClosedAt = time.Now().Unix()
	ch.Deadline = receipt.Deadline(ch.ExpiresAt, ch.ClosedAt)
	f.channels[id] = ch
	f.closes = append(f.closes, total)
	return "closetx", nil
}

func (f *fakeChain) Reclaim(id uint64, total int64, sig []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reclaimTries++
	if f.reclaimErr != nil {
		return "", f.reclaimErr
	}
	if err := f.pay(id, total, sig); err != nil {
		return "", err
	}
	delete(f.channels, id)
	f.reclaims = append(f.reclaims, total)
	return "reclaimtx", nil
}

func (f *fakeChain) Settle(id uint64, total int64, sig []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return "settletx", f.pay(id, total, sig)
}

type env struct {
	t      *testing.T
	chain  *fakeChain
	agent  *Agent
	owner  *Owner
	store  *Store
	dbPath string
	splits string
	served atomic.Int32
	status atomic.Int32
	srv    *httptest.Server
	prov   *provider.Provider
}

// newEnv runs a real provider charging price on a test server, and an
// agent with a fresh agent.db.
func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, chain: newFakeChain(), splits: receiver("api") + ":10000"}
	e.status.Store(http.StatusOK)
	pstore, err := provider.OpenStore(filepath.Join(t.TempDir(), "chit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pstore.Close() })
	e.prov, err = provider.New(provider.Config{Network: testNet, Splits: e.splits, Logger: quiet()}, pstore, e.chain)
	if err != nil {
		t.Fatal(err)
	}
	e.srv = httptest.NewServer(e.prov.Protect(price, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		e.served.Add(1)
		w.WriteHeader(int(e.status.Load()))
	})))
	t.Cleanup(e.srv.Close)
	e.dbPath = filepath.Join(t.TempDir(), "agent.db")
	e.store, err = OpenStore(e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.store.Close() })
	e.agent, err = New(Config{Network: testNet, MaxPrice: 500, ChannelDeposit: 1000, Logger: quiet()}, e.store, e.chain, e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.agent.Close() })
	e.owner = &Owner{Network: testNet, Store: e.store, Chain: e.chain, Logger: quiet()}
	return e
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// get pays a GET of url and returns the final status (0 with no answer).
func (e *env) get(url string) (int, error) {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	resp, err := e.agent.Pay(context.Background(), req)
	if resp == nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, err
}

func (e *env) mustPay(want int) {
	e.t.Helper()
	status, err := e.get(e.srv.URL)
	if err != nil {
		e.t.Fatal(err)
	}
	if status != want {
		e.t.Fatalf("status %d, want %d", status, want)
	}
}

func (e *env) rows() []Row {
	e.t.Helper()
	rows, err := e.store.Rows(context.Background(), testChain, testRealm)
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

// Agent, steps 2 to 4: one channel, one receipt per call, totals growing by
// the price.
func TestPaysWithOneChannel(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		e.mustPay(http.StatusOK)
	}
	if n := e.chain.opens.Load(); n != 1 {
		t.Fatalf("%d channels opened", n)
	}
	r := e.rows()[0]
	if r.State != StateOpen || r.Acked != 3*price || r.Signed != 3*price {
		t.Fatalf("row %+v", r)
	}
}

// A failed call is not charged and its receipt pays the next one.
func TestFailedCallIsNotCharged(t *testing.T) {
	e := newEnv(t)
	e.status.Store(http.StatusInternalServerError)
	e.mustPay(http.StatusInternalServerError)
	e.status.Store(http.StatusOK)
	e.mustPay(http.StatusOK)
	if r := e.rows()[0]; r.Acked != price {
		t.Fatalf("paid %d for 1 served call", r.Acked)
	}
}

func offerServer(t *testing.T, mutate func(*x402.Requirements)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		req := x402.Requirements{Scheme: x402.Scheme, Network: "gno:" + testChain, Amount: strconv.Itoa(price),
			Asset: x402.Asset, PayTo: receiver("api"), MaxTimeoutSeconds: 60,
			Extra: x402.Extra{PaymentFlow: "authorization", Realm: testRealm, Splits: receiver("api") + ":10000", MinLifeSeconds: "600"}}
		mutate(&req)
		h, _ := x402.Encode(x402.PaymentRequired{X402Version: x402.Version, Accepts: []x402.Requirements{req}})
		w.Header().Set(x402.HeaderRequired, h)
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Funds only ever go to the agent's own network and realm, and never above
// MaxPrice per call.
func TestRefusesOffersOutsideTheOwnersLimits(t *testing.T) {
	e := newEnv(t)
	cases := map[string]struct {
		mutate func(*x402.Requirements)
		want   error
	}{
		"other realm":   {func(r *x402.Requirements) { r.Extra.Realm = "gno.land/r/evil/chit/v1" }, ErrNoChitOffer},
		"other network": {func(r *x402.Requirements) { r.Network = "gno:gnoland-1" }, ErrNoChitOffer},
		"other asset":   {func(r *x402.Requirements) { r.Asset = "uatom" }, ErrNoChitOffer},
		"price":         {func(r *x402.Requirements) { r.Amount = "501" }, ErrPriceTooHigh},
		"odd amount":    {func(r *x402.Requirements) { r.Amount = "0100" }, ErrNoChitOffer},
		"bad splits":    {func(r *x402.Requirements) { r.Extra.Splits = receiver("api") + ":010000" }, ErrNoChitOffer},
		"long life":     {func(r *x402.Requirements) { r.Extra.MinLifeSeconds = "31536000" }, ErrNoChitOffer},
		"realm paid": {func(r *x402.Requirements) {
			r.Extra.Splits = gnolang.DerivePkgBech32Addr(testRealm).String() + ":10000"
		}, ErrNoChitOffer},
	}
	for name, c := range cases {
		_, err := e.get(offerServer(t, c.mutate).URL)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if n := e.chain.opens.Load(); n != 0 {
		t.Fatalf("%d channels opened for refused offers", n)
	}
}

// An API cannot make the agent lock more than MaxChannels deposits.
func TestMaxChannels(t *testing.T) {
	e := newEnv(t)
	e.agent.cfg.MaxChannels = 2
	var n atomic.Int32
	srv := offerServer(t, func(r *x402.Requirements) {
		r.Extra.Splits = receiver("api"+strconv.Itoa(int(n.Add(1)))) + ":10000"
	})
	for range 2 {
		if _, err := e.get(srv.URL); err != nil && !errors.Is(err, ErrPaymentRefused) {
			t.Fatal(err)
		}
	}
	if _, err := e.get(srv.URL); !errors.Is(err, ErrTooManyChannels) {
		t.Fatalf("third channel: %v", err)
	}
	if got := e.chain.opens.Load(); got != 2 {
		t.Fatalf("%d channels opened", got)
	}
}

// refuser answers unpaid requests like the real provider and paid ones with
// whatever answer returns: a refusal reason, or "" to let the provider serve.
func (e *env) refuser(answer func(n int) string) *httptest.Server {
	e.t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(x402.HeaderSignature) == "" {
			e.srv.Config.Handler.ServeHTTP(w, r)
			return
		}
		reason := answer(int(n.Add(1)))
		if reason == "" {
			e.srv.Config.Handler.ServeHTTP(w, r)
			return
		}
		h, _ := x402.Encode(x402.PaymentRequired{X402Version: x402.Version, Error: reason})
		w.Header().Set(x402.HeaderRequired, h)
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	e.t.Cleanup(srv.Close)
	return srv
}

// signedTotal is what the agent's receipts let its APIs collect, summed over
// its channels.
func (e *env) signedTotal() int64 {
	var sum int64
	for _, r := range e.rows() {
		sum += r.Signed
	}
	return sum
}

// One call adds at most one price, whatever the API answers: an API that
// refuses every receipt as already paid, or that alternates refusals and
// service, never gets more than one price per call.
func TestOneCallAddsOnePriceAtMost(t *testing.T) {
	for name, answer := range map[string]func(int) string{
		"always total_too_low": func(int) string { return x402.ReasonTotalTooLow },
		"alternating": func(n int) string {
			if n%2 == 1 {
				return x402.ReasonTotalTooLow
			}
			return ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			srv := e.refuser(answer)
			const calls = 6
			for range calls {
				_, _ = e.get(srv.URL)
			}
			if got := e.signedTotal(); got > calls*price {
				t.Fatalf("%d calls signed %d, more than one price each", calls, got)
			}
			if e.chain.opens.Load() != 1 {
				t.Fatalf("%d channels opened", e.chain.opens.Load())
			}
		})
	}
}

// An API's word never ends a channel: only the chain does. A channel the
// chain shows open is kept, no other is opened, and the caller gets the
// refusal.
func TestAPIClaimNeverEndsALiveChannel(t *testing.T) {
	for _, reason := range []string{x402.ReasonChannelEnded, x402.ReasonUnknownChannel, x402.ReasonInsufficientFunds} {
		t.Run(reason, func(t *testing.T) {
			e := newEnv(t)
			e.agent.cfg.MaxChannels = 2
			e.mustPay(http.StatusOK)
			srv := e.refuser(func(int) string { return reason })
			for range 4 {
				var refused *RefusedError
				if _, err := e.get(srv.URL); !errors.As(err, &refused) || refused.Reason != reason {
					t.Fatalf("got %v", err)
				}
			}
			if n := e.chain.opens.Load(); n != 1 {
				t.Fatalf("%d channels opened on the API's word", n)
			}
			if r := e.rows()[0]; r.State != StateOpen || r.Signed > 5*price {
				t.Fatalf("%+v", r)
			}
		})
	}
}

// A channel closed from the web is left once the chain shows it: the call
// that found out is refused (its receipt was new), the next one opens a new
// channel.
func TestChannelClosedOnChainIsReplaced(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	id := e.rows()[0].ChannelID
	e.chain.mu.Lock()
	ch := e.chain.channels[id]
	ch.ClosedAt = time.Now().Add(-time.Minute).Unix()
	ch.Deadline = receipt.Deadline(ch.ExpiresAt, ch.ClosedAt)
	e.chain.channels[id] = ch
	e.chain.mu.Unlock()
	srv := e.refuser(func(n int) string {
		if n == 1 {
			return x402.ReasonChannelEnded
		}
		return ""
	})
	var refused *RefusedError
	if _, err := e.get(srv.URL); !errors.As(err, &refused) || refused.Reason != x402.ReasonChannelEnded {
		t.Fatalf("got %v", err)
	}
	if r := e.rows()[0]; r.State != StateEnded {
		t.Fatalf("%+v", r)
	}
	e.mustPayAt(srv.URL, http.StatusOK)
	if e.chain.opens.Load() != 2 {
		t.Fatalf("%d channels", e.chain.opens.Load())
	}
}

// A lost answer: the same receipt goes again, and the provider charges it
// once.
func TestLostAnswerResendsTheSameReceipt(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	var drop atomic.Bool
	drop.Store(true)
	var seen []string
	var mu sync.Mutex
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get(x402.HeaderSignature); h != "" {
			var pp x402.PaymentPayload
			_ = x402.Decode(h, &pp)
			mu.Lock()
			seen = append(seen, pp.Payload.Cumulative)
			mu.Unlock()
			if drop.Swap(false) {
				// the call is served and its answer lost
				rec := httptest.NewRecorder()
				r2 := r.Clone(r.Context())
				r2.URL.Path = "/"
				e.prov.Protect(price, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(rec, r2)
				hj, _ := w.(http.Hijacker)
				c, _, _ := hj.Hijack()
				_ = c.Close()
				return
			}
		}
		e.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	// Go's client may resend the GET by itself on the cut connection; either
	// way the next try carries the same receipt
	if _, err := e.get(proxy.URL); err != nil {
		e.mustPayAt(proxy.URL, http.StatusOK)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 3 || seen[0] != "200" || seen[1] != "200" || seen[len(seen)-1] != "300" {
		t.Fatalf("receipts sent: %v", seen)
	}
	if r := e.rows()[0]; r.Acked != 3*price {
		t.Fatalf("acked %d", r.Acked)
	}
}

// loseAnswer makes one paid call whose answer never reaches the agent: the
// provider serves it and keeps the receipt, and the connection is cut. Go's
// client may send the GET again by itself; either way the call fails.
func (e *env) loseAnswer() {
	e.t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(x402.HeaderSignature) == "" {
			e.srv.Config.Handler.ServeHTTP(w, r)
			return
		}
		e.srv.Config.Handler.ServeHTTP(httptest.NewRecorder(), r)
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		_ = c.Close()
	}))
	defer srv.Close()
	if _, err := e.get(srv.URL); err == nil {
		e.t.Fatal("the lost answer looked like success")
	}
}

// dearRoute is another route of e's provider, at the given price.
func (e *env) dearRoute(p int64) *httptest.Server {
	e.t.Helper()
	srv := httptest.NewServer(e.prov.Protect(p, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	e.t.Cleanup(srv.Close)
	return srv
}

// A dearer route of the same API after an answer was lost: the API holds
// the receipt the agent never heard back about, and the call is paid on top
// of it, one price.
func TestDearerCallAfterALostAnswer(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.loseAnswer()
	if r := e.rows()[0]; r.Signed != 2*price || r.Acked != price {
		t.Fatalf("before: %+v", r)
	}
	dear := httptest.NewServer(e.prov.Protect(2*price, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	defer dear.Close()
	e.mustPayAt(dear.URL, http.StatusOK)
	if r := e.rows()[0]; r.Acked != 4*price || r.Signed != 4*price {
		t.Fatalf("after: acked %d signed %d, want %d", r.Acked, r.Signed, 4*price)
	}
	e.mustPay(http.StatusOK)
	if r := e.rows()[0]; r.Acked != 5*price {
		t.Fatalf("next call: acked %d", r.Acked)
	}
}

// An API that refuses every receipt still gets at most one price per call,
// whatever the price of the route.
func TestDearerRefusalAddsOnePriceAtMost(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.loseAnswer()
	dear := e.dearRoute(2 * price)
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(x402.HeaderSignature) == "" {
			dear.Config.Handler.ServeHTTP(w, r)
			return
		}
		h, _ := x402.Encode(x402.PaymentRequired{X402Version: x402.Version, Error: x402.ReasonTotalTooLow})
		w.Header().Set(x402.HeaderRequired, h)
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	defer refuse.Close()
	for range 3 {
		before := e.signedTotal()
		if _, err := e.get(refuse.URL); !errors.Is(err, ErrPaymentRefused) {
			t.Fatalf("not refused: %v", err)
		}
		if got := e.signedTotal() - before; got > 2*price {
			t.Fatalf("one call signed %d more, above its price %d", got, 2*price)
		}
	}
}

// A dearer call that does not fit on top of what the API holds ends the
// channel instead of moving to another one: the call is refused, adds less
// than its price, and the next call opens a new channel.
func TestDearerCallStaysOnItsChannel(t *testing.T) {
	e := newEnv(t)
	for range 7 {
		e.mustPay(http.StatusOK)
	}
	e.loseAnswer()
	before := e.signedTotal()
	if _, err := e.get(e.dearRoute(3 * price).URL); !errors.Is(err, ErrPaymentRefused) {
		t.Fatalf("not refused: %v", err)
	}
	if got := e.signedTotal() - before; got > 3*price {
		t.Fatalf("one call signed %d more, above its price %d", got, 3*price)
	}
	if n := e.chain.opens.Load(); n != 1 {
		t.Fatalf("%d channels opened during the call", n)
	}
	if r := e.rows()[0]; r.State != StateEnded {
		t.Fatalf("state %s, want %s", r.State, StateEnded)
	}
	e.mustPayAt(e.dearRoute(3*price).URL, http.StatusOK)
}

// chit close while a dearer call is refused: nothing more is signed on the
// closing channel and no other channel takes the call.
func TestCloseDuringADearerCall(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.loseAnswer()
	key := e.rows()[0].Key
	before := e.signedTotal()
	dear := e.prov.Protect(2*price, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(x402.HeaderSignature) != "" && n.Add(1) == 1 {
			_ = e.store.setState(context.Background(), key, StateClosing)
		}
		dear.ServeHTTP(w, r)
	}))
	defer srv.Close()
	if _, err := e.get(srv.URL); !errors.Is(err, ErrPaymentRefused) {
		t.Fatalf("not refused: %v", err)
	}
	if got := e.signedTotal() - before; got > 2*price {
		t.Fatalf("one call signed %d more, above its price %d", got, 2*price)
	}
	if n := e.chain.opens.Load(); n != 1 {
		t.Fatalf("%d channels opened", n)
	}
}

// The owner's close pays only what the API confirmed, even after receipts
// that never reached it and a refused dearer call.
func TestCloseNeverPaysWhatTheAPIDidNotHold(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.loseAnswer()
	row := e.rows()[0]
	// a dearer receipt signed whose request never left
	if _, _, _, err := e.store.sign(context.Background(), row.Key, 3*price, func(seed []byte, total int64) ([]byte, error) {
		return receipt.Sign(ed25519.NewKeyFromSeed(seed), testChain, testRealm, row.ChannelID, total)
	}); err != nil {
		t.Fatal(err)
	}
	dear := e.prov.Protect(4*price, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(x402.HeaderSignature) != "" && n.Add(1) > 1 {
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			_ = c.Close()
			return
		}
		dear.ServeHTTP(w, r)
	}))
	defer srv.Close()
	_, _ = e.get(srv.URL)
	if _, err := e.owner.CloseChannel(context.Background(), row.ChannelID); err != nil {
		t.Fatal(err)
	}
	if len(e.chain.closes) != 1 || e.chain.closes[0] > 2*price {
		t.Fatalf("close paid %v; the API confirmed %d", e.chain.closes, 2*price)
	}
}

// Dearer calls at once after a lost answer: each served call pays exactly
// one price on top of what the API holds.
func TestConcurrentDearerCalls(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.loseAnswer()
	dear := e.dearRoute(2 * price)
	const calls = 4
	var wg sync.WaitGroup
	var served atomic.Int32
	for range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if status, err := e.get(dear.URL); err == nil && status == http.StatusOK {
				served.Add(1)
			}
		}()
	}
	wg.Wait()
	var acked int64
	for _, r := range e.rows() {
		acked += r.Acked
	}
	if want := 2*price + int64(served.Load())*2*price; acked != want || served.Load() != calls {
		t.Fatalf("served %d of %d, acked %d, want %d", served.Load(), calls, acked, want)
	}
}

func (e *env) mustPayAt(url string, want int) {
	e.t.Helper()
	status, err := e.get(url)
	if err != nil {
		e.t.Fatal(err)
	}
	if status != want {
		e.t.Fatalf("status %d, want %d", status, want)
	}
}

// A receipt never follows a redirect.
func TestReceiptNeverFollowsARedirect(t *testing.T) {
	e := newEnv(t)
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Header.Get(x402.HeaderSignature) != "" {
			leaked.Store(true)
		}
	}))
	defer other.Close()
	e.srv.Config.Handler = e.prov.Protect(price, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	e.mustPay(http.StatusFound)
	if leaked.Load() {
		t.Fatal("the receipt reached the redirect target")
	}
}

func TestPlainHTTPOnlyToLocalhost(t *testing.T) {
	e := newEnv(t)
	for _, u := range []string{"http://example.com/x", "http://192.0.2.1/x", "ftp://example.com"} {
		if _, err := e.get(u); !errors.Is(err, ErrInsecureURL) {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"http://localhost:1/x", "http://127.0.0.1:1/x", "http://[::1]:1/x"} {
		if _, err := e.get(u); errors.Is(err, ErrInsecureURL) {
			t.Errorf("%s refused", u)
		}
	}
}

// Many calls at once on one API share one channel; none is lost or paid
// twice.
func TestConcurrentCallsShareOneChannel(t *testing.T) {
	e := newEnv(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if status, err := e.get(e.srv.URL); err != nil || status != http.StatusOK {
				t.Errorf("%d %v", status, err)
			}
		})
	}
	wg.Wait()
	if e.chain.opens.Load() != 1 {
		t.Fatalf("%d channels", e.chain.opens.Load())
	}
	if r := e.rows()[0]; r.Acked != 8*price || e.served.Load() != 8 {
		t.Fatalf("acked %d, served %d", r.Acked, e.served.Load())
	}
}

// A channel closed from the web (or full) is left, and a new one opened.
func TestEndedChannelIsReplaced(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	id := e.rows()[0].ChannelID
	e.chain.mu.Lock()
	ch := e.chain.channels[id]
	ch.ClosedAt = time.Now().Add(-time.Minute).Unix()
	ch.Deadline = receipt.Deadline(ch.ExpiresAt, ch.ClosedAt)
	e.chain.channels[id] = ch
	e.chain.mu.Unlock()
	if err := e.store.setState(context.Background(), e.rows()[0].Key, StateEnded); err != nil {
		t.Fatal(err)
	}
	e.mustPay(http.StatusOK)
	if e.chain.opens.Load() != 2 {
		t.Fatalf("%d channels", e.chain.opens.Load())
	}
	// a full channel too: 10 calls fill 1000
	for range 10 {
		e.mustPay(http.StatusOK)
	}
	if e.chain.opens.Load() != 3 {
		t.Fatalf("%d channels after filling one", e.chain.opens.Load())
	}
}

// Owner, step 4: chit close stops the agent signing and pays only what was
// served.
func TestCloseStopsSigningAndPaysWhatWasServed(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.status.Store(http.StatusInternalServerError)
	e.mustPay(http.StatusInternalServerError) // signed 200, served 100
	id := e.rows()[0].ChannelID
	if _, err := e.owner.CloseChannel(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if len(e.chain.closes) != 1 || e.chain.closes[0] != price {
		t.Fatalf("close paid %v", e.chain.closes)
	}
	e.status.Store(http.StatusOK)
	e.mustPay(http.StatusOK)
	if r := e.rows()[0]; r.State != StateClosed || r.Signed != 2*price {
		t.Fatalf("closed channel after close: %+v", r)
	}
	if e.chain.opens.Load() != 2 {
		t.Fatal("no new channel after close")
	}
}

// Agent, step 5 (H35): past its deadline a channel is reclaimed with the
// latest served receipt, once.
func TestReclaimDue(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.mustPay(http.StatusOK)
	r := e.rows()[0]
	e.owner.Now = func() time.Time { return time.Unix(receipt.Deadline(r.ExpiresAt, 0), 0) }
	res, err := e.owner.ReclaimDue(context.Background())
	if err != nil || len(res) != 1 || res[0].Err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	if len(e.chain.reclaims) != 1 || e.chain.reclaims[0] != 2*price {
		t.Fatalf("reclaim paid %v", e.chain.reclaims)
	}
	if res, _ = e.owner.ReclaimDue(context.Background()); len(res) != 0 {
		t.Fatalf("second run: %+v", res)
	}
	if got := e.rows()[0].State; got != StateReclaimed {
		t.Fatal(got)
	}
}

// The chain charges the fee of an OpenChannel that runs and fails: each one
// holds its place in MaxChannels for 24 hours, so failed openings cost at most
// MaxChannels fees a day. One that never left (no hash) costs nothing and is
// not counted.
func TestRefusedOpensHoldTheirPlace(t *testing.T) {
	e := newEnv(t)
	e.agent.cfg.MaxChannels = 2
	unsent, err := e.store.addOpening(context.Background(), Row{ChainID: testChain, Realm: testRealm,
		Splits: e.splits, Seed: make([]byte, 32), Deposit: 1000, ExpiresAt: time.Now().Add(time.Hour).Unix(),
		OpenedAt: time.Now().Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.failOpening(context.Background(), unsent, ""); err != nil {
		t.Fatal(err)
	}

	e.chain.openErr = chain.ErrTxFailed
	for range 2 {
		if _, err := e.get(e.srv.URL); !errors.Is(err, chain.ErrTxFailed) {
			t.Fatal(err)
		}
	}
	if _, err := e.get(e.srv.URL); !errors.Is(err, ErrTooManyChannels) {
		t.Fatalf("third try: %v", err)
	}
	if n := e.chain.opens.Load(); n != 2 {
		t.Fatalf("%d openings sent, want 2", n)
	}

	e.chain.openErr = nil
	e.agent.cfg.Now = func() time.Time { return time.Now().Add(failedTxHold + time.Minute) }
	e.mustPay(http.StatusOK)
	if n := e.chain.opens.Load(); n != 3 {
		t.Fatalf("%d openings sent, want 3", n)
	}
}

// A transaction the node refuses before running it costs nothing: the opening
// does not hold a place and can be sent again at once, and so can a Reclaim.
func TestRejectedTxIsNotHeld(t *testing.T) {
	e := newEnv(t)
	e.agent.cfg.MaxChannels = 1
	rejected := fmt.Errorf("%w: %w", chain.ErrTxFailed, chain.ErrTxRejected)
	e.chain.openErr = rejected
	for range 2 {
		if _, err := e.get(e.srv.URL); !errors.Is(err, chain.ErrTxRejected) {
			t.Fatal(err)
		}
	}
	if n := e.chain.opens.Load(); n != 2 {
		t.Fatalf("%d openings sent, want 2", n)
	}
	for _, r := range e.rows() {
		if r.State != StateFailed || r.OpenTx != "" {
			t.Fatalf("rejected opening kept: %+v", r)
		}
	}
	e.chain.openErr = nil
	e.mustPay(http.StatusOK)

	r := e.rows()[2]
	e.owner.Now = func() time.Time { return time.Unix(receipt.Deadline(r.ExpiresAt, 0), 0) }
	e.chain.reclaimErr = rejected
	for range 2 {
		if res, _ := e.owner.ReclaimDue(context.Background()); len(res) != 1 || !errors.Is(res[0].Err, chain.ErrTxRejected) {
			t.Fatalf("%+v", res)
		}
	}
	if e.chain.reclaimTries != 2 {
		t.Fatalf("%d reclaims sent, want 2", e.chain.reclaimTries)
	}
}

// A Reclaim that ran and failed on chain is not sent again for 24 hours.
func TestRefusedReclaimWaits(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	r := e.rows()[0]
	at := time.Unix(receipt.Deadline(r.ExpiresAt, 0), 0)
	e.owner.Now = func() time.Time { return at }
	e.chain.reclaimErr = chain.ErrTxFailed
	if res, err := e.owner.ReclaimDue(context.Background()); err != nil || len(res) != 1 || !errors.Is(res[0].Err, chain.ErrTxFailed) {
		t.Fatalf("%+v %v", res, err)
	}
	if res, _ := e.owner.ReclaimDue(context.Background()); len(res) != 1 || !errors.Is(res[0].Err, ErrReclaimWait) {
		t.Fatalf("second run: %+v", res)
	}
	if e.chain.reclaimTries != 1 {
		t.Fatalf("%d reclaims sent, want 1", e.chain.reclaimTries)
	}

	e.chain.reclaimErr = nil
	e.owner.Now = func() time.Time { return at.Add(failedTxHold) }
	if res, err := e.owner.ReclaimDue(context.Background()); err != nil || len(res) != 1 || res[0].Err != nil {
		t.Fatalf("after the wait: %+v %v", res, err)
	}
	if got := e.rows()[0].State; got != StateReclaimed {
		t.Fatal(got)
	}
}

// An OpenChannel with no answer is found by its hash later; one the chain
// refused is not counted.
func TestUnansweredOpenIsFoundLater(t *testing.T) {
	e := newEnv(t)
	e.chain.openErr = errors.New("rpc timeout")
	if _, err := e.get(e.srv.URL); err == nil {
		t.Fatal("no error")
	}
	if r := e.rows()[0]; r.State != StateOpening || r.OpenTx == "" {
		t.Fatalf("%+v", r)
	}
	e.chain.openErr = nil
	if _, err := e.owner.ReclaimDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := e.rows()[0]; r.State != StateOpen || r.ChannelID == 0 {
		t.Fatalf("not resolved: %+v", r)
	}

	e.chain.openErr = chain.ErrTxFailed
	e.agent.cfg.MaxChannels = 2
	srv := offerServer(t, func(r *x402.Requirements) { r.Extra.Splits = receiver("other") + ":10000" })
	if _, err := e.get(srv.URL); !errors.Is(err, chain.ErrTxFailed) {
		t.Fatal(err)
	}
	if r := e.rows()[1]; r.State != StateFailed {
		t.Fatalf("refused open: %+v", r)
	}
}

// An opening with no answer is looked up by the next call before anything
// else is opened: it is used once found, never doubled while unknown, and it
// holds its place in MaxChannels however long it takes.
func TestPendingOpenIsResolvedBeforeAnother(t *testing.T) {
	e := newEnv(t)
	e.chain.openErr = errors.New("rpc timeout")
	if _, err := e.get(e.srv.URL); err == nil {
		t.Fatal("no error")
	}
	e.chain.openErr = nil
	e.mustPay(http.StatusOK) // found by its hash and used
	if n := e.chain.opens.Load(); n != 1 {
		t.Fatalf("%d channels opened", n)
	}

	e.agent.cfg.MaxChannels = 2
	e.chain.lost = true
	other := offerServer(t, func(r *x402.Requirements) { r.Extra.Splits = receiver("other") + ":10000" })
	_, _ = e.get(other.URL)
	e.agent.cfg.Now = func() time.Time { return time.Now().Add(48 * time.Hour) }
	for range 3 {
		if _, err := e.get(other.URL); !errors.Is(err, ErrOpenPending) {
			t.Fatalf("got %v", err)
		}
	}
	third := offerServer(t, func(r *x402.Requirements) { r.Extra.Splits = receiver("third") + ":10000" })
	if _, err := e.get(third.URL); !errors.Is(err, ErrTooManyChannels) {
		t.Fatalf("a pending opening lost its place: %v", err)
	}
	if n := e.chain.opens.Load(); n != 2 {
		t.Fatalf("%d channels opened", n)
	}
}

// An opening whose transaction never reached the chain is given up once the
// realm would refuse its expiry: it can no longer land, and its API and its
// place in MaxChannels are free again.
func TestLostOpeningIsGivenUpWhenItCanNoLongerLand(t *testing.T) {
	e := newEnv(t)
	e.agent.cfg.MaxChannels = 1
	e.chain.lost = true
	_, _ = e.get(e.srv.URL)
	r := e.rows()[0]
	e.chain.lost = false
	stillPossible := time.Unix(r.ExpiresAt, 0).Add(-realmMinLife)
	e.agent.cfg.Now = func() time.Time { return stillPossible }
	if _, err := e.get(e.srv.URL); !errors.Is(err, ErrOpenPending) {
		t.Fatalf("given up while it could still land: %v", err)
	}
	e.agent.cfg.Now = func() time.Time { return stillPossible.Add(clockMargin) }
	if _, err := e.get(e.srv.URL); err != nil && !errors.Is(err, ErrPaymentRefused) {
		t.Fatal(err)
	}
	if got := e.rows()[0].State; got != StateFailed {
		t.Fatalf("lost opening: %s", got)
	}
	if n := e.chain.opens.Load(); n != 2 {
		t.Fatalf("%d channels opened", n)
	}
}

// A pending opening never stops payments on channels already open, and a
// node that cannot be asked about it keeps it pending.
func TestPendingOpeningNeedsNoChainToPay(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.chain.lost = true
	other := offerServer(t, func(r *x402.Requirements) { r.Extra.Splits = receiver("other") + ":10000" })
	_, _ = e.get(other.URL)
	e.chain.lost = false
	e.chain.lookupErr = errors.New("rpc: connection refused")
	e.mustPay(http.StatusOK)
	if _, err := e.get(other.URL); !errors.Is(err, ErrOpenPending) {
		t.Fatalf("got %v", err)
	}
	if r := e.rows()[1]; r.State != StateOpening {
		t.Fatalf("%+v", r)
	}
}

// A node behind the chain that does not find a young channel never makes the
// agent give it up: no channel leaves the realm before its first deadline.
func TestNodeBehindNeverDropsAChannel(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.chain.behind = true
	srv := e.refuser(func(int) string { return x402.ReasonUnknownChannel })
	if _, err := e.get(srv.URL); !errors.Is(err, ErrPaymentRefused) {
		t.Fatalf("got %v", err)
	}
	id := e.rows()[0].ChannelID
	if _, err := e.owner.CloseChannel(context.Background(), id); !errors.Is(err, chain.ErrNotFound) {
		t.Fatalf("close: %v", err)
	}
	if _, err := e.owner.ReclaimDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := e.rows()[0]; r.State == StateReclaimed {
		t.Fatalf("dropped on a node's word: %+v", r)
	}
	// once its deadline has passed, not found means it was reclaimed
	r := e.rows()[0]
	e.owner.Now = func() time.Time { return time.Unix(receipt.Deadline(r.ExpiresAt, r.OpenedAt), 0).Add(clockMargin) }
	if _, err := e.owner.ReclaimDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := e.rows()[0].State; got != StateReclaimed {
		t.Fatal(got)
	}
}

// The realm refuses an expiry under 2 hours or over 365 days from its
// block, so the agent's channel life keeps a margin on both ends.
func TestChannelLifeFitsTheRealm(t *testing.T) {
	e := newEnv(t)
	for life, ok := range map[time.Duration]bool{
		2 * time.Hour:                     false,
		2*time.Hour + 10*time.Minute:      true,
		365 * 24 * time.Hour:              false,
		365*24*time.Hour - 10*time.Minute: true,
	} {
		cfg := e.agent.cfg
		cfg.ChannelLife = life
		a, err := New(cfg, e.store, e.chain, filepath.Join(t.TempDir(), "x.db"))
		if (err == nil) != ok {
			t.Errorf("life %v: %v", life, err)
		}
		if a != nil {
			_ = a.Close()
		}
	}
}

// A close that cannot be sent leaves the channel as it was.
func TestCloseWithoutGasChangesNothing(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.owner.Network = chain.Network{ChainID: testChain, Realm: testRealm}
	if _, err := e.owner.CloseChannel(context.Background(), e.rows()[0].ChannelID); !errors.Is(err, chain.ErrGasNotSet) {
		t.Fatalf("got %v", err)
	}
	if r := e.rows()[0]; r.State != StateOpen {
		t.Fatalf("%+v", r)
	}
	e.mustPay(http.StatusOK)
}

// An opening another process gave up on is never sent: its hash is refused,
// so no deposit can land on a row nobody will reclaim. A young opening with
// no hash is still being signed and is left alone.
func TestGivenUpOpeningIsNeverSent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := time.Now()
	key, err := e.store.addOpening(ctx, Row{ChainID: testChain, Realm: testRealm, Splits: e.splits,
		Seed: make([]byte, 32), Deposit: 1000, ExpiresAt: now.Add(time.Hour).Unix(), OpenedAt: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := e.store.get(ctx, key)
	if r, err = resolveOpening(ctx, e.store, e.chain, r, now.Unix()); err != nil || r.State != StateOpening {
		t.Fatalf("young opening: %+v %v", r, err)
	}
	if r, err = resolveOpening(ctx, e.store, e.chain, r, now.Add(unsentOpening).Unix()); err != nil || r.State != StateFailed {
		t.Fatalf("old opening: %+v %v", r, err)
	}
	if err := e.store.setOpenTx(ctx, key, "tx"); err == nil {
		t.Fatal("hash stored for a given-up opening")
	}

	// a stale view with no hash never fails an opening that was sent since
	key, _ = e.store.addOpening(ctx, Row{ChainID: testChain, Realm: testRealm, Splits: e.splits,
		Seed: make([]byte, 32), Deposit: 1000, ExpiresAt: now.Add(time.Hour).Unix(), OpenedAt: now.Unix()})
	stale, _ := e.store.get(ctx, key)
	if err := e.store.setOpenTx(ctx, key, "sent"); err != nil {
		t.Fatal(err)
	}
	if r, err = resolveOpening(ctx, e.store, e.chain, stale, now.Add(unsentOpening).Unix()); err != nil || r.State != StateOpening {
		t.Fatalf("sent opening failed from a stale view: %+v %v", r, err)
	}
}

// A call's own limit is below the owner's: the API is paid only within it,
// and no call may raise it above MaxPrice.
func TestPayUpToKeepsTheCallsLimit(t *testing.T) {
	e := newEnv(t)
	req := func() *http.Request {
		r, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, e.srv.URL, nil)
		return r
	}
	refused := func(limit int64, want error) {
		t.Helper()
		resp, _, err := e.agent.PayUpTo(context.Background(), req(), limit)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, want) {
			t.Fatalf("limit %d: %v", limit, err)
		}
	}
	refused(price-1, ErrPriceTooHigh)
	for _, limit := range []int64{0, -1, 501} {
		refused(limit, ErrAboveMaxPrice)
	}
	if n := e.chain.opens.Load(); n != 0 {
		t.Fatalf("%d channels opened", n)
	}
	resp, pay, err := e.agent.PayUpTo(context.Background(), req(), price)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if pay.Price != price || pay.Receivers != e.splits || pay.ChannelID == 0 || pay.Total != price {
		t.Fatalf("%+v", pay)
	}
}

// Quote asks the price without paying; a URL that does not ask for a chit
// payment says so with its status.
func TestQuote(t *testing.T) {
	e := newEnv(t)
	q, status, err := e.agent.Quote(context.Background(), e.srv.URL)
	if err != nil || status != http.StatusPaymentRequired || q.Price != price || q.Receivers != e.splits {
		t.Fatalf("%+v %d %v", q, status, err)
	}
	free := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "secret") }))
	defer free.Close()
	if _, status, err := e.agent.Quote(context.Background(), free.URL); !errors.Is(err, ErrNotChitAPI) || status != http.StatusOK {
		t.Fatalf("%d %v", status, err)
	}
	dear := offerServer(t, func(r *x402.Requirements) { r.Amount = "501" })
	if q, _, err := e.agent.Quote(context.Background(), dear.URL); !errors.Is(err, ErrPriceTooHigh) || q.Price != 501 {
		t.Fatalf("%+v %v", q, err)
	}
	if e.chain.opens.Load() != 0 || e.served.Load() != 0 {
		t.Fatal("a quote paid or was served")
	}
}

func TestOneAgentPerFile(t *testing.T) {
	e := newEnv(t)
	if _, err := New(e.agent.cfg, e.store, e.chain, e.dbPath); err == nil {
		t.Fatal("second agent on the same agent.db")
	}
}

func TestBusyChannelIsRetried(t *testing.T) {
	e := newEnv(t)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(x402.HeaderSignature) != "" && n.Add(1) == 1 {
			h, _ := x402.Encode(x402.PaymentRequired{X402Version: x402.Version, Error: x402.ReasonChannelBusy})
			w.Header().Set(x402.HeaderRequired, h)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusConflict)
			return
		}
		e.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	e.mustPayAt(srv.URL, http.StatusOK)
	if n.Load() != 2 {
		t.Fatalf("%d paid tries", n.Load())
	}
}

// A receipt is on disk before it leaves: after a call with no answer and a
// restart, the agent still knows the total it signed.
func TestSignedReceiptSurvivesARestart(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(x402.HeaderSignature) == "" {
			e.srv.Config.Handler.ServeHTTP(w, r)
			return
		}
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		_ = c.Close()
	}))
	defer cut.Close()
	if _, err := e.get(cut.URL); err == nil {
		t.Fatal("no answer looked like success")
	}
	_ = e.agent.Close()
	_ = e.store.Close()
	s, err := OpenStore(e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	rows, _ := s.Rows(context.Background(), testChain, testRealm)
	if len(rows) != 1 || rows[0].Signed != 2*price || rows[0].Acked != price || len(rows[0].SignedSig) != 64 {
		t.Fatalf("after restart: %+v", rows)
	}
}

// servedTop records the highest total an API route served.
type servedTop struct {
	mu  sync.Mutex
	top int64
}

func (s *servedTop) set(v int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.top = max(s.top, v)
}

// cutRoute is a route of e's provider at price p; when cut, a paid answer it
// served never reaches the agent.
func (e *env) cutRoute(p int64, served *servedTop, cut bool) *httptest.Server {
	e.t.Helper()
	h := e.prov.Protect(p, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var pp x402.PaymentPayload
		if x402.Decode(r.Header.Get(x402.HeaderSignature), &pp) == nil {
			c, _ := strconv.ParseInt(pp.Payload.Cumulative, 10, 64)
			served.set(c)
		}
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(x402.HeaderSignature) == "" || !cut {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code < http.StatusBadRequest {
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			_ = c.Close()
			return
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	e.t.Cleanup(srv.Close)
	return srv
}

// A receipt sent again and refused as too low is not one the API served:
// after lost answers of growing prices, closing pays no more than the API
// served on the channel.
func TestCloseNeverPaysARefusedResend(t *testing.T) {
	e := newEnv(t)
	e.agent.cfg.MaxPrice = 5000
	e.agent.cfg.ChannelDeposit = 1600
	served := &servedTop{}
	e.mustPay(http.StatusOK)
	e.loseAnswer()
	served.set(2 * price)
	_, _ = e.get(e.cutRoute(200, served, true).URL)
	_, _ = e.get(e.cutRoute(400, served, true).URL)
	_, _ = e.get(e.cutRoute(800, served, false).URL)
	_, _ = e.get(e.cutRoute(500, served, false).URL)
	first := e.rows()[0]
	if _, err := e.owner.CloseChannel(context.Background(), first.ChannelID); err != nil {
		t.Fatal(err)
	}
	if len(e.chain.closes) != 1 || e.chain.closes[0] > served.top {
		t.Fatalf("close paid %v; the API served at most %d on the channel", e.chain.closes, served.top)
	}
}

// toOldSchema turns e's agent.db into one written before the base column and
// the maybe_held table were filled, and opens it again.
func (e *env) toOldSchema() {
	e.t.Helper()
	_ = e.agent.Close()
	_ = e.store.Close()
	db, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		e.t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('channels') WHERE name = 'base'`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	if n == 1 {
		if _, err := db.Exec(`ALTER TABLE channels DROP COLUMN base`); err != nil {
			e.t.Fatal(err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE channels DROP COLUMN reclaim_failed_at`); err != nil {
		e.t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM maybe_held`); err != nil {
		e.t.Fatal(err)
	}
	_ = db.Close()
}

func (e *env) reopen() {
	e.t.Helper()
	var err error
	if e.store, err = OpenStore(e.dbPath); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = e.store.Close() })
	if e.agent, err = New(e.agent.cfg, e.store, e.chain, e.dbPath); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = e.agent.Close() })
	e.owner.Store = e.store
}

// An agent.db from before the base column, with an answer lost: the dearer
// call is paid at the first try on top of the lost receipt, and closing pays
// what the API served.
func TestOldAgentDBKeepsTheLostReceipt(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.loseAnswer()
	e.toOldSchema()
	e.reopen()
	served := &servedTop{}
	if status, err := e.get(e.cutRoute(3*price, served, false).URL); err != nil || status != http.StatusOK {
		t.Fatalf("dearer call: %d %v", status, err)
	}
	if served.top != 5*price {
		t.Fatalf("the API served %d, want %d", served.top, 5*price)
	}
	if _, err := e.owner.CloseChannel(context.Background(), e.rows()[0].ChannelID); err != nil {
		t.Fatal(err)
	}
	if len(e.chain.closes) != 1 || e.chain.closes[0] != 5*price {
		t.Fatalf("close paid %v, want %d", e.chain.closes, 5*price)
	}
}

// Two processes opening an old agent.db at once bring it up to date once.
func TestOldAgentDBIsMigratedOnce(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.loseAnswer()
	e.toOldSchema()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			s, err := OpenStore(e.dbPath)
			if err == nil {
				err = s.Close()
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	e.reopen()
	var cols, held int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM pragma_table_info('channels') WHERE name = 'base'`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if err := e.store.db.QueryRow(`SELECT count(*) FROM maybe_held WHERE total = ?`, 2*price).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if cols != 1 || held != 1 {
		t.Fatalf("base columns %d, lost receipts recorded %d", cols, held)
	}
	if err := e.store.db.QueryRow(`SELECT count(*) FROM pragma_table_info('channels') WHERE name = 'reclaim_failed_at'`).Scan(&cols); err != nil || cols != 1 {
		t.Fatalf("reclaim_failed_at columns %d %v", cols, err)
	}
}

// A reclaimed channel keeps no receipt the API may hold.
func TestReclaimForgetsMaybeHeld(t *testing.T) {
	e := newEnv(t)
	e.mustPay(http.StatusOK)
	e.loseAnswer()
	r := e.rows()[0]
	e.owner.Now = func() time.Time { return time.Unix(receipt.Deadline(r.ExpiresAt, 0), 0) }
	if res, err := e.owner.ReclaimDue(context.Background()); err != nil || len(res) != 1 || res[0].Err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM maybe_held WHERE key = ?`, r.Key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d receipts kept for a reclaimed channel", n)
	}
}
