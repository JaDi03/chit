// Package agent pays HTTP APIs that charge with Chit: it answers their 402
// with a signed receipt, and opens a channel from the owner's session
// account when it has none with that API.
package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/gnolang/gno/gnovm/pkg/gnolang"
	"github.com/gofrs/flock"

	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/receipt"
	"github.com/JaDi03/chit/x402"
)

// Chain is what the agent needs from the network; *chain.Client is one,
// built with a session signer of the owner.
type Chain interface {
	GetChannel(id uint64) (chain.Channel, error)
	OpenChannel(pubKey []byte, splits string, expiresAt, deposit int64, onSigned func(txHash string) error) (uint64, error)
	OpenedChannel(txHash string) (uint64, error)
	Close(id uint64, cumulative int64, sig []byte) (string, error)
	Reclaim(id uint64, cumulative int64, sig []byte) (string, error)
}

// Config holds the owner's limits. Network, MaxPrice and ChannelDeposit are
// required.
type Config struct {
	Network chain.Network
	// MaxPrice is the most the agent pays for one call, in ugnot.
	MaxPrice int64
	// ChannelDeposit is what each new channel locks from the owner, in ugnot.
	ChannelDeposit int64
	// MaxChannels caps the channels open at once (default 10).
	MaxChannels int
	// ChannelLife is how long a new channel lasts (default 7 days, between
	// 2 hours 10 minutes and 365 days less 10 minutes, so the realm's 2 hour
	// to 365 day rule holds whenever the block lands). Its unspent deposit
	// returns 24 hours after.
	ChannelLife time.Duration
	// HTTPClient sends the requests (default: 60 second timeout). Redirects
	// are never followed: a 3xx is returned to the caller.
	HTTPClient *http.Client
	Logger     *slog.Logger
	Now        func() time.Time
}

const (
	minChannelLife = 2*time.Hour + 10*time.Minute
	maxChannelLife = 365*24*time.Hour - 10*time.Minute
	// a channel is used only while it outlives what the API asks by this much
	lifeSlack = time.Minute
	// how long a busy channel is waited for, at most, per try
	maxRetryAfter = 5 * time.Second
	busyTries     = 3
	// an opening with no transaction hash after this long never left
	unsentOpening = 5 * time.Minute
	// the realm refuses a channel that expires sooner than this after its block
	realmMinLife = 2 * time.Hour
	// how far the local clock and the chain's may disagree
	clockMargin = 10 * time.Minute
	// a transaction that ran and failed still costs its fee: such an opening
	// holds its place in MaxChannels, and such a Reclaim waits, this long
	failedTxHold = 24 * time.Hour
)

var (
	// ErrNoChitOffer means the 402 offers no chit payment on this agent's
	// network and realm.
	ErrNoChitOffer = errors.New("agent: the API offers no chit payment on this network and realm")
	// ErrPriceTooHigh means the API asks more than the call's limit, which
	// is MaxPrice unless PayUpTo set a lower one.
	ErrPriceTooHigh = errors.New("agent: the API asks more than the price limit")
	// ErrTooManyChannels means MaxChannels are open and none pays this API.
	ErrTooManyChannels = errors.New("agent: MaxChannels channels are open")
	// ErrOpenPending means a channel for this API was sent to the chain and
	// its outcome is not known yet; the agent does not open a second one.
	ErrOpenPending = errors.New("agent: a channel for this API is still being opened")
	// ErrInsecureURL means a receipt would travel without TLS.
	ErrInsecureURL = errors.New("agent: paid requests need https (http only to localhost)")
	// ErrBodyNotReplayable means the request body cannot be sent twice.
	ErrBodyNotReplayable = errors.New("agent: the request body must be replayable (set GetBody)")
	// ErrPaymentRefused means the API refused the receipt for a reason the
	// agent cannot fix by itself; Reason says which.
	ErrPaymentRefused = errors.New("agent: the API refused the payment")
	errChannelFull    = errors.New("agent: channel deposit used up")
	// errSkip means the channel cannot take this call and nothing was sent
	errSkip = errors.New("agent: channel cannot take the call")
)

