package receipt

import (
	"errors"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/btcutil/bech32"
)

const (
	// TotalBPS is the sum every split must reach: 100% in basis points.
	TotalBPS = 10000
	// MaxReceivers caps how many receivers one channel pays.
	MaxReceivers = 4

	addressHRP = "g"
	addressLen = 20
	// maxSplitsLen matches the realm's bound on the splits argument.
	maxSplitsLen = 256
)

// Errors of ParseSplits, worded as in the realm and split.gno.
var (
	// ErrBadSplits means the text is not "g1...:bps,...".
	ErrBadSplits = errors.New("chit: splits must read g1...:bps,g1...:bps")
	// ErrTooManyReceivers means more than MaxReceivers.
	ErrTooManyReceivers = errors.New("chit: more than 4 receivers")
	// ErrInvalidReceiver means a receiver is not a 20-byte "g" address.
	ErrInvalidReceiver = errors.New("chit: invalid receiver address")
	// ErrNonCanonical means a receiver is not written in lowercase bech32.
	ErrNonCanonical = errors.New("chit: receiver address is not in canonical form")
	// ErrDuplicateReceiver means a receiver appears twice.
	ErrDuplicateReceiver = errors.New("chit: receiver listed twice")
	// ErrZeroShare means a receiver has a share of 0.
	ErrZeroShare = errors.New("chit: receiver share is zero")
	// ErrSharesNotTotal means the shares do not add up to TotalBPS.
	ErrSharesNotTotal = errors.New("chit: shares must add up to 10000 bps")
)

// Split is one receiver's share of every settlement, in basis points.
type Split struct {
	Receiver string
	BPS      uint32
}

// ParseSplits reads "g1...:6000,g1...:4000" with the realm's rules: at most 4
// distinct receivers in canonical bech32, non-zero shares adding up to 10000.
func ParseSplits(s string) ([]Split, error) {
	if s == "" || len(s) > maxSplitsLen {
		return nil, ErrBadSplits
	}
	parts := strings.Split(s, ",")
	if len(parts) > MaxReceivers {
		return nil, ErrTooManyReceivers
	}
	splits := make([]Split, 0, len(parts))
	var total uint32
	for i, p := range parts {
		addr, bps, ok := strings.Cut(p, ":")
		if !ok {
			return nil, ErrBadSplits
		}
		n, err := strconv.ParseUint(bps, 10, 32)
		if err != nil {
			return nil, ErrBadSplits
		}
		if err := checkAddress(addr); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, ErrZeroShare
		}
		if n > TotalBPS {
			return nil, ErrSharesNotTotal
		}
		for j := 0; j < i; j++ {
			if splits[j].Receiver == addr {
				return nil, ErrDuplicateReceiver
			}
		}
		total += uint32(n)
		splits = append(splits, Split{Receiver: addr, BPS: uint32(n)})
	}
	if total != TotalBPS {
		return nil, ErrSharesNotTotal
	}
	return splits, nil
}

// FormatSplits writes splits in the form ParseSplits reads and the realm's
// GetChannel returns.
func FormatSplits(splits []Split) string {
	var b strings.Builder
	for i, s := range splits {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(s.Receiver)
		b.WriteString(":")
		b.WriteString(strconv.FormatUint(uint64(s.BPS), 10))
	}
	return b.String()
}

// checkAddress accepts only a 20-byte "g" address written the one way the
// chain writes it: uppercase and bech32m spellings of the same account fail.
func checkAddress(addr string) error {
	hrp, data, err := bech32.DecodeToBase256(addr)
	if err != nil || hrp != addressHRP || len(data) != addressLen {
		return ErrInvalidReceiver
	}
	again, err := bech32.EncodeFromBase256(hrp, data)
	if err != nil || again != addr {
		return ErrNonCanonical
	}
	return nil
}
