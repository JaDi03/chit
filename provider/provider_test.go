package provider

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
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
	"time"

	"github.com/btcsuite/btcd/btcutil/bech32"

	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/receipt"
	"github.com/JaDi03/chit/x402"
)

// Tests with simulated chain data: the realm is replaced by fakeChain.

const (
	testChain = "dev"
	testRealm = "gno.land/r/test/chit/v1"
	price     = int64(100)
)

var t0 = time.Unix(1_800_000_000, 0)

type fakeChain struct {
	mu       sync.Mutex
	channels map[uint64]chain.Channel
	down     bool
	reads    atomic.Int64
	settles  []settleCall
	settleFn func(id uint64, cum int64) error
}

type settleCall struct {
	id  uint64
	cum int64
	sig []byte
}

func (f *fakeChain) GetChannel(id uint64) (chain.Channel, error) {
	f.reads.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return chain.Channel{}, errors.New("rpc down")
	}
	ch, ok := f.channels[id]
	if !ok {
		return chain.Channel{}, chain.ErrNotFound
	}
	return ch, nil
}

func (f *fakeChain) Settle(id uint64, cum int64, sig []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.settleFn != nil {
		if err := f.settleFn(id, cum); err != nil {
			return "", err
		}
	}
	f.settles = append(f.settles, settleCall{id, cum, sig})
	ch := f.channels[id]
	ch.Settled = cum
	f.channels[id] = ch
	return "tx" + strconv.FormatInt(cum, 10), nil
}

func (f *fakeChain) set(ch chain.Channel) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channels[ch.ID] = ch
}

type env struct {
	t      *testing.T
	p      *Provider
	store  *Store
	chain  *fakeChain
	key    ed25519.PrivateKey
	splits string
	now    *time.Time
	calls  atomic.Int64
	status int
	h      http.Handler
}

func addr(t *testing.T, b byte) string {
	t.Helper()
	data := make([]byte, 20)
	data[0] = b
	a, err := bech32.EncodeFromBase256("g", data)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, key: key, splits: addr(t, 1) + ":10000", status: http.StatusOK}
	now := t0
	e.now = &now
	e.chain = &fakeChain{channels: map[uint64]chain.Channel{}}
	e.chain.set(e.channelWith(1, pub, e.splits, 1000))
	e.store, err = OpenStore(filepath.Join(t.TempDir(), "chit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.store.Close() })
	e.p = e.provider(Config{})
	return e
}

func (e *env) channelWith(id uint64, pub []byte, splits string, capacity int64) chain.Channel {
	exp := t0.Add(24 * time.Hour).Unix()
	return chain.Channel{ID: id, Owner: addr(e.t, 9), PubKey: pub, Splits: splits, Capacity: capacity,
		ExpiresAt: exp, Deadline: receipt.Deadline(exp, 0)}
}

func (e *env) provider(cfg Config) *Provider {
	cfg.Network = chain.Network{ChainID: testChain, Realm: testRealm}
	cfg.Splits = e.splits
	cfg.Now = func() time.Time { return *e.now }
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	p, err := New(cfg, e.store, e.chain)
	if err != nil {
		e.t.Fatal(err)
	}
	e.h = p.Protect(price, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		e.calls.Add(1)
		w.WriteHeader(e.status)
		_, _ = w.Write([]byte("weather"))
	}))
	return p
}

func (e *env) requirements() x402.Requirements {
	return x402.Requirements{
		Scheme: x402.Scheme, Network: "gno:" + testChain, Amount: strconv.FormatInt(price, 10), Asset: "ugnot",
		PayTo: addr(e.t, 1), MaxTimeoutSeconds: 60,
		Extra: x402.Extra{PaymentFlow: "authorization", Realm: testRealm, Splits: e.splits, MinLifeSeconds: "600"},
	}
}

