package x402

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func samplePayload() PaymentPayload {
	return PaymentPayload{
		X402Version: Version,
		Accepted: Requirements{
			Scheme: Scheme, Network: Network("dev"), Amount: "100", Asset: Asset,
			PayTo: "g1x", MaxTimeoutSeconds: 60,
			Extra: Extra{PaymentFlow: "authorization", Realm: "gno.land/r/x/chit/v1", Splits: "g1x:10000", MinLifeSeconds: "600"},
		},
		Payload: Receipt{ChannelID: "1", Cumulative: "100", Signature: "c2ln"},
	}
}

func TestRoundTrip(t *testing.T) {
	in := samplePayload()
	h, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	var out PaymentPayload
	if err := Decode(h, &out); err != nil {
		t.Fatal(err)
	}
	if out.Payload != in.Payload || out.Accepted != in.Accepted || out.X402Version != Version {
		t.Fatalf("round trip changed the payload: %+v", out)
	}
}

func TestSettlementResponseKeepsEmptyTransaction(t *testing.T) {
	h, err := Encode(SettlementResponse{Success: true, Network: "gno:dev"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(h)
	if !strings.Contains(string(raw), `"transaction":""`) {
		t.Fatalf("transaction must be present and empty: %s", raw)
	}
}

func TestDecodeRefusesLooseInput(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	cases := []struct {
		name string
		in   string
		want error
	}{
		{"not base64", "%%%", ErrBadBase64},
		{"url base64", strings.ReplaceAll(strings.ReplaceAll(enc(`{"x402Version":2,"a":"??>>"}`), "+", "-"), "/", "_"), ErrBadBase64},
		{"unknown field", enc(`{"x402Version":2,"owner":"g1"}`), ErrBadJSON},
		{"unknown nested field", enc(`{"x402Version":2,"payload":{"channelId":"1","extra":1}}`), ErrBadJSON},
		{"trailing data", enc(`{"x402Version":2}{}`), ErrBadJSON},
		{"not json", enc(`hello`), ErrBadJSON},
	}
	for _, c := range cases {
		var p PaymentPayload
		if err := Decode(c.in, &p); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
}

func TestHeaderLengthCap(t *testing.T) {
	// a valid header padded to exactly the cap is read; one byte more is not
	// base64 length is 4*ceil(n/3), so adding one byte at a time reaches
	// every multiple of 4, MaxHeaderLen included
	p := samplePayload()
	h, _ := Encode(p)
	for len(h) < MaxHeaderLen {
		p.Payload.Signature += "A"
		h, _ = Encode(p)
	}
	if len(h) != MaxHeaderLen {
		t.Fatalf("built a header of %d bytes", len(h))
	}
	var out PaymentPayload
	if err := Decode(h, &out); err != nil {
		t.Fatalf("header of exactly %d bytes: %v", MaxHeaderLen, err)
	}
	if err := Decode(strings.Repeat("A", MaxHeaderLen+1), &out); !errors.Is(err, ErrHeaderTooLong) {
		t.Fatalf("over the cap: %v", err)
	}
}
