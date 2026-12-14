package provider_test

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/tm2/pkg/crypto/keys"

	"github.com/JaDi03/chit/chain"
	"github.com/JaDi03/chit/provider"
)

// A weather API that charges 1000 ugnot per call and settles once an hour.
func Example() {
	net, err := chain.LookupNetwork("gnoland-1")
	if err != nil {
		log.Fatal(err)
	}
	reader, err := chain.Dial(net, nil, 10*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	store, err := provider.OpenStore("chit.db")
	if err != nil {
		log.Fatal(err)
	}
	p, err := provider.New(provider.Config{
		Network: net,
		Splits:  "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5:10000",
	}, store, reader)
	if err != nil {
		log.Fatal(err)
	}

	weather := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"city":"Lima","tempC":19}`))
	})
	mux := http.NewServeMux()
	mux.Handle("/weather", p.Protect(1000, weather))
	_ = mux // pass mux to http.ListenAndServe
}

// Collecting: the provider's own gnokey key signs one Settle per channel
// with confirmed receipts, and pays the gas. It runs in the same process as
// the API, with the same Provider: the store file has one owner.
func ExampleProvider_SettleAll() {
	net, _ := chain.LookupNetwork("gnoland-1")
	kb, err := keys.NewKeyBaseFromDir(os.Getenv("GNOKEY_HOME"))
	if err != nil {
		log.Fatal(err)
	}
	signer := gnoclient.SignerFromKeybase{
		Keybase:  kb,
		Account:  "provider",
		Password: os.Getenv("PROVIDER_KEY_PASSWORD"),
		ChainID:  net.ChainID,
	}
	client, err := chain.Dial(net, signer, 30*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	store, _ := provider.OpenStore("chit.db")
	p, _ := provider.New(provider.Config{Network: net, Splits: "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5:10000"}, store, client)

	go func() {
		for range time.Tick(time.Hour) {
			results, err := p.SettleAll(context.Background(), client)
			if err != nil {
				log.Println(err)
				continue
			}
			for _, r := range results {
				log.Println(r.ChannelID, r.Amount, r.Tx, r.Err)
			}
		}
	}()
	// then serve the API with p.Protect, as in Example
}