func (e *env) header(chainID, realm string, id uint64, cum int64) string {
	sig, err := receipt.Sign(e.key, chainID, realm, id, cum)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.headerWith(e.requirements(), x402.Receipt{
		ChannelID: strconv.FormatUint(id, 10), Cumulative: strconv.FormatInt(cum, 10),
		Signature: base64.StdEncoding.EncodeToString(sig),
	})
}

func (e *env) headerWith(req x402.Requirements, r x402.Receipt) string {
	h, err := x402.Encode(x402.PaymentPayload{X402Version: x402.Version, Accepted: req, Payload: r})
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

func (e *env) pay(header string) *httptest.ResponseRecorder {
	return e.payFrom(header, "192.0.2.1:1234")
}

func (e *env) payFrom(header, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://api.example.com/weather?city=lima", nil)
	req.RemoteAddr = remote
	if header != "" {
		req.Header.Set(x402.HeaderSignature, header)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func reason(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var pr x402.PaymentRequired
	if err := x402.Decode(rec.Header().Get(x402.HeaderRequired), &pr); err != nil {
		t.Fatalf("PAYMENT-REQUIRED: %v (status %d)", err, rec.Code)
	}
	return pr.Error
}

func (e *env) expect(rec *httptest.ResponseRecorder, status int, why string) {
	e.t.Helper()
	if rec.Code != status {
		e.t.Fatalf("status %d, want %d (body %s)", rec.Code, status, rec.Body.String())
	}
	if why != "" {
		if got := reason(e.t, rec); got != why {
			e.t.Fatalf("reason %q, want %q", got, why)
		}
	}
}

func (e *env) confirmed(id uint64) int64 {
	cum, _, err := e.store.Confirmed(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return cum
}

func TestUnpaidRequestGets402WithThePrice(t *testing.T) {
	e := newEnv(t)
	rec := e.pay("")
	e.expect(rec, http.StatusPaymentRequired, "")
	var pr x402.PaymentRequired
	if err := x402.Decode(rec.Header().Get(x402.HeaderRequired), &pr); err != nil {
		t.Fatal(err)
	}
	if pr.X402Version != 2 || len(pr.Accepts) != 1 || pr.Accepts[0] != e.requirements() ||
		pr.Resource.URL != "http://api.example.com/weather?city=lima" {
		t.Fatalf("402 offers %+v", pr)
	}
	if e.calls.Load() != 0 || e.chain.reads.Load() != 0 {
		t.Fatal("an unpaid request reached the API or the chain")
	}
}

func TestPrecheckAnswersWithoutAskingForPayment(t *testing.T) {
	e := newEnv(t)
	e.h = e.p.Protect(price, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { e.calls.Add(1) }),
		WithPrecheck(func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Get("city") == "lima" {
				http.Error(w, "unknown city", http.StatusNotFound)
				return false
			}
			return true
		}))
	for _, h := range []string{"", e.header(testChain, testRealm, 1, 100)} {
		rec := e.pay(h)
		if rec.Code != http.StatusNotFound || rec.Header().Get(x402.HeaderRequired) != "" {
			t.Fatalf("precheck answer: %d %v", rec.Code, rec.Header())
		}
	}
	if e.calls.Load() != 0 || e.chain.reads.Load() != 0 {
		t.Fatal("a precheck refusal reached the API or the chain")
	}
	if _, _, err := e.store.Confirmed(context.Background(), 1); !errors.Is(err, ErrNoChannel) {
		t.Fatalf("a precheck refusal touched the store: %v", err)
	}
}

// P1, P4: the API runs only with a valid receipt already stored, and a
// served call confirms it.
func TestPaidRequestStoresTheReceiptBeforeTheAPI(t *testing.T) {
	e := newEnv(t)
	e.h = e.p.Protect(price, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var pending int64
		err := e.store.db.QueryRow(`SELECT pending FROM channels WHERE id = 1`).Scan(&pending)
		if err != nil || pending != 100 {
			t.Errorf("API called without the receipt stored: %v %d", err, pending)
		}
		_, _ = w.Write([]byte("ok"))
	}))
	rec := e.pay(e.header(testChain, testRealm, 1, 100))
	e.expect(rec, http.StatusOK, "")
	var sr x402.SettlementResponse
	if err := x402.Decode(rec.Header().Get(x402.HeaderResponse), &sr); err != nil {
		t.Fatal(err)
	}
	if !sr.Success || sr.Transaction != "" || sr.Network != "gno:dev" || sr.Amount != "100" || sr.Payer != addr(t, 9) {
		t.Fatalf("PAYMENT-RESPONSE %+v", sr)
	}
	if e.confirmed(1) != 100 {
		t.Fatal("served receipt not confirmed")
	}
}