// Agent pays APIs from the channels in its Store. One Agent per agent.db:
// New holds the file for the Agent's life.
type Agent struct {
	cfg   Config
	store *Store
	chain Chain
	http  *http.Client
	lock  *flock.Flock
	// the realm's own address, which it refuses as a receiver
	realmAddr string

	openMu sync.Mutex // one channel opened at a time
	mu     sync.Mutex
	busy   map[int64]*sync.Mutex // one paid request per channel at a time
}

// New returns an agent that pays with the channels of store and opens new
// ones through c. dbPath names store's file; New holds "<dbPath>.lock" so
// that a second Agent on it fails. The chit command may still use the file.
func New(cfg Config, store *Store, c Chain, dbPath string) (*Agent, error) {
	if cfg.Network.ChainID == "" || cfg.Network.Realm == "" {
		return nil, errors.New("agent: network chain ID and realm are required")
	}
	if cfg.MaxPrice <= 0 || cfg.ChannelDeposit < cfg.MaxPrice {
		return nil, errors.New("agent: MaxPrice must be positive and ChannelDeposit at least MaxPrice")
	}
	if cfg.MaxChannels == 0 {
		cfg.MaxChannels = 10
	}
	if cfg.ChannelLife == 0 {
		cfg.ChannelLife = 7 * 24 * time.Hour
	}
	if cfg.MaxChannels < 0 || cfg.ChannelLife < minChannelLife || cfg.ChannelLife > maxChannelLife {
		return nil, errors.New("agent: MaxChannels must be positive and ChannelLife between 2h10m and 365 days less 10m")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	hc := http.Client{Timeout: 60 * time.Second}
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if store == nil || c == nil {
		return nil, errors.New("agent: store and chain are required")
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	lock := flock.New(abs + ".lock")
	held, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, errors.New("agent: another agent uses this agent.db")
	}
	return &Agent{cfg: cfg, store: store, chain: c, http: &hc, lock: lock, busy: map[int64]*sync.Mutex{},
		realmAddr: gnolang.DerivePkgBech32Addr(cfg.Network.Realm).String()}, nil
}

// Close lets agent.db go. It does not close the Store.
func (a *Agent) Close() error { return a.lock.Unlock() }

// RefusedError is an API's refusal of a payment.
type RefusedError struct {
	Status int
	Reason string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("agent: the API refused the payment: %d %s", e.Status, e.Reason)
}

func (e *RefusedError) Unwrap() error { return ErrPaymentRefused }

// Pay sends req and, if the API answers 402 with a chit offer within the
// owner's limits, sends it again with a receipt. It returns the API's last
// answer; the caller closes its body. An answer of 400 or more is not
// charged: its receipt is sent again with the next call to that API.
func (a *Agent) Pay(ctx context.Context, req *http.Request) (*http.Response, error) {
	resp, _, err := a.PayUpTo(ctx, req, a.cfg.MaxPrice)
	return resp, err
}

// Payment says what a call paid. Price is zero when the API did not ask for
// a chit payment.
type Payment struct {
	// Price is what the API asked for this call, in ugnot.
	Price int64
	// Receivers are the API's splits, as g1...:bps pairs.
	Receivers string
	// ChannelID and Total are the channel and the running total of the
	// receipt sent, once one was.
	ChannelID uint64
	Total     int64
}

// ErrAboveMaxPrice means a call's limit is above the owner's MaxPrice.
var ErrAboveMaxPrice = errors.New("agent: the limit for this call is above MaxPrice")

// PayUpTo is Pay with a lower price limit for this one call: the API is paid
// only if it asks limit or less. limit can never exceed MaxPrice.
func (a *Agent) PayUpTo(ctx context.Context, req *http.Request, limit int64) (*http.Response, Payment, error) {
	if limit <= 0 || limit > a.cfg.MaxPrice {
		return nil, Payment{}, ErrAboveMaxPrice
	}
	if err := checkURL(req); err != nil {
		return nil, Payment{}, err
	}
	if req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
		return nil, Payment{}, ErrBodyNotReplayable
	}
	resp, err := a.send(ctx, req, "")
	if err != nil || resp.StatusCode != http.StatusPaymentRequired {
		return resp, Payment{}, err
	}
	header := resp.Header.Get(x402.HeaderRequired)
	drain(resp)
	offer, price, err := a.offer(header, limit)
	if err != nil {
		return nil, Payment{}, err
	}
	pay := Payment{Price: price, Receivers: offer.Extra.Splits}

	// One call adds at most one price to what the API can collect: a receipt
	// already signed may be sent again, and a new one goes on top of a
	// receipt the API already had (see paid). Another channel is tried only
	// while no new receipt went out.
	for range 3 {
		row, err := a.channelFor(ctx, offer, price)
		if err != nil {
			return nil, pay, err
		}
		resp, reason, sent, err := a.paid(ctx, req, row, offer, price)
		if errors.Is(err, errSkip) {
			continue
		}
		pay.ChannelID, pay.Total = row.ChannelID, sent.total
		if err != nil {
			return nil, pay, err
		}
		refused := &RefusedError{Status: http.StatusPaymentRequired, Reason: reason}
		switch reason {
		case "":
			return resp, pay, nil
		case x402.ReasonTotalTooLow:
			if sent.fresh {
				return nil, pay, refused
			}
			// the API refused the receipt sent again as too low: the next one
			// goes on top of it, and closing still pays only what was served
			if err := a.store.consume(ctx, row.Key, sent.total); err != nil {
				return nil, pay, err
			}
		case x402.ReasonChannelEnded, x402.ReasonUnknownChannel, x402.ReasonInsufficientFunds:
			ended, err := a.endedOnChain(ctx, row, offer, sent.total)
			if err != nil {
				return nil, pay, err
			}
			if !ended || sent.fresh {
				return nil, pay, refused
			}
		default:
			return nil, pay, refused
		}
	}
	return nil, pay, &RefusedError{Status: http.StatusPaymentRequired, Reason: "retries exhausted"}
}

