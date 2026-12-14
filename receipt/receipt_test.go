package receipt

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil/bech32"
)

// The same vector as gno/p/chit/v1/receipt_test.gno: both sides must agree
// on every byte.
const (
	vecPub        = "3a8d49373b42f4ac80e862c64f5bbdb540f3ed160765f41588d149a0f2be09e3"
	vecMsg        = "434849545f56312f7265636569707400066f6e79782d310017676e6f2e6c616e642f722f64656d6f2f636869742f7631000000000000000700000000000005dc"
	vecSig        = "544135f703357316851b48589da91dbb92a22fff3c2befcd3e18a4e9e95df7b590fc066727cd17a7de78967a53cdaa06a3af76c49e51e8379a09dd4f35bac703"
	vecSigMainnet = "a0272eb0e3637d58998045c3f82d495bb55794b5203c0fbdf3360b9d80d0658dd1d67014c848e43aa5e4ace0893316a9b23176bc31925d56e651aea5dab3560c"
	vecChain      = "onyx-1"
	vecMainnet    = "gnoland-1"
	vecRealm      = "gno.land/r/demo/chit/v1"
	vecCh         = uint64(7)
	vecCum        = int64(1500)
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestEncodeMatchesGnoVector(t *testing.T) {
	msg, err := Encode(vecChain, vecRealm, vecCh, vecCum)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(msg); got != vecMsg {
		t.Fatalf("message differs from the Gno vector:\n got %s\nwant %s", got, vecMsg)
	}
	if err := Verify(mustHex(t, vecPub), vecChain, vecRealm, vecCh, vecCum, mustHex(t, vecSig)); err != nil {
		t.Fatalf("Gno vector signature: %v", err)
	}
}

func TestVerifyRejectsAnyOtherReceipt(t *testing.T) {
	pub, sig := mustHex(t, vecPub), mustHex(t, vecSig)
	cases := []struct {
		name    string
		chainID string
		realm   string
		ch      uint64
		cum     int64
	}{
		{"mainnet instead of testnet", vecMainnet, vecRealm, vecCh, vecCum},
		{"another realm", vecChain, "gno.land/r/someone/chit/v1", vecCh, vecCum},
		{"another channel", vecChain, vecRealm, vecCh + 1, vecCum},
		{"higher total", vecChain, vecRealm, vecCh, vecCum + 1},
		{"lower total", vecChain, vecRealm, vecCh, vecCum - 1},
	}
	for _, c := range cases {
		if err := Verify(pub, c.chainID, c.realm, c.ch, c.cum, sig); !errors.Is(err, ErrInvalidSignature) {
			t.Errorf("%s: got %v, want ErrInvalidSignature", c.name, err)
		}
	}
	mainnetSig := mustHex(t, vecSigMainnet)
	if err := Verify(pub, vecMainnet, vecRealm, vecCh, vecCum, mainnetSig); err != nil {
		t.Fatalf("mainnet vector: %v", err)
	}
	if err := Verify(pub, vecChain, vecRealm, vecCh, vecCum, mainnetSig); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("mainnet receipt on testnet: got %v", err)
	}
}

func TestSignRoundTrip(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := Sign(priv, vecChain, vecRealm, 3, 42)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(pub, vecChain, vecRealm, 3, 42, sig); err != nil {
		t.Fatal(err)
	}
	if _, err := Sign(priv, vecChain, vecRealm, 3, -1); !errors.Is(err, ErrNegativeAmount) {
		t.Fatalf("negative total: got %v", err)
	}
}

func TestVerifyRejectsBadInput(t *testing.T) {
	pub, sig := mustHex(t, vecPub), mustHex(t, vecSig)
	if err := Verify(pub[:31], vecChain, vecRealm, vecCh, vecCum, sig); !errors.Is(err, ErrBadPubKey) {
		t.Errorf("short key: %v", err)
	}
	if err := Verify(pub, vecChain, vecRealm, vecCh, vecCum, sig[:63]); !errors.Is(err, ErrBadSignature) {
		t.Errorf("short sig: %v", err)
	}
	if err := Verify(pub, "", vecRealm, vecCh, vecCum, sig); !errors.Is(err, ErrEmptyChainID) {
		t.Errorf("empty chain: %v", err)
	}
	if err := Verify(pub, vecChain, "", vecCh, vecCum, sig); !errors.Is(err, ErrEmptyRealm) {
		t.Errorf("empty realm: %v", err)
	}
	if _, err := Encode(strings.Repeat("a", 1<<16), vecRealm, 1, 1); !errors.Is(err, ErrFieldTooLong) {
		t.Errorf("long chain: %v", err)
	}
}