func TestAPIThatWritesNothingStillConfirms(t *testing.T) {
	e := newEnv(t)
	e.h = e.p.Protect(price, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	rec := e.pay(e.header(testChain, testRealm, 1, 100))
	if rec.Code != http.StatusOK || rec.Header().Get(x402.HeaderResponse) == "" || e.confirmed(1) != 100 {
		t.Fatalf("status %d, confirmed %d", rec.Code, e.confirmed(1))
	}
}

// P3: a total must add at least the price; the same receipt never pays twice.
func TestReceiptMustAddThePrice(t *testing.T) {
	e := newEnv(t)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusPaymentRequired, x402.ReasonTotalTooLow)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 199)), http.StatusPaymentRequired, x402.ReasonTotalTooLow)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 200)), http.StatusOK, "")
	// paying more than the price is the agent's choice
	e.expect(e.pay(e.header(testChain, testRealm, 1, 450)), http.StatusOK, "")
	if e.calls.Load() != 3 || e.confirmed(1) != 450 {
		t.Fatalf("calls %d, confirmed %d", e.calls.Load(), e.confirmed(1))
	}
}

// "If the API fails, the agent does not pay": a status of 400 or more, or a
// panic, drops the receipt and the agent may send the same total again.
func TestFailedCallIsNotCharged(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusNotFound, http.StatusBadRequest} {
		e := newEnv(t)
		e.status = status
		rec := e.pay(e.header(testChain, testRealm, 1, 100))
		if rec.Code != status || rec.Header().Get(x402.HeaderResponse) != "" {
			t.Fatalf("status %d: got %d with payment header %q", status, rec.Code, rec.Header().Get(x402.HeaderResponse))
		}
		if e.confirmed(1) != 0 {
			t.Fatalf("status %d was charged", status)
		}
		e.status = http.StatusOK
		e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
		if e.confirmed(1) != 100 {
			t.Fatal("retry with the same total not served")
		}
	}
	// 3xx is a served answer
	e := newEnv(t)
	e.status = http.StatusNotModified
	e.pay(e.header(testChain, testRealm, 1, 100))
	if e.confirmed(1) != 100 {
		t.Fatal("304 not charged")
	}
}

func TestPanickingAPIIsNotCharged(t *testing.T) {
	e := newEnv(t)
	e.h = e.p.Protect(price, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic swallowed")
			}
		}()
		e.pay(e.header(testChain, testRealm, 1, 100))
	}()
	e.p = e.provider(Config{})
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
}

