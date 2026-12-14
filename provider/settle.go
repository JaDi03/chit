package provider

import (
	"context"
	"errors"
	"time"

	"github.com/JaDi03/chit/chain"
)

// ChainSettler reads channels and submits settlements; *chain.Client is one.
type ChainSettler interface {
	ChainReader
	Settle(id uint64, cumulative int64, sig []byte) (string, error)
}

// SettleResult says what Settle did for one channel.
type SettleResult struct {
	ChannelID uint64
	// Amount is what this settlement adds; 0 when nothing was owed.
	Amount int64
	// Tx is the transaction hash; empty when nothing was sent.
	Tx  string
	Err error
}

var (
	// ErrPastDeadline means the channel can no longer be settled.
	ErrPastDeadline = errors.New("provider: channel is past its settle deadline")
	// ErrChannelGone means the realm no longer has the channel: it was
	// reclaimed.
	ErrChannelGone = errors.New("provider: channel was reclaimed")
)

// Settle collects the latest confirmed receipt of channel id. It reads the
// channel from the chain first, so a settlement that already landed (a retry
// after a timeout, or the owner's close) is never sent twice.
func (p *Provider) Settle(ctx context.Context, s ChainSettler, id uint64) SettleResult {
	res := SettleResult{ChannelID: id}
	cum, sig, err := p.store.Confirmed(ctx, id)
	if err != nil {
		res.Err = err
		return res
	}
	ch, err := s.GetChannel(id)
	if errors.Is(err, chain.ErrNotFound) {
		res.Err = p.gone(ctx, id, ErrChannelGone)
		return res
	}
	if err != nil {
		res.Err = err
		return res
	}
	now := p.cfg.Now()
	if err := p.store.SaveChannel(ctx, ch, now); err != nil {
		res.Err = err
		return res
	}
	if cum <= ch.Settled {
		return res
	}
	if now.Unix() >= ch.Deadline {
		res.Err = p.gone(ctx, id, ErrPastDeadline)
		return res
	}
	tx, err := s.Settle(id, cum, sig)
	if err != nil {
		res.Err = err
		return res
	}
	res.Amount, res.Tx = cum-ch.Settled, tx
	res.Err = p.store.MarkSettled(ctx, id, cum, tx)
	return res
}

// gone marks a channel that can never be settled, so SettleAll stops
// trying it, and returns why.
func (p *Provider) gone(ctx context.Context, id uint64, why error) error {
	if err := p.store.MarkGone(ctx, id); err != nil {
		return errors.Join(why, err)
	}
	return why
}

// warnBefore is how close to its deadline an unsettled channel is logged as
// urgent.
const warnBefore = 2 * time.Hour

// SettleAll settles every channel with confirmed receipts above what was
// settled, soonest deadline first. A failure on one channel does not stop
// the others.
func (p *Provider) SettleAll(ctx context.Context, s ChainSettler) ([]SettleResult, error) {
	chans, err := p.store.Unsettled(ctx)
	if err != nil {
		return nil, err
	}
	now := p.cfg.Now()
	out := make([]SettleResult, 0, len(chans))
	for _, ch := range chans {
		if d := time.Unix(ch.Deadline, 0).Sub(now); d < warnBefore {
			p.cfg.Logger.Warn("chit: channel settle deadline is near", "channel", ch.ID, "left", d.Round(time.Minute))
		}
		res := p.Settle(ctx, s, ch.ID)
		if res.Err != nil {
			p.cfg.Logger.Error("chit: settle failed", "channel", ch.ID, "err", res.Err)
		}
		out = append(out, res)
	}
	return out, nil
}