// Go's ed25519.Verify accepts small-order keys; every encoding, with and
// without the sign bit, must be refused before verifying.
func TestSmallOrderKeysAreRefused(t *testing.T) {
	for i, enc := range smallOrderEncodings {
		for _, sign := range []byte{0x00, 0x80} {
			k := enc
			k[PubKeySize-1] |= sign
			if err := ValidatePubKey(k[:]); !errors.Is(err, ErrSmallOrderPubKey) {
				t.Errorf("encoding %d sign %x: got %v", i, sign, err)
			}
		}
	}
	// the identity key with an all-zero signature verifies in Go: the check
	// above is what stops it
	id := smallOrderEncodings[1]
	msg, _ := Encode(vecChain, vecRealm, 1, 1)
	if !ed25519.Verify(id[:], msg, make([]byte, 64)) {
		t.Log("Go no longer accepts the identity key; ValidatePubKey still refuses it")
	}
	if err := Verify(id[:], vecChain, vecRealm, 1, 1, make([]byte, 64)); !errors.Is(err, ErrSmallOrderPubKey) {
		t.Fatalf("identity key: got %v", err)
	}
	if err := ValidatePubKey(mustHex(t, vecPub)); err != nil {
		t.Fatalf("real key refused: %v", err)
	}
}

func TestWindow(t *testing.T) {
	if End(100, 0) != 100 || End(100, 50) != 50 || End(100, 150) != 100 {
		t.Fatal("End")
	}
	if Deadline(100, 50) != 50+DisputeWindow {
		t.Fatal("Deadline after close")
	}
	if Deadline(math.MaxInt64-1, 0) != math.MaxInt64 {
		t.Fatal("Deadline must saturate")
	}
	cases := []struct {
		now, end, margin int64
		want             bool
	}{
		{0, 100, 10, true},
		{90, 100, 10, false},
		{89, 100, 10, true},
		{100, 100, 0, false},
		{99, 100, -5, true},
		{math.MinInt64, math.MaxInt64, math.MaxInt64, true},
		{math.MaxInt64, math.MinInt64, 0, false},
	}
	for _, c := range cases {
		if got := Acceptable(c.now, c.end, c.margin); got != c.want {
			t.Errorf("Acceptable(%d, %d, %d) = %v", c.now, c.end, c.margin, got)
		}
	}
}

func testAddr(t *testing.T, b byte) string {
	t.Helper()
	data := make([]byte, addressLen)
	data[0] = b
	a, err := bech32.EncodeFromBase256(addressHRP, data)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestParseSplits(t *testing.T) {
	a, b := testAddr(t, 1), testAddr(t, 2)
	got, err := ParseSplits(a + ":6000," + b + ":4000")
	if err != nil {
		t.Fatal(err)
	}
	if FormatSplits(got) != a+":6000,"+b+":4000" {
		t.Fatalf("round trip: %s", FormatSplits(got))
	}

	conv, _ := bech32.ConvertBits(make([]byte, addressLen), 8, 5, true)
	bech32m, err := bech32.EncodeM(addressHRP, conv)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := bech32.EncodeFromBase256("cosmos", make([]byte, addressLen))

	cases := []struct {
		name string
		in   string
		want error
	}{
		{"empty", "", ErrBadSplits},
		{"no share", a, ErrBadSplits},
		{"negative share", a + ":-1", ErrBadSplits},
		{"uppercase", strings.ToUpper(a) + ":10000", ErrNonCanonical},
		{"bech32m", bech32m + ":10000", ErrNonCanonical},
		{"other prefix", other + ":10000", ErrInvalidReceiver},
		{"zero share", a + ":0," + b + ":10000", ErrZeroShare},
		{"not 100%", a + ":5000," + b + ":4000", ErrSharesNotTotal},
		{"twice", a + ":5000," + a + ":5000", ErrDuplicateReceiver},
		{"five", strings.Repeat(a+":2000,", 4) + a + ":2000", ErrTooManyReceivers},
		{"too long", strings.Repeat("x", maxSplitsLen+1), ErrBadSplits},
	}
	for _, c := range cases {
		if _, err := ParseSplits(c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}

	four := testAddr(t, 1) + ":2500," + testAddr(t, 2) + ":2500," + testAddr(t, 3) + ":2500," + testAddr(t, 4) + ":2500"
	if _, err := ParseSplits(four); err != nil {
		t.Fatalf("four receivers: %v", err)
	}
}