// ErrNotChitAPI means the URL answered without asking for a chit payment.
var ErrNotChitAPI = errors.New("agent: the URL did not ask for a chit payment")

// Quote asks url, with a GET and no payment, what it charges. It returns the
// price and receivers of the offer this agent would pay, ErrPriceTooHigh
// (with the price) when it asks more than MaxPrice, or ErrNotChitAPI with
// the status when it answered without a 402.
func (a *Agent) Quote(ctx context.Context, url string) (Payment, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Payment{}, 0, err
	}
	if err := checkURL(req); err != nil {
		return Payment{}, 0, err
	}
	resp, err := a.send(ctx, req, "")
	if err != nil {
		return Payment{}, 0, err
	}
	drain(resp)
	if resp.StatusCode != http.StatusPaymentRequired {
		return Payment{}, resp.StatusCode, ErrNotChitAPI
	}
	offer, price, err := a.offer(resp.Header.Get(x402.HeaderRequired), math.MaxInt64)
	if err != nil {
		return Payment{}, resp.StatusCode, err
	}
	q := Payment{Price: price, Receivers: offer.Extra.Splits}
	if price > a.cfg.MaxPrice {
		return q, resp.StatusCode, ErrPriceTooHigh
	}
	return q, resp.StatusCode, nil
}

// endedOnChain reads row's channel from the realm and, if the realm shows
// it cannot take this API's receipts any more, marks it ended. An API's word
// alone never ends a channel.
func (a *Agent) endedOnChain(ctx context.Context, row Row, offer x402.Requirements, total int64) (bool, error) {
	ch, err := a.chain.GetChannel(row.ChannelID)
	if errors.Is(err, chain.ErrNotFound) {
		if !gone(row, a.cfg.Now().Unix()) {
			// a node behind the opening block: the channel is still there
			return false, nil
		}
		return true, a.store.setState(ctx, row.Key, StateReclaimed)
	}
	if err != nil {
		return false, fmt.Errorf("agent: reading channel %d: %w", row.ChannelID, err)
	}
	minLife, _ := strconv.ParseInt(offer.Extra.MinLifeSeconds, 10, 64)
	until := a.cfg.Now().Add(time.Duration(minLife) * time.Second).Unix()
	if ch.ClosedAt == 0 && ch.End() > until && ch.Capacity >= total {
		return false, nil
	}
	return true, a.store.setState(ctx, row.Key, StateEnded, StateClosing, StateClosed, StateReclaimed)
}

