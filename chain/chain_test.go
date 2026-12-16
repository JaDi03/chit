package chain

import (
	"errors"
	"strings"
	"testing"
	"time"

	abci "github.com/gnolang/gno/tm2/pkg/bft/abci/types"
	ctypes "github.com/gnolang/gno/tm2/pkg/bft/rpc/core/types"
)

// Answers of vm/qeval_json for GetChannel(1) from a local gnodev (gno v1.8.1):
// before and after opening a 5000 ugnot channel.
const (
	qevalMissing = `{"results":[{"T":{"@type":"/gno.PrimitiveType","value":"4"}},{"T":{"@type":"/gno.RefType","ID":".uverse.address"},"V":{"@type":"/gno.StringValue","value":""}},{"T":{"@type":"/gno.PrimitiveType","value":"16"},"V":{"@type":"/gno.StringValue","value":""}},{"T":{"@type":"/gno.PrimitiveType","value":"16"},"V":{"@type":"/gno.StringValue","value":""}},{"T":{"@type":"/gno.PrimitiveType","value":"1024"}},{"T":{"@type":"/gno.PrimitiveType","value":"1024"}},{"T":{"@type":"/gno.PrimitiveType","value":"1024"}},{"T":{"@type":"/gno.PrimitiveType","value":"1024"}},{"T":{"@type":"/gno.PrimitiveType","value":"1024"}}]}`
	qevalOpen    = `{"results":[{"T":{"@type":"/gno.PrimitiveType","value":"4"},"N":"AQAAAAAAAAA="},{"T":{"@type":"/gno.RefType","ID":".uverse.address"},"V":{"@type":"/gno.StringValue","value":"g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5"}},{"T":{"@type":"/gno.PrimitiveType","value":"16"},"V":{"@type":"/gno.StringValue","value":"Oo1JNztC9KyA6GLGT1u9tUDz7RYHZfQViNFJoPK+CeM="}},{"T":{"@type":"/gno.PrimitiveType","value":"16"},"V":{"@type":"/gno.StringValue","value":"g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5:10000"}},{"T":{"@type":"/gno.PrimitiveType","value":"1024"},"N":"iBMAAAAAAAA="},{"T":{"@type":"/gno.PrimitiveType","value":"1024"}},{"T":{"@type":"/gno.PrimitiveType","value":"1024"},"N":"A+cfawAAAAA="},{"T":{"@type":"/gno.PrimitiveType","value":"1024"}},{"T":{"@type":"/gno.PrimitiveType","value":"1024"},"N":"gzghawAAAAA="}]}`
)

func TestParseGetChannel(t *testing.T) {
	if _, err := parseGetChannel(1, qevalMissing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing channel: %v", err)
	}
	ch, err := parseGetChannel(1, qevalOpen)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Owner != "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5" || ch.Capacity != 5000 || ch.Settled != 0 ||
		ch.ExpiresAt != 1797252867 || ch.ClosedAt != 0 || ch.Deadline != 1797252867+86400 || len(ch.PubKey) != 32 ||
		ch.Splits != "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5:10000" || ch.End() != 1797252867 {
		t.Fatalf("parsed %+v", ch)
	}
}

// An RPC answer is outside input: anything that breaks the channel rules is
// refused, not trusted.
func TestParseGetChannelRefusesBadAnswers(t *testing.T) {
	cases := map[string]string{
		"not json":         "hello",
		"eight results":    strings.Replace(qevalOpen, `,{"T":{"@type":"/gno.PrimitiveType","value":"1024"},"N":"gzghawAAAAA="}]`, `]`, 1),
		"wrong type":       strings.Replace(qevalOpen, `"value":"4"`, `"value":"16"`, 1),
		"small order key":  strings.Replace(qevalOpen, "Oo1JNztC9KyA6GLGT1u9tUDz7RYHZfQViNFJoPK+CeM=", "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", 1),
		"short key":        strings.Replace(qevalOpen, "Oo1JNztC9KyA6GLGT1u9tUDz7RYHZfQViNFJoPK+CeM=", "AAAA", 1),
		"bad splits":       strings.Replace(qevalOpen, ":10000", ":9000", 1),
		"deadline differs": strings.Replace(qevalOpen, "gzghawAAAAA=", "hDghawAAAAA=", 1),
		"settled above capacity": strings.Replace(qevalOpen,
			`{"T":{"@type":"/gno.PrimitiveType","value":"1024"}},{"T":{"@type":"/gno.PrimitiveType","value":"1024"},"N":"A+cf`,
			`{"T":{"@type":"/gno.PrimitiveType","value":"1024"},"N":"iRMAAAAAAAA="},{"T":{"@type":"/gno.PrimitiveType","value":"1024"},"N":"A+cf`, 1),
	}
	for name, in := range cases {
		if in == qevalOpen {
			t.Fatalf("%s: replacement did not apply", name)
		}
		if _, err := parseGetChannel(1, in); !errors.Is(err, ErrBadChannel) {
			t.Errorf("%s: got %v, want ErrBadChannel", name, err)
		}
	}
}