// P2: receipts for another network, realm, channel or receivers, or a
// channel about to end, are refused.
func TestReceiptForAnythingElseIsRefused(t *testing.T) {
	e := newEnv(t)
	pub := e.key.Public().(ed25519.PublicKey)
	e.chain.set(e.channelWith(2, pub, addr(t, 2)+":10000", 1000))

	e.expect(e.pay(e.header("gnoland-1", testRealm, 1, 100)), http.StatusPaymentRequired, x402.ReasonInvalidSignature)
	e.expect(e.pay(e.header(testChain, "gno.land/r/other/chit/v1", 1, 100)), http.StatusPaymentRequired, x402.ReasonInvalidSignature)

	// a receipt signed for channel 3 sent as channel 1
	sig, _ := receipt.Sign(e.key, testChain, testRealm, 3, 100)
	h := e.headerWith(e.requirements(), x402.Receipt{ChannelID: "1", Cumulative: "100", Signature: base64.StdEncoding.EncodeToString(sig)})
	e.expect(e.pay(h), http.StatusPaymentRequired, x402.ReasonInvalidSignature)

	e.expect(e.pay(e.header(testChain, testRealm, 2, 100)), http.StatusPaymentRequired, x402.ReasonWrongReceivers)
	e.expect(e.pay(e.header(testChain, testRealm, 404, 100)), http.StatusPaymentRequired, x402.ReasonUnknownChannel)

	other := e.requirements()
	other.Amount = "1"
	h = e.headerWith(other, x402.Receipt{ChannelID: "1", Cumulative: "100", Signature: base64.StdEncoding.EncodeToString(make([]byte, 64))})
	e.expect(e.pay(h), http.StatusPaymentRequired, x402.ReasonInvalidRequirements)

	if e.calls.Load() != 0 {
		t.Fatal("API called")
	}
}

func TestChannelNearItsEndIsRefused(t *testing.T) {
	e := newEnv(t)
	end := t0.Add(24 * time.Hour)
	*e.now = end.Add(-10*time.Minute - time.Second)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	*e.now = end.Add(-10 * time.Minute)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 200)), http.StatusPaymentRequired, x402.ReasonChannelEnded)

	// a close seen on the next read ends the channel at once
	e2 := newEnv(t)
	ch, _ := e2.chain.GetChannel(1)
	ch.ClosedAt = t0.Unix()
	ch.Deadline = receipt.Deadline(ch.ExpiresAt, ch.ClosedAt)
	e2.chain.set(ch)
	e2.expect(e2.pay(e2.header(testChain, testRealm, 1, 100)), http.StatusPaymentRequired, x402.ReasonChannelEnded)
}

func TestCapacityBound(t *testing.T) {
	e := newEnv(t)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 1001)), http.StatusPaymentRequired, x402.ReasonInsufficientFunds)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 1000)), http.StatusOK, "")
}

func TestMalformedPaymentGets400(t *testing.T) {
	e := newEnv(t)
	good := base64.StdEncoding.EncodeToString(make([]byte, 64))
	cases := map[string]string{
		"not base64":       "%%%",
		"unknown field":    base64.StdEncoding.EncodeToString([]byte(`{"x402Version":2,"owner":"g1"}`)),
		"channel 01":       e.headerWith(e.requirements(), x402.Receipt{ChannelID: "01", Cumulative: "100", Signature: good}),
		"channel 0":        e.headerWith(e.requirements(), x402.Receipt{ChannelID: "0", Cumulative: "100", Signature: good}),
		"negative total":   e.headerWith(e.requirements(), x402.Receipt{ChannelID: "1", Cumulative: "-100", Signature: good}),
		"total over int64": e.headerWith(e.requirements(), x402.Receipt{ChannelID: "1", Cumulative: "9223372036854775808", Signature: good}),
		"short signature":  e.headerWith(e.requirements(), x402.Receipt{ChannelID: "1", Cumulative: "100", Signature: base64.StdEncoding.EncodeToString(make([]byte, 63))}),
	}
	for name, h := range cases {
		rec := e.pay(h)
		if rec.Code != http.StatusBadRequest || reason(t, rec) != x402.ReasonInvalidPayload {
			t.Errorf("%s: %d %s", name, rec.Code, reason(t, rec))
		}
	}
	v1, _ := x402.Encode(x402.PaymentPayload{X402Version: 1})
	e.expect(e.pay(v1), http.StatusBadRequest, x402.ReasonInvalidVersion)
	if e.calls.Load() != 0 || e.chain.reads.Load() != 0 {
		t.Fatal("malformed payment reached the API or the chain")
	}
}

