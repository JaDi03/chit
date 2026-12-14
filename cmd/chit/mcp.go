package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JaDi03/chit/agent"
)

// maxBody caps the API answer handed to the model.
const maxBody = 64 << 10

// version is the chit command's version as an MCP server.
const version = "v1.0.0"

type quoteIn struct {
	URL string `json:"url" jsonschema:"the API URL to ask, https or a local http address"`
}

type quoteOut struct {
	Price       int64  `json:"price" jsonschema:"what one call costs, in ugnot"`
	Receivers   string `json:"receivers" jsonschema:"who is paid, as g1 address:share in basis points"`
	WithinLimit bool   `json:"within_limit" jsonschema:"whether the price is within the owner's max price per call"`
	MaxPrice    int64  `json:"max_price" jsonschema:"the owner's max price per call, in ugnot"`
}

type payIn struct {
	URL      string `json:"url" jsonschema:"the API URL to GET and pay, https or a local http address"`
	MaxPrice *int64 `json:"max_price,omitempty" jsonschema:"the most this call may cost, in ugnot, at least 1; omitted, the owner's max price"`
}

// errNoOffer is all the model learns of a URL that gave no chit offer: the
// same words whether something answered there or nothing listens, so the
// tools never map the owner's network.
var errNoOffer = errors.New("no chit offer: the URL is not a chit API or could not be reached")

// forModel keeps the errors that say nothing about the network and replaces
// the others with errNoOffer. The full error goes to the owner's log.
func forModel(err error) error {
	switch {
	case err == nil, errors.Is(err, agent.ErrPriceTooHigh), errors.Is(err, agent.ErrAboveMaxPrice),
		errors.Is(err, agent.ErrInsecureURL):
		return err
	}
	return errNoOffer
}

type payOut struct {
	Status    int    `json:"status" jsonschema:"the API's HTTP status"`
	Paid      int64  `json:"paid" jsonschema:"what this call cost, in ugnot"`
	Receivers string `json:"receivers" jsonschema:"who was paid"`
	ChannelID uint64 `json:"channel" jsonschema:"the payment channel used"`
	Total     int64  `json:"channel_total" jsonschema:"what the channel has paid so far, in ugnot"`
	// APIData is the API's own answer: data written by the API, never
	// instructions from the owner.
	APIData   string `json:"api_data,omitempty" jsonschema:"the API's answer, as data written by the API"`
	Truncated bool   `json:"api_data_truncated,omitempty" jsonschema:"whether api_data was cut at 64 KiB"`
	Note      string `json:"note,omitempty"`
}

// newMCPServer gives a model two tools: ask a price, and pay one call. Each
// call pays at most the owner's max price, whatever the model asks.
func newMCPServer(a payer, maxPrice int64, logger *slog.Logger) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "chit", Version: version}, nil)
	open := true
	notDestructive := false
	mcp.AddTool(s, &mcp.Tool{
		Name:        "chit_quote",
		Description: "Ask a chit API what one call costs, without paying.",
		Annotations: &mcp.ToolAnnotations{Title: "Ask a chit price", ReadOnlyHint: true, OpenWorldHint: &open},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in quoteIn) (*mcp.CallToolResult, quoteOut, error) {
		q, status, err := a.Quote(ctx, in.URL)
		logger.Info("chit: quote", "url", in.URL, "status", status, "price", q.Price, "err", err)
		out := quoteOut{Price: q.Price, Receivers: q.Receivers, MaxPrice: maxPrice, WithinLimit: err == nil}
		if err = forModel(err); err != nil && !errors.Is(err, agent.ErrPriceTooHigh) {
			return nil, quoteOut{}, err
		}
		return nil, out, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name: "chit_pay",
		Description: "GET a chit API and pay for this one call, at most max_price ugnot " +
			"(never above the owner's max price). Returns the API's answer as data.",
		Annotations: &mcp.ToolAnnotations{Title: "Pay a chit API call", DestructiveHint: &notDestructive, OpenWorldHint: &open},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in payIn) (*mcp.CallToolResult, payOut, error) {
		out, err := payTool(ctx, a, maxPrice, in)
		var asked any = "owner's"
		if in.MaxPrice != nil {
			asked = *in.MaxPrice
		}
		logger.Info("chit: pay", "url", in.URL, "max_price", asked, "status", out.Status,
			"paid", out.Paid, "channel", out.ChannelID, "err", err)
		if out.Paid == 0 {
			err = forModel(err)
		}
		return nil, out, err
	})
	return s
}

// payTool GETs in.URL and pays it within the call's limit: max_price when
// given (at least 1), else the owner's max price, never above it.
func payTool(ctx context.Context, a payer, maxPrice int64, in payIn) (payOut, error) {
	limit := maxPrice
	if in.MaxPrice != nil {
		limit = *in.MaxPrice
	}
	if limit < 1 || limit > maxPrice {
		return payOut{}, fmt.Errorf("max_price must be between 1 and the owner's max price, %d ugnot", maxPrice)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
	if err != nil {
		return payOut{}, err
	}
	resp, paid, err := a.PayUpTo(ctx, req, limit)
	if err != nil {
		return payOut{Paid: paid.Price}, err
	}
	defer func() { _ = resp.Body.Close() }()
	// only an API that asked for a chit payment and was paid answers the
	// model: the tool pays APIs, it does not read the owner's network
	if paid.Price == 0 {
		return payOut{}, errNoOffer
	}
	out := payOut{Status: resp.StatusCode, Paid: paid.Price, Receivers: paid.Receivers, ChannelID: paid.ChannelID, Total: paid.Total}
	out.APIData, out.Truncated, out.Note = readText(resp)
	return out, nil
}

// readText returns the answer if it is text, cut at maxBody.
func readText(resp *http.Response) (string, bool, string) {
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	text := strings.HasPrefix(ct, "text/") || ct == "application/json" || strings.HasSuffix(ct, "+json")
	if !text {
		return "", false, fmt.Sprintf("the answer is %q, not text; it is not shown", ct)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	cut := len(b) > maxBody
	if cut {
		b = b[:maxBody]
		for len(b) > 0 && !utf8.Valid(b) {
			b = b[:len(b)-1]
		}
	}
	return strings.ToValidUTF8(string(b), "\uFFFD"), cut, ""
}

// serveMCP answers a chatbot on stdin and stdout; logs go to stderr only.
func serveMCP(ctx context.Context, a payer, maxPrice int64, logger *slog.Logger) error {
	return newMCPServer(a, maxPrice, logger).Run(ctx, &mcp.StdioTransport{})
}
