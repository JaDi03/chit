// Package receipt mirrors the Gno package p/chit/v1 in Go: the bytes an agent
// signs for each paid call, and the checks a provider runs before trusting a
// receipt. A change to the encoding here must match receipt.gno; the shared
// test vector checks both.
//
// The signed message is:
//
//	"CHIT_V1/receipt"
//	u16 big-endian len(chainID) || chainID
//	u16 big-endian len(realm)   || realm
//	u64 big-endian channelID
//	u64 big-endian cumulative (ugnot)
package receipt

import (
	"crypto/ed25519"
	"encoding/binary"
	"errors"
)

// Domain prefixes every receipt message.
const Domain = "CHIT_V1/receipt"

const (
	// PubKeySize is the length of an Ed25519 public key.
	PubKeySize = 32
	// SignatureSize is the length of an Ed25519 signature.
	SignatureSize = 64

	maxFieldLen = 1<<16 - 1
)

// Errors of Encode, Verify and ValidatePubKey, worded as in receipt.gno.
var (
	// ErrEmptyChainID means no chain ID was given.
	ErrEmptyChainID = errors.New("chit: empty chain ID")
	// ErrEmptyRealm means no realm path was given.
	ErrEmptyRealm = errors.New("chit: empty realm path")
	// ErrFieldTooLong means the chain ID or realm does not fit a u16 length.
	ErrFieldTooLong = errors.New("chit: field longer than 65535 bytes")
	// ErrNegativeAmount means a negative total.
	ErrNegativeAmount = errors.New("chit: negative amount")
	// ErrBadPubKey means the key is not 32 bytes.
	ErrBadPubKey = errors.New("chit: public key must be 32 bytes")
	// ErrSmallOrderPubKey means the key identifies no signer.
	ErrSmallOrderPubKey = errors.New("chit: public key has small order")
	// ErrBadSignature means the signature is not 64 bytes.
	ErrBadSignature = errors.New("chit: signature must be 64 bytes")
	// ErrInvalidSignature means the signature does not match the receipt.
	ErrInvalidSignature = errors.New("chit: invalid receipt signature")
)

// Encode returns the exact bytes an agent signs for a receipt.
func Encode(chainID, realm string, channelID uint64, cumulative int64) ([]byte, error) {
	if chainID == "" {
		return nil, ErrEmptyChainID
	}
	if realm == "" {
		return nil, ErrEmptyRealm
	}
	if len(chainID) > maxFieldLen || len(realm) > maxFieldLen {
		return nil, ErrFieldTooLong
	}
	if cumulative < 0 {
		return nil, ErrNegativeAmount
	}

	msg := make([]byte, 0, len(Domain)+2+len(chainID)+2+len(realm)+8+8)
	msg = append(msg, Domain...)
	msg = binary.BigEndian.AppendUint16(msg, uint16(len(chainID))) //nolint:gosec // length checked against maxFieldLen above
	msg = append(msg, chainID...)
	msg = binary.BigEndian.AppendUint16(msg, uint16(len(realm))) //nolint:gosec // length checked against maxFieldLen above
	msg = append(msg, realm...)
	msg = binary.BigEndian.AppendUint64(msg, channelID)
	msg = binary.BigEndian.AppendUint64(msg, uint64(cumulative))
	return msg, nil
}

// Sign returns the channel key's signature over the receipt.
func Sign(key ed25519.PrivateKey, chainID, realm string, channelID uint64, cumulative int64) ([]byte, error) {
	msg, err := Encode(chainID, realm, channelID, cumulative)
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(key, msg), nil
}

// Verify checks that sig is the channel key's signature over the receipt for
// channelID and cumulative, on chainID and settled by realm.
func Verify(pubKey []byte, chainID, realm string, channelID uint64, cumulative int64, sig []byte) error {
	if err := ValidatePubKey(pubKey); err != nil {
		return err
	}
	if len(sig) != SignatureSize {
		return ErrBadSignature
	}
	msg, err := Encode(chainID, realm, channelID, cumulative)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pubKey, msg, sig) {
		return ErrInvalidSignature
	}
	return nil
}