// offer picks the chit offer of a PAYMENT-REQUIRED header that matches this
// agent's network and realm, whatever else the API lists, and refuses a
// price above limit.
func (a *Agent) offer(header string, limit int64) (x402.Requirements, int64, error) {
	var pr x402.PaymentRequired
	if err := x402.Decode(header, &pr); err != nil || pr.X402Version != x402.Version {
		return x402.Requirements{}, 0, ErrNoChitOffer
	}
	network := "gno:" + a.cfg.Network.ChainID
	for _, r := range pr.Accepts {
		if r.Scheme != x402.Scheme || r.Network != network || r.Asset != x402.Asset ||
			r.Extra.Realm != a.cfg.Network.Realm || r.Extra.PaymentFlow != "authorization" {
			continue
		}
		price, err := strconv.ParseInt(r.Amount, 10, 64)
		if err != nil || price <= 0 || strconv.FormatInt(price, 10) != r.Amount {
			continue
		}
		if price > limit {
			return x402.Requirements{}, 0, ErrPriceTooHigh
		}
		parsed, err := receipt.ParseSplits(r.Extra.Splits)
		if err != nil || receipt.FormatSplits(parsed) != r.Extra.Splits || a.paysRealm(parsed) {
			continue
		}
		if life, err := strconv.ParseInt(r.Extra.MinLifeSeconds, 10, 64); err != nil || life < 0 ||
			time.Duration(life)*time.Second+lifeSlack >= a.cfg.ChannelLife {
			continue
		}
		return r, price, nil
	}
	return x402.Requirements{}, 0, ErrNoChitOffer
}

// paysRealm reports whether splits name the realm itself, which the realm
// refuses: opening such a channel would only spend gas.
func (a *Agent) paysRealm(splits []receipt.Split) bool {
	for _, s := range splits {
		if s.Receiver == a.realmAddr {
			return true
		}
	}
	return false
}

// channelFor returns an open channel that pays offer's receivers, has room
// for price and outlives what the API asks; otherwise it opens one. Only
// then does it ask the chain how pending openings ended: a channel sent with
// no known outcome holds its place in MaxChannels until its transaction is
// found, refused, or can no longer land.
func (a *Agent) channelFor(ctx context.Context, offer x402.Requirements, price int64) (Row, error) {
	a.openMu.Lock()
	defer a.openMu.Unlock()
	rows, err := a.store.Rows(ctx, a.cfg.Network.ChainID, a.cfg.Network.Realm)
	if err != nil {
		return Row{}, err
	}
	minLife, _ := strconv.ParseInt(offer.Extra.MinLifeSeconds, 10, 64)
	until := a.cfg.Now().Add(time.Duration(minLife)*time.Second + lifeSlack).Unix()
	usable := func(r Row) bool {
		return r.State == StateOpen && r.Splits == offer.Extra.Splits && r.ExpiresAt > until &&
			max(r.Signed, r.next()+price) <= r.Deposit
	}
	for _, r := range rows {
		if usable(r) {
			return r, nil
		}
	}
	active, failed := 0, 0
	pending := false
	now := a.cfg.Now().Unix()
	for _, r := range rows {
		if r.State == StateFailed && r.OpenTx != "" && now-r.OpenedAt < int64(failedTxHold/time.Second) {
			active++
			failed++
			continue
		}
		if r.State == StateOpening {
			found, err := resolveOpening(ctx, a.store, a.chain, r, a.cfg.Now().Unix())
			if err != nil {
				// the node did not answer: the opening keeps its place
				a.cfg.Logger.Warn("chit: looking up a pending channel opening failed", "err", err)
			} else {
				r = found
			}
		}
		if usable(r) {
			return r, nil
		}
		if r.State != StateOpen && r.State != StateOpening {
			continue
		}
		active++
		if r.State == StateOpening && r.Splits == offer.Extra.Splits {
			pending = true
		}
	}
	if pending {
		return Row{}, ErrOpenPending
	}
	if active >= a.cfg.MaxChannels {
		if failed > 0 {
			return Row{}, fmt.Errorf("%w (%d of them openings that failed on chain in the last 24 hours; check the open gas)",
				ErrTooManyChannels, failed)
		}
		return Row{}, ErrTooManyChannels
	}
	return a.open(ctx, offer.Extra.Splits)
}

