package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// connect runs the chit MCP server for a with the owner's maxPrice and
// returns a client session speaking the real protocol to it.
func connect(t *testing.T, a payer, maxPrice int64, logs io.Writer) *mcp.ClientSession {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := newMCPServer(a, maxPrice, slog.New(slog.NewTextHandler(logs, nil))).Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (*mcp.CallToolResult, map[string]any) {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if res.StructuredContent != nil {
		b, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(b, &out)
	}
	return res, out
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// Agent, step 1: the model asks the price without paying.
func TestMCPQuote(t *testing.T) {
	e := newEnv(t)
	cs := connect(t, e.agent(t, 500), 500, io.Discard)
	res, out := call(t, cs, "chit_quote", map[string]any{"url": e.api.URL})
	if res.IsError || out["price"] != float64(price) || out["within_limit"] != true || out["receivers"] != e.splits {
		t.Fatalf("%v %v", text(res), out)
	}
	cs2 := connect(t, e.agent(t, 50), 50, io.Discard)
	if res, out := call(t, cs2, "chit_quote", map[string]any{"url": e.api.URL}); res.IsError || out["within_limit"] != false {
		t.Fatalf("%v %v", text(res), out)
	}
	if e.served.Load() != 0 || e.chain.opens.Load() != 0 {
		t.Fatal("a quote paid")
	}
}

// Agent, steps 2 to 4: max_price is optional and defaults to the owner's
// limit; no call pays above either.
func TestMCPPayKeepsThePriceLimits(t *testing.T) {
	e := newEnv(t)
	var logs bytes.Buffer
	cs := connect(t, e.agent(t, 500), 500, &logs)

	res, out := call(t, cs, "chit_pay", map[string]any{"url": e.api.URL})
	if res.IsError || out["status"] != float64(200) || out["paid"] != float64(price) || out["api_data"] != `{"tempC":19}` {
		t.Fatalf("%v %v", text(res), out)
	}
	for _, args := range []map[string]any{
		{"url": e.api.URL, "max_price": price - 1},
		{"url": e.api.URL, "max_price": 501},
		{"url": e.api.URL, "max_price": -1},
		{"url": e.api.URL, "max_price": "100"},
		{"url": e.api.URL, "max_price": 100.5},
		{"url": e.api.URL, "owner": "g1other"},
		{"url": "file:///etc/passwd"},
	} {
		if res, _ := call(t, cs, "chit_pay", args); !res.IsError {
			t.Errorf("%v accepted: %s", args, text(res))
		}
	}
	res, out = call(t, cs, "chit_pay", map[string]any{"url": e.api.URL, "max_price": price})
	if res.IsError || out["channel_total"] != float64(2*price) {
		t.Fatalf("%v %v", text(res), out)
	}
	if e.served.Load() != 2 || e.chain.opens.Load() != 1 {
		t.Fatalf("%d served, %d opens", e.served.Load(), e.chain.opens.Load())
	}
	if !strings.Contains(logs.String(), "chit: pay") || strings.Contains(logs.String(), "tempC") {
		t.Fatalf("logs: %s", logs.String())
	}
}

// The tool pays chit APIs; it never reads another URL for the model.
func TestMCPPayShowsNothingOfAFreeURL(t *testing.T) {
	e := newEnv(t)
	cs := connect(t, e.agent(t, 500), 500, io.Discard)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "local-secret")
	}))
	defer local.Close()
	if res, _ := call(t, cs, "chit_pay", map[string]any{"url": local.URL}); !res.IsError || strings.Contains(text(res), "local-secret") {
		t.Fatalf("%v", text(res))
	}
	if res, _ := call(t, cs, "chit_quote", map[string]any{"url": local.URL}); !res.IsError || strings.Contains(text(res), "local-secret") {
		t.Fatalf("%v", text(res))
	}
}

// An explicit max_price of 0 pays nothing; it never falls back to the
// owner's limit.
func TestMCPPayZeroMaxPricePaysNothing(t *testing.T) {
	e := newEnv(t)
	cs := connect(t, e.agent(t, 500), 500, io.Discard)
	if res, _ := call(t, cs, "chit_pay", map[string]any{"url": e.api.URL, "max_price": 0}); !res.IsError {
		t.Fatalf("accepted: %s", text(res))
	}
	if e.served.Load() != 0 || e.chain.opens.Load() != 0 {
		t.Fatal("paid")
	}
}

// The model can only GET, and a local URL that is not a chit API looks the
// same whether something listens there or not.
func TestMCPToolsTellNothingOfTheLocalNetwork(t *testing.T) {
	e := newEnv(t)
	cs := connect(t, e.agent(t, 500), 500, io.Discard)
	var posts int
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			posts++
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer local.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()

	for _, args := range []map[string]any{
		{"url": local.URL, "method": "POST", "body": `{"x":1}`},
		{"url": local.URL, "body": `{"x":1}`},
	} {
		if res, _ := call(t, cs, "chit_pay", args); !res.IsError {
			t.Errorf("%v accepted: %s", args, text(res))
		}
	}
	for _, tool := range []string{"chit_pay", "chit_quote"} {
		open, _ := call(t, cs, tool, map[string]any{"url": local.URL})
		shut, _ := call(t, cs, tool, map[string]any{"url": closedURL})
		openText := strings.ReplaceAll(text(open), local.URL, "U")
		shutText := strings.ReplaceAll(text(shut), closedURL, "U")
		if openText != shutText || open.IsError != shut.IsError || strings.Contains(openText, "201") {
			t.Errorf("%s tells them apart:\n%s\n%s", tool, openText, shutText)
		}
	}
	if posts != 0 {
		t.Fatalf("%d writes reached the local service", posts)
	}
}

// Two calls at once each add one price.
func TestMCPPayInParallel(t *testing.T) {
	e := newEnv(t)
	cs := connect(t, e.agent(t, 500), 500, io.Discard)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if res, _ := call(t, cs, "chit_pay", map[string]any{"url": e.api.URL}); res.IsError {
				t.Error(text(res))
			}
		})
	}
	wg.Wait()
	_, out := call(t, cs, "chit_pay", map[string]any{"url": e.api.URL})
	if out["channel_total"] != float64(3*price) || e.chain.opens.Load() != 1 {
		t.Fatalf("%v, %d opens", out, e.chain.opens.Load())
	}
}

// A paid answer that is not text, or too long, reaches the model only as
// its type or cut.
func TestReadText(t *testing.T) {
	bin := &http.Response{Header: http.Header{"Content-Type": {"application/octet-stream"}}, Body: io.NopCloser(strings.NewReader("\x00\x01"))}
	if s, _, note := readText(bin); s != "" || note == "" {
		t.Fatalf("%q %q", s, note)
	}
	long := strings.Repeat("\u00e9", maxBody)
	big := &http.Response{Header: http.Header{"Content-Type": {"text/plain; charset=utf-8"}}, Body: io.NopCloser(strings.NewReader(long))}
	s, cut, _ := readText(big)
	if !cut || len(s) > maxBody || !strings.HasPrefix(long, s) {
		t.Fatalf("cut %v, %d bytes", cut, len(s))
	}
}
