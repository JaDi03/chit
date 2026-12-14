// Package chain reads Chit channels from the realm and submits settlements,
// through the official Gno client (gno.land/pkg/gnoclient).
package chain

import (
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	rpcclient "github.com/gnolang/gno/tm2/pkg/bft/rpc/client"

	"github.com/JaDi03/chit/receipt"
)

//go:embed networks.json
var networksJSON []byte

// Network is the per-network config: chain ID, RPC endpoint, realm path and
// the gas a Settle transaction may use.
type Network struct {
	ChainID         string `json:"chainId"`
	RPCURL          string `json:"rpcUrl"`
	Realm           string `json:"realm"`
	SettleGasWanted int64  `json:"settleGasWanted"`
	SettleGasFee    string `json:"settleGasFee"`
}

// LookupNetwork returns the shipped config of a network: "dev" (a local
// gnodev), "onyx-1" or "gnoland-1". Callers may change any field.
func LookupNetwork(name string) (Network, error) {
	var all map[string]Network
	if err := json.Unmarshal(networksJSON, &all); err != nil {
		return Network{}, err
	}
	n, ok := all[name]
	if !ok {
		return Network{}, fmt.Errorf("chain: unknown network %q", name)
	}
	return n, nil
}

// Channel is one channel as the realm's GetChannel returns it.
type Channel struct {
	ID        uint64
	Owner     string
	PubKey    []byte
	Splits    string
	Capacity  int64
	Settled   int64
	ExpiresAt int64
	ClosedAt  int64
	Deadline  int64
}

// End is the moment the channel ends: its close or its expiry.
func (c Channel) End() int64 {
	return receipt.End(c.ExpiresAt, c.ClosedAt)
}

var (
	// ErrNotFound means the realm has no such channel: never opened or
	// already reclaimed.
	ErrNotFound = errors.New("chain: channel not found")
	// ErrBadChannel means the realm answered with data that breaks the
	// channel rules; it is never trusted.
	ErrBadChannel = errors.New("chain: realm returned an invalid channel")
	// ErrGasNotSet means the network config has no gas for Settle.
	ErrGasNotSet = errors.New("chain: settleGasWanted and settleGasFee are not set for this network")
)

// Client talks to one network.
type Client struct {
	net Network
	gc  *gnoclient.Client
}

// Dial connects to net's RPC. signer may be nil for a read-only client;
// Settle needs it. Every RPC request gives up after timeout.
func Dial(net Network, signer gnoclient.Signer, timeout time.Duration) (*Client, error) {
	rpc, err := rpcclient.NewHTTPClient(net.RPCURL, rpcclient.WithRequestTimeout(timeout))
	if err != nil {
		return nil, err
	}
	return &Client{net: net, gc: &gnoclient.Client{Signer: signer, RPCClient: rpc}}, nil
}

// Network returns the client's network config.
func (c *Client) Network() Network { return c.net }

// GetChannel reads channel id from the realm.
func (c *Client) GetChannel(id uint64) (Channel, error) {
	out, _, err := c.gc.QEvalJSON(c.net.Realm, fmt.Sprintf("GetChannel(%d)", id))
	if err != nil {
		return Channel{}, err
	}
	return parseGetChannel(id, out)
}

// Settle submits the receipt for cumulative on channel id and returns the
// transaction hash (base64, as gnokey prints it). On a timeout the caller
// cannot tell whether it landed: read the channel's Settled before retrying.
func (c *Client) Settle(id uint64, cumulative int64, sig []byte) (string, error) {
	if c.net.SettleGasWanted <= 0 || c.net.SettleGasFee == "" {
		return "", ErrGasNotSet
	}
	if len(sig) != receipt.SignatureSize {
		return "", receipt.ErrBadSignature
	}
	info, err := c.gc.Signer.Info()
	if err != nil {
		return "", err
	}
	msg := vm.MsgCall{
		Caller:  info.GetAddress(),
		PkgPath: c.net.Realm,
		Func:    "Settle",
		Args: []string{
			strconv.FormatUint(id, 10),
			strconv.FormatInt(cumulative, 10),
			base64.StdEncoding.EncodeToString(sig),
		},
	}
	res, err := c.gc.Call(gnoclient.BaseTxCfg{
		GasFee:    c.net.SettleGasFee,
		GasWanted: c.net.SettleGasWanted,
	}, msg)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(res.Hash), nil
}

// qevalJSON is the shape of a vm/qeval_json answer: one typed value per
// result. Primitive values come in N (8 bytes, little-endian, base64) and
// are absent when zero; strings and addresses come in V.value.
type qevalJSON struct {
	Results []struct {
		T struct {
			Type  string `json:"@type"`
			Value string `json:"value"`
			ID    string `json:"ID"`
		} `json:"T"`
		N string `json:"N"`
		V *struct {
			Value string `json:"value"`
		} `json:"V"`
	} `json:"results"`
}

// Gno primitive type ids as qeval_json writes them (gnovm PrimitiveType).
const (
	gnoBool   = "4"
	gnoString = "16"
	gnoInt64  = "1024"
)

// parseGetChannel reads the nine results of GetChannel and checks them
// against the channel rules, since an RPC answer is outside input.
func parseGetChannel(id uint64, data string) (Channel, error) {
	var q qevalJSON
	if err := json.Unmarshal([]byte(data), &q); err != nil || len(q.Results) != 9 {
		return Channel{}, ErrBadChannel
	}
	r := q.Results
	want := []string{gnoBool, "", gnoString, gnoString, gnoInt64, gnoInt64, gnoInt64, gnoInt64, gnoInt64}
	for i, w := range want {
		if i == 1 {
			if r[1].T.ID != ".uverse.address" {
				return Channel{}, ErrBadChannel
			}
			continue
		}
		if r[i].T.Value != w {
			return Channel{}, ErrBadChannel
		}
	}
	num := func(i int) (int64, error) {
		if r[i].N == "" {
			return 0, nil
		}
		b, err := base64.StdEncoding.DecodeString(r[i].N)
		if err != nil || len(b) != 8 {
			return 0, ErrBadChannel
		}
		return int64(binary.LittleEndian.Uint64(b)), nil //nolint:gosec // Gno stores int64 as its two's complement bits
	}
	str := func(i int) string {
		if r[i].V == nil {
			return ""
		}
		return r[i].V.Value
	}

	found, err := num(0)
	if err != nil {
		return Channel{}, err
	}
	if found == 0 {
		return Channel{}, ErrNotFound
	}
	ch := Channel{ID: id, Owner: str(1), Splits: str(3)}
	nums := []*int64{&ch.Capacity, &ch.Settled, &ch.ExpiresAt, &ch.ClosedAt, &ch.Deadline}
	for i, p := range nums {
		if *p, err = num(4 + i); err != nil {
			return Channel{}, err
		}
	}
	ch.PubKey, err = base64.StdEncoding.Strict().DecodeString(str(2))
	if err != nil || receipt.ValidatePubKey(ch.PubKey) != nil {
		return Channel{}, ErrBadChannel
	}
	if _, err := receipt.ParseSplits(ch.Splits); err != nil {
		return Channel{}, ErrBadChannel
	}
	if !strings.HasPrefix(ch.Owner, "g1") || ch.Capacity < 0 || ch.Settled < 0 || ch.Settled > ch.Capacity ||
		ch.ExpiresAt <= 0 || ch.ClosedAt < 0 || ch.Deadline != receipt.Deadline(ch.ExpiresAt, ch.ClosedAt) {
		return Channel{}, ErrBadChannel
	}
	return ch, nil
}