// Two requests at once on one channel: one is served, the other is told to
// retry, and the receipt is counted once.
func TestConcurrentRequestsOnOneChannel(t *testing.T) {
	e := newEnv(t)
	entered, release := make(chan struct{}), make(chan struct{})
	e.h = e.p.Protect(price, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		e.calls.Add(1)
		close(entered)
		<-release
		_, _ = w.Write([]byte("ok"))
	}))
	h := e.header(testChain, testRealm, 1, 100)
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- e.pay(h) }()
	<-entered
	e.expect(e.pay(h), http.StatusConflict, x402.ReasonChannelBusy)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 200)), http.StatusConflict, x402.ReasonChannelBusy)
	close(release)
	e.expect(<-done, http.StatusOK, "")
	if e.calls.Load() != 1 || e.confirmed(1) != 100 {
		t.Fatalf("calls %d, confirmed %d", e.calls.Load(), e.confirmed(1))
	}
}

// A restart drops pending receipts (nothing says they were served) and keeps
// confirmed ones.
func TestRestartKeepsConfirmedAndDropsPending(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chit.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ch := chain.Channel{ID: 1, Owner: "g1x", PubKey: make([]byte, 32), Splits: "x", Capacity: 1000, ExpiresAt: 10, Deadline: 20}
	if err := s.SaveChannel(ctx, ch, t0); err != nil {
		t.Fatal(err)
	}
	tok, _ := s.Reserve(ctx, 1, 100, []byte("sig100"), price)
	if ok, err := s.Confirm(ctx, 1, "another reservation"); ok || err != nil {
		t.Fatal("confirmed with a token that is not the reservation's", ok, err)
	}
	if ok, err := s.Confirm(ctx, 1, tok); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := s.Reserve(ctx, 1, 200, []byte("sig200"), price); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	s, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	cum, sig, err := s.Confirmed(ctx, 1)
	if err != nil || cum != 100 || string(sig) != "sig100" {
		t.Fatalf("confirmed after restart: %d %q %v", cum, sig, err)
	}
	if _, err := s.Reserve(ctx, 1, 200, []byte("sig200"), price); err != nil {
		t.Fatalf("pending survived the restart: %v", err)
	}
}

func TestChainReadsAreCachedAndCapped(t *testing.T) {
	e := newEnv(t)
	e.pay(e.header(testChain, testRealm, 1, 100))
	e.pay(e.header(testChain, testRealm, 1, 200))
	if e.chain.reads.Load() != 1 {
		t.Fatalf("fresh channel read %d times", e.chain.reads.Load())
	}
	// an unknown channel is read again each time (a channel may open at any
	// moment); the per-client cap below bounds those reads

	// per IP: 10 reads a minute, the 11th is refused
	e = newEnv(t)
	for i := range 10 {
		e.expect(e.payFrom(e.header(testChain, testRealm, uint64(100+i), 100), "192.0.2.7:1"), http.StatusPaymentRequired, x402.ReasonUnknownChannel)
	}
	e.expect(e.payFrom(e.header(testChain, testRealm, 200, 100), "192.0.2.7:1"), http.StatusTooManyRequests, x402.ReasonTooManyChannelReads)
	e.expect(e.payFrom(e.header(testChain, testRealm, 1, 100), "192.0.2.8:1"), http.StatusOK, "")
	*e.now = e.now.Add(time.Minute)
	e.expect(e.payFrom(e.header(testChain, testRealm, 201, 100), "192.0.2.7:1"), http.StatusPaymentRequired, x402.ReasonUnknownChannel)

	// global: 60 a minute across IPs
	e = newEnv(t)
	for i := range 60 {
		e.payFrom(e.header(testChain, testRealm, uint64(100+i), 100), "198.51.100."+strconv.Itoa(i)+":1")
	}
	e.expect(e.payFrom(e.header(testChain, testRealm, 1, 100), "203.0.113.1:1"), http.StatusTooManyRequests, x402.ReasonTooManyChannelReads)
}

