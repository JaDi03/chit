// Package chain reads Chit channels from the realm and submits settlements,
// through the official Gno client (gno.land/pkg/gnoclient).
package chain

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	"github.com/gnolang/gno/tm2/pkg/amino"
	rpcclient "github.com/gnolang/gno/tm2/pkg/bft/rpc/client"
	ctypes "github.com/gnolang/gno/tm2/pkg/bft/rpc/core/types"
	"github.com/gnolang/gno/tm2/pkg/bft/types"
	"github.com/gnolang/gno/tm2/pkg/std"

	"github.com/JaDi03/chit/receipt"
)

//go:embed networks.json
var networksJSON []byte

// Network is the per-network config: chain ID, RPC endpoint, realm path and
// the gas each kind of transaction may use.
type Network struct {
	ChainID         string `json:"chainId"`
	RPCURL          string `json:"rpcUrl"`
	Realm           string `json:"realm"`
	SettleGasWanted int64  `json:"settleGasWanted"`
	SettleGasFee    string `json:"settleGasFee"`
	OpenGasWanted   int64  `json:"openGasWanted"`
	OpenGasFee      string `json:"openGasFee"`
	// CloseGasWanted and CloseGasFee serve Close and Reclaim.
	CloseGasWanted int64  `json:"closeGasWanted"`
	CloseGasFee    string `json:"closeGasFee"`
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
	// ErrGasNotSet means the network config has no gas for this kind of
	// transaction.
	ErrGasNotSet = errors.New("chain: gas wanted and gas fee are not set for this transaction on this network")
	// ErrTxNotFound means the chain has no transaction with that hash (yet).
	ErrTxNotFound = errors.New("chain: transaction not found")
	// ErrTxFailed means the transaction was included and failed, or was
	// refused (then it also matches ErrTxRejected).
	ErrTxFailed = errors.New("chain: transaction failed")
	// ErrTxRejected means the node refused the transaction before running it
	// (fee below the gas price, balance too low, wrong sequence): it never
	// reached a block and no fee was charged.
	ErrTxRejected = errors.New("chain: transaction rejected before it ran")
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
	return c.receiptCall("Settle", c.net.SettleGasWanted, c.net.SettleGasFee, id, cumulative, sig)
}

// Close ends channel id and pays the receipt for cumulative in the same
// transaction. The signer must be the channel owner or one of its sessions.
func (c *Client) Close(id uint64, cumulative int64, sig []byte) (string, error) {
	return c.receiptCall("Close", c.net.CloseGasWanted, c.net.CloseGasFee, id, cumulative, sig)
}

// Reclaim pays the receipt for cumulative and returns the rest of channel id
// to its owner, once the channel is past its deadline.
func (c *Client) Reclaim(id uint64, cumulative int64, sig []byte) (string, error) {
	return c.receiptCall("Reclaim", c.net.CloseGasWanted, c.net.CloseGasFee, id, cumulative, sig)
}

func (c *Client) receiptCall(fn string, gasWanted int64, gasFee string, id uint64, cumulative int64, sig []byte) (string, error) {
	if len(sig) != receipt.SignatureSize {
		return "", receipt.ErrBadSignature
	}
	hash, _, err := c.call(gasWanted, gasFee, vm.MsgCall{
		PkgPath: c.net.Realm,
		Func:    fn,
		Args: []string{
			strconv.FormatUint(id, 10),
			strconv.FormatInt(cumulative, 10),
			base64.StdEncoding.EncodeToString(sig),
		},
	}, nil)
	return hash, err
}

