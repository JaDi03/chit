package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/receipt"
)

// Owner does what the owner may ask of the agent's channels: close one, and
// return the unspent deposits once they can no longer be settled. The chit
// command uses it while the agent runs.
type Owner struct {
	Network chain.Network
	Store   *Store
	Chain   Chain
	Logger  *slog.Logger
	Now     func() time.Time
}

func (o *Owner) now() time.Time {
	if o.Now == nil {
		return time.Now()
	}
	return o.Now()
}

func (o *Owner) logger() *slog.Logger {
	if o.Logger == nil {
		return slog.Default()
	}
	return o.Logger
}

// ErrNotClosable means the channel is not one the agent can still close.
var ErrNotClosable = errors.New("agent: channel is not open")

// ErrReclaimWait means the chain refused this channel's last Reclaim less
// than 24 hours ago; it is not sent again before then.
var ErrReclaimWait = errors.New("agent: the last reclaim of this channel failed on chain")

// CloseChannel stops the agent signing on channel id, then sends Close with
// the latest receipt its API served, so the provider is paid for every call
// it answered and for nothing more.
func (o *Owner) CloseChannel(ctx context.Context, id uint64) (string, error) {
	row, err := o.Store.ByChannel(ctx, o.Network.ChainID, o.Network.Realm, id)
	if err != nil {
		return "", err
	}
	switch row.State {
	case StateOpen, StateEnded, StateClosing:
	default:
		return "", fmt.Errorf("%w: %s", ErrNotClosable, row.State)
	}
	// a close that cannot be sent must not stop the agent using the channel
	if err := o.gasSet(); err != nil {
		return "", err
	}
	if err := o.Store.setState(ctx, row.Key, StateClosing); err != nil {
		return "", err
	}
	// the agent may have had an answer meanwhile
	if row, err = o.Store.get(ctx, row.Key); err != nil {
		return "", err
	}
	ch, err := o.Chain.GetChannel(id)
	if errors.Is(err, chain.ErrNotFound) {
		if !gone(row, o.now().Unix()) {
			return "", fmt.Errorf("agent: the node does not have channel %d yet; try again: %w", id, err)
		}
		return "", o.Store.setState(ctx, row.Key, StateReclaimed)
	}
	if err != nil {
		return "", err
	}
	if ch.ClosedAt != 0 || o.now().Unix() >= ch.End() {
		// already ended on chain: nothing to close, the reclaim follows
		return "", o.Store.setState(ctx, row.Key, StateClosed)
	}
	total, sig := latest(row, ch)
	tx, err := o.Chain.Close(id, total, sig)
	if err != nil {
		return "", err
	}
	o.logger().Info("chit: channel closed", "channel", id, "paid", total, "tx", tx)
	return tx, o.Store.setState(ctx, row.Key, StateClosed)
}

// ReclaimResult says what ReclaimDue did for one channel.
type ReclaimResult struct {
	ChannelID uint64
	Tx        string
	Err       error
}

