package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/JaDi03/chit/agent"
)

// payer is what pay and mcp need from the agent.
type payer interface {
	PayUpTo(ctx context.Context, req *http.Request, limit int64) (*http.Response, agent.Payment, error)
	Quote(ctx context.Context, url string) (agent.Payment, int, error)
}

// pay sends one request to url, paying it within the owner's MaxPrice. The
// API's body goes to out, so it can be piped; what was paid goes to errOut.
func pay(ctx context.Context, a payer, maxPrice int64, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("chit pay", flag.ContinueOnError)
	fs.SetOutput(errOut)
	method := fs.String("method", http.MethodGet, "GET or POST")
	body := fs.String("body", "", "request body (POST)")
	ctype := fs.String("content-type", "application/json", "content type of -body")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: chit pay [-method GET|POST] [-body text] <url>")
	}
	req, err := newRequest(ctx, fs.Arg(0), *method, *body, *ctype)
	if err != nil {
		return err
	}
	resp, paid, err := a.PayUpTo(ctx, req, maxPrice)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if paid.Price == 0 {
		_, _ = fmt.Fprintf(errOut, "%d %s, no chit payment asked\n", resp.StatusCode, http.StatusText(resp.StatusCode))
	} else {
		_, _ = fmt.Fprintf(errOut, "%d %s, paid %d ugnot to %s on channel %d (total %d)\n",
			resp.StatusCode, http.StatusText(resp.StatusCode), paid.Price, paid.Receivers, paid.ChannelID, paid.Total)
	}
	_, err = io.Copy(out, resp.Body)
	return err
}

// newRequest builds a GET, or a POST whose body can be sent again.
func newRequest(ctx context.Context, url, method, body, ctype string) (*http.Request, error) {
	method = strings.ToUpper(method)
	switch method {
	case http.MethodGet:
		if body != "" {
			return nil, errors.New("a body needs -method POST")
		}
		return http.NewRequestWithContext(ctx, method, url, nil)
	case http.MethodPost:
		req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", ctype)
		return req, nil
	}
	return nil, fmt.Errorf("method %q: only GET and POST", method)
}