func TestLookupNetwork(t *testing.T) {
	for _, name := range []string{"dev", "onyx-1", "gnoland-1"} {
		n, err := LookupNetwork(name)
		if err != nil || n.ChainID != name || n.RPCURL == "" || n.Realm == "" {
			t.Errorf("%s: %+v %v", name, n, err)
		}
	}
	if _, err := LookupNetwork("mainnet"); err == nil {
		t.Fatal("unknown network accepted")
	}
}

// A refusal before the transaction ran (no fee) is told apart from a failure
// while it ran (fee charged); both still match ErrTxFailed.
func TestTxError(t *testing.T) {
	boom := errors.New("boom")
	failed := abci.ResponseBase{Error: abci.StringError("out of gas")}
	checkErr := txError(&ctypes.ResultBroadcastTxCommit{CheckTx: abci.ResponseCheckTx{ResponseBase: failed}}, boom)
	if !errors.Is(checkErr, ErrTxFailed) || !errors.Is(checkErr, ErrTxRejected) {
		t.Fatalf("check refusal: %v", checkErr)
	}
	deliverErr := txError(&ctypes.ResultBroadcastTxCommit{DeliverTx: abci.ResponseDeliverTx{ResponseBase: failed}}, boom)
	if !errors.Is(deliverErr, ErrTxFailed) || errors.Is(deliverErr, ErrTxRejected) {
		t.Fatalf("deliver failure: %v", deliverErr)
	}
	if err := txError(nil, boom); err != boom { //nolint:errorlint // the very same error, unwrapped
		t.Fatalf("no answer: %v", err)
	}
	if err := txError(&ctypes.ResultBroadcastTxCommit{}, nil); err != nil {
		t.Fatal(err)
	}
}

// onyx-1 and gnoland-1 open, settle and close with their own gas, without flags.
func TestPublicNetworksHaveGas(t *testing.T) {
	for _, name := range []string{"onyx-1", "gnoland-1"} {
		n, err := LookupNetwork(name)
		if err != nil {
			t.Fatal(err)
		}
		if n.OpenGasWanted <= 0 || n.OpenGasFee == "" || n.SettleGasWanted <= 0 || n.SettleGasFee == "" ||
			n.CloseGasWanted <= 0 || n.CloseGasFee == "" {
			t.Fatalf("%s gas not set: %+v", name, n)
		}
	}
}

func TestParseOpenResult(t *testing.T) {
	cases := map[string]uint64{"(7 uint64)": 7, "(7 uint64)\n": 7, "(12345 uint64)": 12345}
	for in, want := range cases {
		if got, err := parseOpenResult([]byte(in)); err != nil || got != want {
			t.Errorf("%q: %d %v", in, got, err)
		}
	}
	for _, in := range []string{"", "(0 uint64)", "(7 int64)", "x(7 uint64)", "(7 uint64) (8 uint64)", "(99999999999999999999 uint64)"} {
		if _, err := parseOpenResult([]byte(in)); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestTxNeedsGasAndSigner(t *testing.T) {
	net, _ := LookupNetwork("gnoland-1")
	net.CloseGasWanted, net.CloseGasFee = 0, ""
	c, err := Dial(net, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Close(1, 0, make([]byte, 64)); !errors.Is(err, ErrGasNotSet) {
		t.Fatalf("close gas unset: %v", err)
	}
	net, _ = LookupNetwork("dev")
	c, _ = Dial(net, nil, time.Second)
	if _, err := c.OpenChannel(make([]byte, 32), "x", 1, 1, nil); err == nil {
		t.Fatal("small-order key accepted")
	}
	if _, err := c.Reclaim(1, 0, make([]byte, 64)); err == nil {
		t.Fatal("no signer accepted")
	}
}