// open opens a channel paying splits with a fresh receipt key. The key and
// the transaction hash are in agent.db before the transaction leaves.
func (a *Agent) open(ctx context.Context, splits string) (Row, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Row{}, err
	}
	now := a.cfg.Now()
	r := Row{
		ChainID:   a.cfg.Network.ChainID,
		Realm:     a.cfg.Network.Realm,
		Splits:    splits,
		Seed:      key.Seed(),
		Deposit:   a.cfg.ChannelDeposit,
		ExpiresAt: now.Add(a.cfg.ChannelLife).Unix(),
		OpenedAt:  now.Unix(),
	}
	if r.Key, err = a.store.addOpening(ctx, r); err != nil {
		return Row{}, err
	}
	id, err := a.chain.OpenChannel(pub, splits, r.ExpiresAt, r.Deposit, func(tx string) error {
		return a.store.setOpenTx(ctx, r.Key, tx)
	})
	if err != nil {
		// a transaction that never left, or that the chain refused, opened
		// nothing; any other error leaves it to OpenedChannel to find out
		cur, gerr := a.store.get(ctx, r.Key)
		switch {
		case gerr != nil:
		case errors.Is(err, chain.ErrTxRejected):
			_, _ = a.store.dropOpening(ctx, r.Key, cur.OpenTx)
		case errors.Is(err, chain.ErrTxFailed) || cur.OpenTx == "":
			_, _ = a.store.failOpening(ctx, r.Key, cur.OpenTx)
		}
		return Row{}, fmt.Errorf("agent: opening a channel: %w", err)
	}
	if err := a.store.setOpened(ctx, r.Key, id); err != nil {
		return Row{}, err
	}
	a.cfg.Logger.Info("chit: channel opened", "channel", id, "deposit", r.Deposit, "splits", splits)
	return a.store.get(ctx, r.Key)
}

// sentReceipt is the receipt a paid request carried; fresh means it was
// signed for this call rather than sent again.
type sentReceipt struct {
	total int64
	fresh bool
}

// paid sends req with the next receipt of row and returns the API's answer,
// or the refusal reason of a 402 the agent may act on. It returns errSkip,
// with nothing sent, when row can no longer take the call.
func (a *Agent) paid(ctx context.Context, req *http.Request, row Row, offer x402.Requirements, price int64) (*http.Response, string, sentReceipt, error) {
	m := a.channelMutex(row.Key)
	m.Lock()
	defer m.Unlock()

	signFn := func(seed []byte, total int64) ([]byte, error) {
		return receipt.Sign(ed25519.NewKeyFromSeed(seed), a.cfg.Network.ChainID, a.cfg.Network.Realm, row.ChannelID, total)
	}
	total, sig, fresh, err := a.store.sign(ctx, row.Key, price, signFn)
	if errors.Is(err, errChannelFull) {
		if err := a.store.setState(ctx, row.Key, StateEnded, StateClosing, StateClosed, StateReclaimed); err != nil {
			return nil, "", sentReceipt{}, err
		}
		return nil, "", sentReceipt{}, errSkip
	}
	if errors.Is(err, errNotOpen) {
		return nil, "", sentReceipt{}, errSkip
	}
	if err != nil {
		return nil, "", sentReceipt{}, err
	}
	sent := sentReceipt{total: total, fresh: fresh}
	resp, reason, err := a.exchange(ctx, req, row, offer, total, sig)
	if err != nil || reason != x402.ReasonTotalTooLow || !fresh {
		return resp, reason, sent, err
	}
	// The API refused a new receipt as too low: it holds more than the agent
	// heard back about. It can only be a receipt it already received, so
	// each one it may hold is tried, lowest first, with price on top, on this
	// channel only: one call never adds more than one price.
	bases, err := a.store.maybeHeld(ctx, row.Key, total)
	if err != nil {
		return nil, reason, sent, err
	}
	if err := a.store.markMaybeHeld(ctx, row.Key, total); err != nil {
		return nil, reason, sent, err
	}
	for _, base := range bases {
		total, sig, err := a.store.signOn(ctx, row.Key, base, price, signFn)
		if errors.Is(err, errChannelFull) {
			// the next call opens another channel
			if err := a.store.setState(ctx, row.Key, StateEnded, StateClosing, StateClosed, StateReclaimed); err != nil {
				return nil, reason, sent, err
			}
			return nil, reason, sent, nil
		}
		if errors.Is(err, errNotOpen) {
			return nil, reason, sent, nil
		}
		if err != nil {
			return nil, reason, sent, err
		}
		sent.total = total
		resp, reason, err = a.exchange(ctx, req, row, offer, total, sig)
		if err != nil || reason != x402.ReasonTotalTooLow {
			return resp, reason, sent, err
		}
		if err := a.store.markMaybeHeld(ctx, row.Key, total); err != nil {
			return nil, reason, sent, err
		}
	}
	return nil, reason, sent, nil
}