func TestRPCDown(t *testing.T) {
	e := newEnv(t)
	e.chain.down = true
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusServiceUnavailable, x402.ReasonChainUnavailable)

	e.chain.down = false
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	e.chain.down = true
	*e.now = e.now.Add(14 * time.Minute)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 200)), http.StatusOK, "")
	*e.now = e.now.Add(time.Minute)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 300)), http.StatusServiceUnavailable, x402.ReasonChainUnavailable)
}

func TestStoreFailureNeverCallsTheAPI(t *testing.T) {
	e := newEnv(t)
	_ = e.store.Close()
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusInternalServerError, x402.ReasonPaymentStoreFailed)
	if e.calls.Load() != 0 {
		t.Fatal("API called without a stored receipt")
	}
}

func TestNewRefusesSplitsTheRealmRefuses(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "chit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	net := chain.Network{ChainID: testChain, Realm: testRealm}
	for _, s := range []string{"", "G1QYQSZQGPQYQSZQGPQYQSZQGPQYQSZQGPGZFNU5X:10000", addr(t, 1) + ":9999"} {
		if _, err := New(Config{Network: net, Splits: s}, store, &fakeChain{}); err == nil {
			t.Errorf("splits %q accepted", s)
		}
	}
}

func TestSettle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	e.expect(e.pay(e.header(testChain, testRealm, 1, 300)), http.StatusOK, "")

	res := e.p.Settle(ctx, e.chain, 1)
	if res.Err != nil || res.Amount != 300 || res.Tx != "tx300" || len(e.chain.settles) != 1 {
		t.Fatalf("settle: %+v", res)
	}
	if !receiptSigned(e, e.chain.settles[0]) {
		t.Fatal("settled with a receipt the agent did not sign")
	}
	// P5: a retry after it landed sends nothing
	res = e.p.Settle(ctx, e.chain, 1)
	if res.Err != nil || res.Amount != 0 || len(e.chain.settles) != 1 {
		t.Fatalf("second settle: %+v", res)
	}
	// a failed call between settles is never settled
	e.status = http.StatusInternalServerError
	e.pay(e.header(testChain, testRealm, 1, 400))
	if res = e.p.Settle(ctx, e.chain, 1); res.Amount != 0 || len(e.chain.settles) != 1 {
		t.Fatalf("failed call settled: %+v", res)
	}
}

func receiptSigned(e *env, c settleCall) bool {
	pub := e.key.Public().(ed25519.PublicKey)
	return receipt.Verify(pub, testChain, testRealm, c.id, c.cum, c.sig) == nil
}

func TestSettleRefusesPastDeadlineAndReclaimed(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	ch, _ := e.chain.GetChannel(1)
	*e.now = time.Unix(ch.Deadline, 0)
	if res := e.p.Settle(ctx, e.chain, 1); !errors.Is(res.Err, ErrPastDeadline) || len(e.chain.settles) != 0 {
		t.Fatalf("past deadline: %+v", res)
	}
	delete(e.chain.channels, 1)
	if res := e.p.Settle(ctx, e.chain, 1); !errors.Is(res.Err, ErrChannelGone) {
		t.Fatalf("reclaimed: %+v", res)
	}
}

// One failing channel does not stop the others.
func TestSettleAllContinuesPastAFailure(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	pub := e.key.Public().(ed25519.PublicKey)
	e.chain.set(e.channelWith(2, pub, e.splits, 1000))
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	e.expect(e.pay(e.header(testChain, testRealm, 2, 200)), http.StatusOK, "")
	e.chain.settleFn = func(id uint64, _ int64) error {
		if id == 1 {
			return errors.New("timeout")
		}
		return nil
	}
	res, err := e.p.SettleAll(ctx, e.chain)
	if err != nil || len(res) != 2 {
		t.Fatalf("%v %+v", err, res)
	}
	var failed, settled int
	for _, r := range res {
		if r.Err != nil {
			failed++
		} else if r.Amount == 200 {
			settled++
		}
	}
	if failed != 1 || settled != 1 {
		t.Fatalf("%+v", res)
	}
}