// ReclaimDue settles what is left of every channel past its deadline and
// returns the rest to the owner. It first finds the channels whose opening
// had no answer. Run it about once an hour, in the agent's process or with
// chit reclaim. A failure on one channel does not stop the others.
func (o *Owner) ReclaimDue(ctx context.Context) ([]ReclaimResult, error) {
	rows, err := o.Store.Rows(ctx, o.Network.ChainID, o.Network.Realm)
	if err != nil {
		return nil, err
	}
	now := o.now().Unix()
	var out []ReclaimResult
	for _, r := range rows {
		switch r.State {
		case StateOpening:
			// a node that does not answer leaves it for the next run
			_, _ = resolveOpening(ctx, o.Store, o.Chain, r, now)
			continue
		case StateFailed, StateReclaimed:
			continue
		}

		ch, err := o.Chain.GetChannel(r.ChannelID)
		if errors.Is(err, chain.ErrNotFound) && gone(r, now) {
			_ = o.Store.setState(ctx, r.Key, StateReclaimed)
			continue
		}
		if err != nil {
			out = append(out, ReclaimResult{ChannelID: r.ChannelID, Err: err})
			continue
		}
		if r.State == StateOpen && now >= ch.End() {
			// closed from the web, or expired: the agent stops signing on it
			_ = o.Store.setState(ctx, r.Key, StateEnded, StateClosing, StateClosed, StateReclaimed)
		}
		if now < ch.Deadline {
			continue
		}
		if err := o.gasSet(); err != nil {
			out = append(out, ReclaimResult{ChannelID: r.ChannelID, Err: err})
			continue
		}
		if retry := r.ReclaimFailedAt + int64(failedTxHold/time.Second); r.ReclaimFailedAt != 0 && now < retry {
			out = append(out, ReclaimResult{ChannelID: r.ChannelID,
				Err: fmt.Errorf("%w; next try after %s", ErrReclaimWait, time.Unix(retry, 0).UTC().Format(time.RFC3339))})
			continue
		}
		_ = o.Store.setState(ctx, r.Key, StateClosed, StateReclaimed)
		total, sig := latest(r, ch)
		tx, err := o.Chain.Reclaim(r.ChannelID, total, sig)
		res := ReclaimResult{ChannelID: r.ChannelID, Tx: tx, Err: err}
		if err == nil {
			_ = o.Store.setState(ctx, r.Key, StateReclaimed)
			o.logger().Info("chit: channel reclaimed", "channel", r.ChannelID, "paid", total, "tx", tx)
		} else {
			if errors.Is(err, chain.ErrTxFailed) && !errors.Is(err, chain.ErrTxRejected) {
				_ = o.Store.setReclaimFailed(ctx, r.Key, now)
			}
			o.logger().Error("chit: reclaim failed", "channel", r.ChannelID, "err", err)
		}
		out = append(out, res)
	}
	return out, nil
}

// gasSet reports chain.ErrGasNotSet when the network has no gas for Close
// and Reclaim.
func (o *Owner) gasSet() error {
	if o.Network.CloseGasWanted <= 0 || o.Network.CloseGasFee == "" {
		return chain.ErrGasNotSet
	}
	return nil
}

// resolveOpening finds out how an OpenChannel with no answer ended and
// returns the row as it is now. A transaction the chain does not have yet
// leaves it opening: it may still land.
func resolveOpening(ctx context.Context, s *Store, c Chain, r Row, now int64) (Row, error) {
	if r.OpenTx == "" {
		// the hash is stored before the transaction leaves, and signing takes
		// far less than this: an old row with no hash never sent anything
		if now-r.OpenedAt < int64(unsentOpening/time.Second) {
			return r, nil
		}
		return s.failOpening(ctx, r.Key, "")
	}
	id, err := c.OpenedChannel(r.OpenTx)
	switch {
	case err == nil:
		if err := s.setOpened(ctx, r.Key, id); err != nil {
			return r, err
		}
		return s.get(ctx, r.Key)
	case errors.Is(err, chain.ErrTxFailed):
		return s.failOpening(ctx, r.Key, r.OpenTx)
	case errors.Is(err, chain.ErrTxNotFound):
		// from here the realm refuses its expiry, so it can never land
		if now >= r.ExpiresAt-int64((realmMinLife-clockMargin)/time.Second) {
			return s.dropOpening(ctx, r.Key, r.OpenTx)
		}
		return r, nil
	}
	return r, fmt.Errorf("agent: looking up the opening of a channel: %w", err)
}

// gone reports whether the realm can really have dropped r's channel: only
// Reclaim removes one, and never before its earliest deadline, 24 hours
// after it opened. A "not found" sooner comes from a node behind the chain.
func gone(r Row, now int64) bool {
	return now >= receipt.Deadline(r.ExpiresAt, r.OpenedAt)+int64(clockMargin/time.Second)
}

// latest is the receipt Close and Reclaim carry: the highest one the API
// served, or the settled total with no signature when it adds nothing.
func latest(r Row, ch chain.Channel) (int64, []byte) {
	if r.Acked > ch.Settled && len(r.AckedSig) == receipt.SignatureSize {
		return r.Acked, r.AckedSig
	}
	return ch.Settled, make([]byte, receipt.SignatureSize)
}