// exchange sends req paid with the receipt for total and returns the API's
// answer, or the refusal reason of a 402 the agent may act on.
func (a *Agent) exchange(ctx context.Context, req *http.Request, row Row, offer x402.Requirements, total int64, sig []byte) (*http.Response, string, error) {
	header, err := x402.Encode(x402.PaymentPayload{
		X402Version: x402.Version,
		Accepted:    offer,
		Payload: x402.Receipt{
			ChannelID:  strconv.FormatUint(row.ChannelID, 10),
			Cumulative: strconv.FormatInt(total, 10),
			Signature:  base64.StdEncoding.EncodeToString(sig),
		},
	})
	if err != nil {
		return nil, "", err
	}

	for try := 1; ; try++ {
		resp, err := a.send(ctx, req, header)
		if err != nil {
			// unknown outcome: the API may hold the receipt, and the same one
			// goes with the next call
			if merr := a.store.markMaybeHeld(ctx, row.Key, total); merr != nil {
				a.cfg.Logger.Error("chit: recording an unanswered receipt failed", "channel", row.ChannelID, "err", merr)
			}
			return nil, "", err
		}
		if resp.StatusCode == http.StatusConflict && try < busyTries {
			wait := retryAfter(resp)
			drain(resp)
			select {
			case <-ctx.Done():
				return nil, "", ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		if resp.StatusCode < http.StatusBadRequest {
			if err := a.store.ack(ctx, row.Key, total, sig); err != nil {
				a.cfg.Logger.Error("chit: recording a served receipt failed", "channel", row.ChannelID, "err", err)
			}
			return resp, "", nil
		}
		if resp.StatusCode == http.StatusPaymentRequired {
			if reason := refusal(resp); reason != "" {
				drain(resp)
				return nil, reason, nil
			}
		}
		// any other failure is not charged; the caller sees the API's answer
		return resp, "", nil
	}
}

func (a *Agent) channelMutex(key int64) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	m, ok := a.busy[key]
	if !ok {
		m = &sync.Mutex{}
		a.busy[key] = m
	}
	return m
}

// send sends a copy of req, with a PAYMENT-SIGNATURE header when one is
// given.
func (a *Agent) send(ctx context.Context, req *http.Request, payment string) (*http.Response, error) {
	r := req.Clone(ctx)
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		r.Body = body
	}
	r.Header.Del(x402.HeaderSignature)
	if payment != "" {
		r.Header.Set(x402.HeaderSignature, payment)
	}
	return a.http.Do(r) //nolint:gosec // the agent's own caller chooses the URL; paying it is the point
}

// refusal returns the x402 reason of a 402 that refused a receipt.
func refusal(resp *http.Response) string {
	var pr x402.PaymentRequired
	if err := x402.Decode(resp.Header.Get(x402.HeaderRequired), &pr); err != nil {
		return ""
	}
	return pr.Error
}

func retryAfter(resp *http.Response) time.Duration {
	s, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || s < 1 {
		return time.Second
	}
	return min(time.Duration(s)*time.Second, maxRetryAfter)
}

// checkURL allows plain http only to the local machine, where a receipt
// cannot be read on the way.
func checkURL(req *http.Request) error {
	if req.URL == nil {
		return ErrInsecureURL
	}
	switch req.URL.Scheme {
	case "https":
		return nil
	case "http":
		host := req.URL.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return ErrInsecureURL
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}