// OpenChannel opens a channel funded with deposit ugnot for the receipt key
// pubKey, paying splits, until expiresAt, and returns its ID. onSigned gets
// the transaction hash before it is sent, so a caller can find the channel
// with OpenedChannel if the answer never comes.
func (c *Client) OpenChannel(pubKey []byte, splits string, expiresAt, deposit int64, onSigned func(txHash string) error) (uint64, error) {
	if err := receipt.ValidatePubKey(pubKey); err != nil {
		return 0, err
	}
	if deposit <= 0 {
		return 0, errors.New("chain: deposit must be positive")
	}
	_, res, err := c.call(c.net.OpenGasWanted, c.net.OpenGasFee, vm.MsgCall{
		Send:    std.Coins{{Denom: "ugnot", Amount: deposit}},
		PkgPath: c.net.Realm,
		Func:    "OpenChannel",
		Args:    []string{base64.StdEncoding.EncodeToString(pubKey), splits, strconv.FormatInt(expiresAt, 10)},
	}, onSigned)
	if err != nil {
		return 0, err
	}
	return parseOpenResult(res.DeliverTx.Data)
}

// OpenedChannel returns the ID of the channel the OpenChannel transaction
// txHash created. It returns ErrTxNotFound while the chain does not have
// the transaction and ErrTxFailed if it failed.
func (c *Client) OpenedChannel(txHash string) (uint64, error) {
	hash, err := base64.StdEncoding.Strict().DecodeString(txHash)
	if err != nil {
		return 0, err
	}
	res, err := c.gc.RPCClient.Tx(context.Background(), hash)
	if err != nil {
		// the node's NoTxResultForHashError (tm2/pkg/bft/state) reaches the
		// client only as text
		if strings.Contains(err.Error(), "Could not find tx result for hash") {
			return 0, ErrTxNotFound
		}
		return 0, err
	}
	if res.TxResult.IsErr() {
		return 0, fmt.Errorf("%w: %s", ErrTxFailed, res.TxResult.Log)
	}
	return parseOpenResult(res.TxResult.Data)
}

// openResult is how the VM writes OpenChannel's uint64 result.
var openResult = regexp.MustCompile(`^\((\d+) uint64\)\s*$`)

func parseOpenResult(data []byte) (uint64, error) {
	m := openResult.FindSubmatch(data)
	if m == nil {
		return 0, fmt.Errorf("chain: unexpected OpenChannel result %q", data)
	}
	id, err := strconv.ParseUint(string(m[1]), 10, 64)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("chain: unexpected OpenChannel result %q", data)
	}
	return id, nil
}

// call signs msg with the client's signer, calls onSigned with the
// transaction hash, then broadcasts it and waits for its block. A session
// signer calls on behalf of its master account.
func (c *Client) call(gasWanted int64, gasFee string, msg vm.MsgCall, onSigned func(string) error) (string, *ctypes.ResultBroadcastTxCommit, error) {
	if gasWanted <= 0 || gasFee == "" {
		return "", nil, ErrGasNotSet
	}
	if c.gc.Signer == nil {
		return "", nil, errors.New("chain: this client has no signer")
	}
	caller := c.gc.Signer.GetMaster()
	if caller.IsZero() {
		info, err := c.gc.Signer.Info()
		if err != nil {
			return "", nil, err
		}
		caller = info.GetAddress()
	}
	msg.Caller = caller
	tx, err := gnoclient.NewCallTx(gnoclient.BaseTxCfg{GasFee: gasFee, GasWanted: gasWanted}, msg)
	if err != nil {
		return "", nil, err
	}
	signed, err := c.gc.SignTx(*tx, 0, 0)
	if err != nil {
		return "", nil, err
	}
	bz, err := amino.Marshal(signed)
	if err != nil {
		return "", nil, err
	}
	hash := base64.StdEncoding.EncodeToString(types.Tx(bz).Hash())
	if onSigned != nil {
		if err := onSigned(hash); err != nil {
			return "", nil, err
		}
	}
	res, err := c.gc.BroadcastTxCommit(signed)
	return hash, res, txError(res, err)
}

// txError tells a transaction the node refused before running it (no fee
// charged) from one that ran and failed (fee charged), as gnoclient returns
// both with an answer.
func txError(res *ctypes.ResultBroadcastTxCommit, err error) error {
	if err == nil || res == nil {
		return err
	}
	if res.CheckTx.IsErr() {
		return fmt.Errorf("%w: %w: %w", ErrTxFailed, ErrTxRejected, err)
	}
	return fmt.Errorf("%w: %w", ErrTxFailed, err)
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
