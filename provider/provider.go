// Package provider lets an HTTP API charge per call with Chit receipts. It
// answers unpaid requests with 402 and the price (x402 v2, scheme "chit"),
// checks each signed receipt against the channel on chain, stores it in
// SQLite before calling the API, and counts it only if the API answered
// with a status below 400. Settle and SettleAll collect the confirmed
// receipts on chain.
package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/gnolang/gno/gnovm/pkg/gnolang"

	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/receipt"
	"github.com/JaDi03/chit/x402"
)

// ChainReader reads a channel from the realm.
type ChainReader interface {
	GetChannel(id uint64) (chain.Channel, error)
}

// Config sets what a provider charges for and how it reads the chain.
// Zero durations and limits take the defaults shown.
type Config struct {
	// Network gives the chain ID and the realm path signed in receipts.
	Network chain.Network
	// Splits are the receivers every channel must pay, exactly as the
	// channel was opened ("g1...:bps,..."), in canonical form.
	Splits string
	// Margin stops accepting a channel this long before it ends, so a
	// receipt is never taken too close to the end (default 10 minutes).
	Margin time.Duration
	// Refresh is how old a stored channel may be before it is read again
	// (default 5 minutes, at most 1 hour so a close is seen well within the
	// 24 hours left to settle). When the RPC fails, a stored channel stays
	// usable up to 3 x Refresh old.
	Refresh time.Duration
	// ChainReadsPerIP and ChainReads cap, per minute, the reads of channels
	// this provider has never stored: per client (IPv6 clients by /64) and
	// in total (defaults 10 and 60). Refreshing a stored channel is not
	// capped: it exists on chain, backed by a deposit.
	ChainReadsPerIP int
	ChainReads      int
	// ClientIP returns the client address used for the per-client cap.
	// Default: the host of RemoteAddr. Behind a proxy, return the address it
	// sets.
	ClientIP func(*http.Request) string
	// Logger receives one line per refused or failed payment (default
	// slog.Default()). Signatures are never logged.
	Logger *slog.Logger
	// Now is the clock (default time.Now).
	Now func() time.Time
}

const maxTimeoutSeconds = 60

// Provider checks and stores payments for the routes it protects.
type Provider struct {
	cfg     Config
	store   *Store
	reader  ChainReader
	limiter *limiter
}

// maxRefresh keeps a close visible (3 x Refresh late at most) well before
// the 24 hours a provider has to settle after it.
const maxRefresh = time.Hour

