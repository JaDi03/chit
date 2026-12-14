// Package x402 holds the x402 v2 messages Chit exchanges over HTTP and their
// header encoding: base64 of JSON in PAYMENT-REQUIRED, PAYMENT-SIGNATURE and
// PAYMENT-RESPONSE (specs/x402-specification-v2.md, specs/transports-v2/http.md
// in github.com/coinbase/x402). The provider and the agent client share it.
package x402

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
)

// Version is the only protocol version spoken.
const Version = 2

// Header names of the HTTP transport.
const (
	HeaderRequired  = "PAYMENT-REQUIRED"
	HeaderSignature = "PAYMENT-SIGNATURE"
	HeaderResponse  = "PAYMENT-RESPONSE"
)

// Scheme is the payment scheme name; docs/scheme-chit.md defines it.
const Scheme = "chit"

// Asset is the only asset a Chit channel holds.
const Asset = "ugnot"

// MaxHeaderLen bounds a payment header before it is decoded.
const MaxHeaderLen = 4096

// Error reasons. The first group is from the x402 v2 spec; the rest are
// specific to the chit scheme.
const (
	ReasonInvalidPayload      = "invalid_payload"
	ReasonInvalidVersion      = "invalid_x402_version"
	ReasonInvalidRequirements = "invalid_payment_requirements"
	ReasonInvalidScheme       = "invalid_scheme"
	ReasonInvalidNetwork      = "invalid_network"
	ReasonInsufficientFunds   = "insufficient_funds"
	ReasonUnknownChannel      = "unknown_channel"
	ReasonChannelEnded        = "channel_ended"
	ReasonWrongReceivers      = "wrong_receivers"
	ReasonInvalidSignature    = "invalid_signature"
	ReasonTotalTooLow         = "total_too_low"
	ReasonChannelBusy         = "channel_busy"
	ReasonChainUnavailable    = "chain_unavailable"
	ReasonPaymentStoreFailed  = "payment_store_failed"
	ReasonTooManyChannelReads = "too_many_channel_reads"
)

// Resource describes what the payment is for.
type Resource struct {
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// Extra carries the chit scheme's fields of a payment requirement.
type Extra struct {
	// PaymentFlow is "authorization": the receipt counts only once the
	// resource was served with a status below 400 (spec §6.1).
	PaymentFlow string `json:"paymentFlow"`
	// Realm is the realm path that settles the channel; it is signed in
	// every receipt.
	Realm string `json:"realm"`
	// Splits is the exact receivers string the channel must have been
	// opened with ("g1...:bps,...").
	Splits string `json:"splits"`
	// MinLifeSeconds is how long before its end a channel stops being
	// accepted.
	MinLifeSeconds string `json:"minLifeSeconds"`
}

// Requirements is one accepted way to pay (an entry of accepts).
type Requirements struct {
	Scheme            string `json:"scheme"`
	Network           string `json:"network"`
	Amount            string `json:"amount"`
	Asset             string `json:"asset"`
	PayTo             string `json:"payTo"`
	MaxTimeoutSeconds int    `json:"maxTimeoutSeconds"`
	Extra             Extra  `json:"extra"`
}

// PaymentRequired is the PAYMENT-REQUIRED header of a 402 response.
type PaymentRequired struct {
	X402Version int                        `json:"x402Version"`
	Error       string                     `json:"error,omitempty"`
	Resource    Resource                   `json:"resource"`
	Accepts     []Requirements             `json:"accepts"`
	Extensions  map[string]json.RawMessage `json:"extensions,omitempty"`
}

// Receipt is the chit scheme's payload: one signed cumulative total.
type Receipt struct {
	// ChannelID is the realm's channel id, a decimal uint64.
	ChannelID string `json:"channelId"`
	// Cumulative is the total paid on the channel so far, decimal ugnot.
	Cumulative string `json:"cumulative"`
	// Signature is the channel key's Ed25519 signature, standard base64.
	Signature string `json:"signature"`
}

// PaymentPayload is the PAYMENT-SIGNATURE header an agent sends.
type PaymentPayload struct {
	X402Version int                        `json:"x402Version"`
	Resource    *Resource                  `json:"resource,omitempty"`
	Accepted    Requirements               `json:"accepted"`
	Payload     Receipt                    `json:"payload"`
	Extensions  map[string]json.RawMessage `json:"extensions,omitempty"`
}

// SettlementResponse is the PAYMENT-RESPONSE header. Transaction is empty:
// a chit receipt moves no funds on its own; the provider settles later.
type SettlementResponse struct {
	Success     bool   `json:"success"`
	ErrorReason string `json:"errorReason,omitempty"`
	Payer       string `json:"payer,omitempty"`
	Transaction string `json:"transaction"`
	Network     string `json:"network"`
	Amount      string `json:"amount,omitempty"`
}

// Errors of Decode.
var (
	// ErrHeaderTooLong means the header is over MaxHeaderLen.
	ErrHeaderTooLong = errors.New("x402: header longer than 4096 bytes")
	// ErrBadBase64 means the header is not padded standard base64.
	ErrBadBase64 = errors.New("x402: header is not standard base64")
	// ErrBadJSON means the JSON has unknown fields, wrong types or trailing data.
	ErrBadJSON = errors.New("x402: header is not the expected JSON")
)

// Encode returns the header value for v.
func Encode(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// Decode reads a header value into v. It refuses values over MaxHeaderLen,
// loose base64, unknown fields and trailing data.
func Decode(header string, v any) error {
	if len(header) > MaxHeaderLen {
		return ErrHeaderTooLong
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(header)
	if err != nil {
		return ErrBadBase64
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return ErrBadJSON
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ErrBadJSON
	}
	return nil
}

// Network returns the CAIP-2 name of a Gno chain, as gnolang/x402 writes it.
func Network(chainID string) string {
	return "gno:" + chainID
}
