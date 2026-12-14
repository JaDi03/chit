package provider

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JaDi03/chit/x402"
)

// H64, entry 2: a forged signature on a stored channel is refused with the
// stored key, before any chain read or write, however old the copy is.
func TestForgedReceiptOnStoredChannelNeverReadsTheChain(t *testing.T) {
	e := newEnv(t)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	*e.now = e.now.Add(20 * time.Minute)
	forged := e.headerWith(e.requirements(), x402.Receipt{ChannelID: "1", Cumulative: "200",
		Signature: base64.StdEncoding.EncodeToString(make([]byte, 64))})
	for range 1000 {
		e.expect(e.pay(forged), http.StatusPaymentRequired, x402.ReasonInvalidSignature)
	}
	if n := e.chain.reads.Load(); n != 1 {
		t.Fatalf("forged receipts caused %d chain reads", n-1)
	}
}

// H64, entry 3: with the RPC down, signed calls read the chain at most once
// every 10 seconds per channel.
func TestChainDownIsReadAtMostEveryTenSeconds(t *testing.T) {
	e := newEnv(t)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	*e.now = e.now.Add(6 * time.Minute)
	e.chain.down = true
	for i := range 5 {
		e.expect(e.pay(e.header(testChain, testRealm, 1, int64(200+100*i))), http.StatusOK, "")
	}
	if n := e.chain.reads.Load(); n != 2 {
		t.Fatalf("%d chain reads, want 1 + 1 refresh attempt", n)
	}
	*e.now = e.now.Add(10 * time.Second)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 700)), http.StatusOK, "")
	if n := e.chain.reads.Load(); n != 3 {
		t.Fatalf("%d chain reads after 10 s, want 3", n)
	}
}

// H64, entry 4: a reclaimed channel is read once, then never again, and
// SettleAll leaves it alone.
func TestReclaimedChannelIsReadOnce(t *testing.T) {
	e := newEnv(t)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	delete(e.chain.channels, 1)
	*e.now = e.now.Add(6 * time.Minute)
	for i := range 3 {
		*e.now = e.now.Add(time.Minute)
		e.expect(e.pay(e.header(testChain, testRealm, 1, int64(200+100*i))), http.StatusPaymentRequired, x402.ReasonUnknownChannel)
	}
	if n := e.chain.reads.Load(); n != 2 {
		t.Fatalf("%d chain reads, want 2", n)
	}
	res, err := e.p.SettleAll(context.Background(), e.chain)
	if err != nil || len(res) != 0 || e.chain.reads.Load() != 2 {
		t.Fatalf("SettleAll on a reclaimed channel: %+v %v, reads %d", res, err, e.chain.reads.Load())
	}
}

// H57 with entry 4: a channel past its settle deadline is dropped from
// SettleAll after the first refusal.
func TestPastDeadlineLeavesSettleAll(t *testing.T) {
	e := newEnv(t)
	e.expect(e.pay(e.header(testChain, testRealm, 1, 100)), http.StatusOK, "")
	ch, _ := e.chain.GetChannel(1)
	*e.now = time.Unix(ch.Deadline, 0)
	res, _ := e.p.SettleAll(context.Background(), e.chain)
	if len(res) != 1 || !errors.Is(res[0].Err, ErrPastDeadline) {
		t.Fatalf("first SettleAll: %+v", res)
	}
	if res, _ = e.p.SettleAll(context.Background(), e.chain); len(res) != 0 {
		t.Fatalf("second SettleAll: %+v", res)
	}
}

// H65: the file is held for the Store's whole life, by any path that names
// it, and a cancelled request does not let it go.
func TestStoreFileIsHeldWhateverThePath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chit.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	others := []string{"chit.db", filepath.Join(dir, ".", "chit.db")}
	if upper := strings.ToUpper(path); upper != path && filepath.Separator == '\\' {
		others = append(others, upper)
	}
	for _, p := range others {
		if s2, err := OpenStore(p); !errors.Is(err, ErrStoreInUse) {
			if s2 != nil {
				_ = s2.Close()
			}
			t.Fatalf("second store via %q: %v", p, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.Channel(ctx, 1); !errors.Is(err, ErrNoChannel) {
		t.Fatalf("a cancelled context broke a store read: %v", err)
	}
	if s2, err := OpenStore(path); !errors.Is(err, ErrStoreInUse) {
		if s2 != nil {
			_ = s2.Close()
		}
		t.Fatalf("second store after a cancelled request: %v", err)
	}
}
