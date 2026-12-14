package agent_test

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/JaDi03/chit/agent"
	"github.com/JaDi03/chit/chain"
)

// An agent pays a weather API from its owner's session account. The session
// key "agent-session" is in the gnokey keybase; OWNER is the owner's g1
// address. Unspent deposits go back to the owner through ReclaimDue.
func Example() {
	net, err := chain.LookupNetwork("gnoland-1")
	if err != nil {
		log.Fatal(err)
	}
	signer, err := agent.SessionSigner("", "agent-session", os.Getenv("CHIT_KEY_PASSWORD"), os.Getenv("OWNER"), net.ChainID)
	if err != nil {
		log.Fatal(err)
	}
	client, err := chain.Dial(net, signer, 30*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	store, err := agent.OpenStore("agent.db")
	if err != nil {
		log.Fatal(err)
	}
	a, err := agent.New(agent.Config{
		Network:        net,
		MaxPrice:       1000,    // ugnot per call
		ChannelDeposit: 100_000, // ugnot per channel
	}, store, client, "agent.db")
	if err != nil {
		log.Fatal(err)
	}

	owner := &agent.Owner{Network: net, Store: store, Chain: client}
	go func() {
		for range time.Tick(time.Hour) {
			if _, err := owner.ReclaimDue(context.Background()); err != nil {
				log.Println(err)
			}
		}
	}()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://weather.example.com/today", nil)
	if err != nil {
		log.Fatal(err)
	}
	resp, err := a.Pay(context.Background(), req)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	log.Println(resp.StatusCode, string(body))
}