// New returns a provider. It refuses splits that the realm would refuse or
// would store written another way, and a Refresh above 1 hour.
func New(cfg Config, store *Store, reader ChainReader) (*Provider, error) {
	if cfg.Network.ChainID == "" || cfg.Network.Realm == "" {
		return nil, errors.New("provider: network chain ID and realm are required")
	}
	if err := checkSplits(cfg.Splits, cfg.Network.Realm); err != nil {
		return nil, err
	}
	if store == nil || reader == nil {
		return nil, errors.New("provider: store and chain reader are required")
	}
	if cfg.Refresh > maxRefresh {
		return nil, errors.New("provider: Refresh above 1 hour would see a close too late to settle")
	}
	setDefault(&cfg.Margin, 10*time.Minute)
	setDefault(&cfg.Refresh, 5*time.Minute)
	if cfg.ChainReadsPerIP <= 0 {
		cfg.ChainReadsPerIP = 10
	}
	if cfg.ChainReads <= 0 {
		cfg.ChainReads = 60
	}
	if cfg.ClientIP == nil {
		cfg.ClientIP = remoteHost
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Provider{
		cfg:     cfg,
		store:   store,
		reader:  reader,
		limiter: newLimiter(cfg.ChainReadsPerIP, cfg.ChainReads),
	}, nil
}

// checkSplits accepts only splits the realm takes and returns unchanged from
// GetChannel, so a channel opened with them always matches.
func checkSplits(splits, realm string) error {
	parsed, err := receipt.ParseSplits(splits)
	if err != nil {
		return fmt.Errorf("provider: splits: %w", err)
	}
	if receipt.FormatSplits(parsed) != splits {
		return errors.New("provider: splits must be written as g1...:bps with no leading zeros, signs or spaces")
	}
	self := gnolang.DerivePkgBech32Addr(realm).String()
	for _, s := range parsed {
		if s.Receiver == self {
			return errors.New("provider: the realm cannot be a receiver")
		}
	}
	return nil
}

func setDefault(d *time.Duration, v time.Duration) {
	if *d <= 0 {
		*d = v
	}
}

// Route options.
type routeConfig struct {
	precheck    func(http.ResponseWriter, *http.Request) bool
	description string
	mimeType    string
}

// RouteOption changes one protected route.
type RouteOption func(*routeConfig)

// WithPrecheck runs check before asking for or taking any payment. If check
// already knows the request cannot be served (an unknown item, a backend
// down), it writes that answer and returns false: the agent gets it without
// a 402 and pays nothing.
func WithPrecheck(check func(http.ResponseWriter, *http.Request) bool) RouteOption {
	return func(c *routeConfig) { c.precheck = check }
}

// WithDescription sets the resource description shown in the 402.
func WithDescription(text, mimeType string) RouteOption {
	return func(c *routeConfig) { c.description, c.mimeType = text, mimeType }
}

// Protect charges price ugnot for each call to next.
func (p *Provider) Protect(price int64, next http.Handler, opts ...RouteOption) http.Handler {
	if price <= 0 {
		panic("provider: price must be positive")
	}
	var rc routeConfig
	for _, o := range opts {
		o(&rc)
	}
	req := x402.Requirements{
		Scheme:            x402.Scheme,
		Network:           x402.Network(p.cfg.Network.ChainID),
		Amount:            strconv.FormatInt(price, 10),
		Asset:             x402.Asset,
		PayTo:             firstReceiver(p.cfg.Splits),
		MaxTimeoutSeconds: maxTimeoutSeconds,
		Extra: x402.Extra{
			PaymentFlow:    "authorization",
			Realm:          p.cfg.Network.Realm,
			Splits:         p.cfg.Splits,
			MinLifeSeconds: strconv.FormatInt(int64(p.cfg.Margin/time.Second), 10),
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rc.precheck != nil && !rc.precheck(w, r) {
			return
		}
		h := r.Header.Get(x402.HeaderSignature)
		if h == "" {
			p.refuse(w, r, rc, req, http.StatusPaymentRequired, "")
			return
		}
		pay, status, reason := p.accept(r, req, h, price)
		if reason != "" {
			p.refuse(w, r, rc, req, status, reason)
			return
		}
		p.serve(w, r, next, pay, req)
	})
}

// payment is one receipt reserved for one request.
type payment struct {
	channel    chain.Channel
	cumulative int64
	token      string
}

// accept checks a PAYMENT-SIGNATURE header and reserves its receipt. It
// returns the HTTP status and x402 reason when it refuses.
func (p *Provider) accept(r *http.Request, req x402.Requirements, header string, price int64) (payment, int, string) {
	ctx := r.Context()
	var pp x402.PaymentPayload
	if err := x402.Decode(header, &pp); err != nil {
		return payment{}, http.StatusBadRequest, x402.ReasonInvalidPayload
	}
	if pp.X402Version != x402.Version {
		return payment{}, http.StatusBadRequest, x402.ReasonInvalidVersion
	}
	if pp.Accepted != req {
		return payment{}, http.StatusPaymentRequired, x402.ReasonInvalidRequirements
	}
	id, ok1 := parseDecimal(pp.Payload.ChannelID)
	cum, ok2 := parseDecimal(pp.Payload.Cumulative)
	sig, err := base64.StdEncoding.Strict().DecodeString(pp.Payload.Signature)
	if !ok1 || !ok2 || id == 0 || cum > math.MaxInt64 || err != nil || len(sig) != receipt.SignatureSize {
		return payment{}, http.StatusBadRequest, x402.ReasonInvalidPayload
	}

	total := int64(cum)
	log := p.cfg.Logger.With("channel", id, "cumulative", cum)
	signed := func(pubKey []byte) bool {
		err := receipt.Verify(pubKey, p.cfg.Network.ChainID, p.cfg.Network.Realm, id, total, sig)
		if err != nil {
			log.Info("chit: receipt signature refused", "err", err)
		}
		return err == nil
	}
	ch, status, reason := p.channel(ctx, r, id, signed)
	if reason != "" {
		return payment{}, status, reason
	}
	if ch.Splits != p.cfg.Splits {
		log.Info("chit: channel pays other receivers")
		return payment{}, http.StatusPaymentRequired, x402.ReasonWrongReceivers
	}
	if !receipt.Acceptable(p.cfg.Now().Unix(), ch.End(), int64(p.cfg.Margin/time.Second)) {
		return payment{}, http.StatusPaymentRequired, x402.ReasonChannelEnded
	}
	token, err := p.store.Reserve(ctx, id, total, sig, price)
	switch {
	case err == nil:
		return payment{channel: ch, cumulative: total, token: token}, 0, ""
	case errors.Is(err, ErrBusy):
		return payment{}, http.StatusConflict, x402.ReasonChannelBusy
	case errors.Is(err, ErrAboveCapacity):
		return payment{}, http.StatusPaymentRequired, x402.ReasonInsufficientFunds
	case errors.Is(err, ErrTotalTooLow):
		return payment{}, http.StatusPaymentRequired, x402.ReasonTotalTooLow
	default:
		log.Error("chit: storing the receipt failed", "err", err)
		return payment{}, http.StatusInternalServerError, x402.ReasonPaymentStoreFailed
	}
}

// readGap is the least time between two chain reads of one stored channel,
// whatever their result, so no stream of calls turns into a stream of reads.
const readGap = 10 * time.Second

// channel returns the channel the receipt is for, once signed accepts the
// receipt for its key. A stored channel is checked with its stored key
// first (a channel ID never changes key), so only its key holder can make
// the provider read the chain about it, at most once every readGap. A
// channel never stored is read within the per-client and global caps.
func (p *Provider) channel(ctx context.Context, r *http.Request, id uint64, signed func([]byte) bool) (chain.Channel, int, string) {
	now := p.cfg.Now()
	stored, fetched, err := p.store.Channel(ctx, id)
	switch {
	case err == nil:
		if !signed(stored.PubKey) {
			return chain.Channel{}, http.StatusPaymentRequired, x402.ReasonInvalidSignature
		}
		if now.Sub(fetched) < p.cfg.Refresh {
			return stored, 0, ""
		}
		return p.refresh(ctx, stored, fetched, now)
	case errors.Is(err, ErrChannelGone):
		return chain.Channel{}, http.StatusPaymentRequired, x402.ReasonUnknownChannel
	case !errors.Is(err, ErrNoChannel):
		p.cfg.Logger.Error("chit: reading the store failed", "channel", id, "err", err)
		return chain.Channel{}, http.StatusInternalServerError, x402.ReasonPaymentStoreFailed
	}

	if !p.limiter.allow(clientKey(p.cfg.ClientIP(r)), now) {
		return chain.Channel{}, http.StatusTooManyRequests, x402.ReasonTooManyChannelReads
	}
	ch, err := p.reader.GetChannel(id)
	switch {
	case errors.Is(err, chain.ErrNotFound):
		return chain.Channel{}, http.StatusPaymentRequired, x402.ReasonUnknownChannel
	case err != nil:
		p.cfg.Logger.Warn("chit: reading the channel from the chain failed", "channel", id, "err", err)
		return chain.Channel{}, http.StatusServiceUnavailable, x402.ReasonChainUnavailable
	}
	// stored even when this receipt is forged: later ones are then checked
	// against the stored key without reading the chain
	if err := p.store.SaveChannel(ctx, ch, now); err != nil {
		p.cfg.Logger.Error("chit: storing the channel failed", "channel", id, "err", err)
		return chain.Channel{}, http.StatusInternalServerError, x402.ReasonPaymentStoreFailed
	}
	if !signed(ch.PubKey) {
		return chain.Channel{}, http.StatusPaymentRequired, x402.ReasonInvalidSignature
	}
	return ch, 0, ""
}

// refresh reads a stored channel again, if no other read of it happened in
// the last readGap. While the chain cannot be read, the stored copy serves
// up to 3 x Refresh old. A channel the realm no longer has is marked gone.
func (p *Provider) refresh(ctx context.Context, stored chain.Channel, fetched, now time.Time) (chain.Channel, int, string) {
	id := stored.ID
	usable := now.Sub(fetched) < 3*p.cfg.Refresh
	fallback := func() (chain.Channel, int, string) {
		if usable {
			return stored, 0, ""
		}
		return chain.Channel{}, http.StatusServiceUnavailable, x402.ReasonChainUnavailable
	}
	claimed, err := p.store.ClaimRead(ctx, id, now, readGap)
	if err != nil {
		p.cfg.Logger.Error("chit: reading the store failed", "channel", id, "err", err)
		return chain.Channel{}, http.StatusInternalServerError, x402.ReasonPaymentStoreFailed
	}
	if !claimed {
		return fallback()
	}
	ch, err := p.reader.GetChannel(id)
	switch {
	case errors.Is(err, chain.ErrNotFound):
		if err := p.store.MarkGone(ctx, id); err != nil {
			p.cfg.Logger.Error("chit: marking a reclaimed channel failed", "channel", id, "err", err)
		}
		return chain.Channel{}, http.StatusPaymentRequired, x402.ReasonUnknownChannel
	case err != nil:
		p.cfg.Logger.Warn("chit: reading the channel from the chain failed", "channel", id, "err", err)
		return fallback()
	}
	if err := p.store.SaveChannel(ctx, ch, now); err != nil {
		p.cfg.Logger.Error("chit: storing the channel failed", "channel", id, "err", err)
		return chain.Channel{}, http.StatusInternalServerError, x402.ReasonPaymentStoreFailed
	}
	return ch, 0, ""
}

// serve calls the API with the receipt pending, then confirms it if the
// status is below 400 and drops it otherwise, or if the API panics.
func (p *Provider) serve(w http.ResponseWriter, r *http.Request, next http.Handler, pay payment, req x402.Requirements) {
	ctx := context.WithoutCancel(r.Context())
	id := pay.channel.ID
	log := p.cfg.Logger.With("channel", id, "cumulative", pay.cumulative)
	release := func() {
		if err := retry(func() error { return p.store.Release(ctx, id, pay.token) }); err != nil {
			log.Error("chit: dropping the receipt of a failed request failed; the channel stays busy until restart", "err", err)
		}
	}
	rw := &statusWriter{ResponseWriter: w, onHeader: func(status int, hdr http.Header) {
		if status < http.StatusBadRequest {
			resp, _ := x402.Encode(x402.SettlementResponse{
				Success: true,
				Payer:   pay.channel.Owner,
				Network: req.Network,
				Amount:  req.Amount,
			})
			hdr.Set(x402.HeaderResponse, resp)
		}
	}}
	defer func() {
		if v := recover(); v != nil {
			release()
			panic(v)
		}
	}()
	next.ServeHTTP(rw, r)
	if rw.code == 0 {
		// an API that writes nothing still answers 200, with its payment header
		rw.WriteHeader(http.StatusOK)
	}

	if rw.status() >= http.StatusBadRequest {
		release()
		return
	}
	var ok bool
	err := retry(func() error {
		var err error
		ok, err = p.store.Confirm(ctx, id, pay.token)
		return err
	})
	if err != nil || !ok {
		log.Error("chit: confirming a served receipt failed; the channel stays busy until restart", "err", err, "found", ok)
	}
}

// retry runs f up to 3 times, waiting 50 ms then 100 ms between tries.
func retry(f func() error) error {
	var err error
	for i := range 3 {
		if err = f(); err == nil {
			return nil
		}
		if i < 2 {
			time.Sleep(time.Duration(50<<i) * time.Millisecond)
		}
	}
	return err
}

// refuse answers with status and a PAYMENT-REQUIRED header naming reason.
func (p *Provider) refuse(w http.ResponseWriter, r *http.Request, rc routeConfig, req x402.Requirements, status int, reason string) {
	pr := x402.PaymentRequired{
		X402Version: x402.Version,
		Error:       reason,
		Resource:    x402.Resource{URL: resourceURL(r), Description: rc.description, MimeType: rc.mimeType},
		Accepts:     []x402.Requirements{req},
	}
	h, err := x402.Encode(pr)
	if err == nil {
		w.Header().Set(x402.HeaderRequired, h)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusConflict {
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(status)
	body := map[string]string{}
	if reason != "" {
		body["error"] = reason
	}
	_ = json.NewEncoder(w).Encode(body)
}

func resourceURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + r.URL.RequestURI()
}

func firstReceiver(splits string) string {
	s, err := receipt.ParseSplits(splits)
	if err != nil || len(s) == 0 {
		return ""
	}
	return s[0].Receiver
}

// parseDecimal reads an unsigned decimal written the one canonical way: no
// sign, no leading zeros, no spaces.
func parseDecimal(s string) (uint64, bool) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != s {
		return 0, false
	}
	return n, true
}

// clientKey groups IPv6 clients by their /64, the block one subscriber
// usually holds, so changing the low bits does not multiply the cap.
func clientKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil || !a.Is6() || a.Is4In6() {
		return ip
	}
	return netip.PrefixFrom(a, 64).Masked().String()
}

func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// statusWriter records the status the API writes and lets onHeader add
// headers just before they are sent.
type statusWriter struct {
	http.ResponseWriter
	onHeader func(int, http.Header)
	code     int
}

// WriteHeader records the first final status. Informational 1xx answers
// (103 Early Hints) pass through and do not decide the payment; 101
// Switching Protocols is the final answer of an upgrade.
func (s *statusWriter) WriteHeader(code int) {
	if s.code == 0 && (code >= http.StatusOK || code == http.StatusSwitchingProtocols) {
		s.code = code
		s.onHeader(code, s.Header())
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusWriter) status() int {
	if s.code == 0 {
		return http.StatusOK
	}
	return s.code
}
