// Command chit lets the owner of an agent's channels list them, close one and
// reclaim what is left of the ended ones. It signs with the agent's session
// key and works while the agent runs.
//
//	chit [flags] channels
//	chit [flags] close <channel-id>
//	chit [flags] reclaim
//
// The session key's password is read from CHIT_KEY_PASSWORD. Networks with no
// measured gas for Close and Reclaim need -close-gas-wanted and -close-gas-fee.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/JaDi03/chit/agent"
	"github.com/JaDi03/chit/chain"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "chit:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("chit", flag.ContinueOnError)
	network := fs.String("network", "gnoland-1", "network: dev, onyx-1 or gnoland-1")
	db := fs.String("db", "agent.db", "the agent's channel file")
	home := fs.String("home", "", "gnokey home with the session key (default: gnokey's)")
	key := fs.String("key", "", "name of the session key in the keybase")
	owner := fs.String("owner", "", "the owner's g1 address the session acts for")
	gasWanted := fs.Int64("close-gas-wanted", 0, "gas wanted for close and reclaim (default: the network's)")
	gasFee := fs.String("close-gas-fee", "", "gas fee for close and reclaim, such as 2000000ugnot (default: the network's)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: chit [flags] channels | close <channel-id> | reclaim")
	}
	net, err := chain.LookupNetwork(*network)
	if err != nil {
		return err
	}
	if err := closeGas(&net, *gasWanted, *gasFee); err != nil {
		return err
	}
	store, err := agent.OpenStore(*db)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	if fs.Arg(0) == "channels" {
		return list(ctx, out, store, net)
	}
	if *key == "" || *owner == "" {
		return errors.New("-key and -owner are required to sign")
	}
	signer, err := agent.SessionSigner(*home, *key, os.Getenv("CHIT_KEY_PASSWORD"), *owner, net.ChainID)
	if err != nil {
		return err
	}
	client, err := chain.Dial(net, signer, 30*time.Second)
	if err != nil {
		return err
	}
	o := &agent.Owner{Network: net, Store: store, Chain: client}

	switch fs.Arg(0) {
	case "close":
		if fs.NArg() != 2 {
			return errors.New("usage: chit close <channel-id>")
		}
		id, err := strconv.ParseUint(fs.Arg(1), 10, 64)
		if err != nil || id == 0 {
			return fmt.Errorf("bad channel id %q", fs.Arg(1))
		}
		tx, err := o.CloseChannel(ctx, id)
		if err != nil {
			return err
		}
		if tx == "" {
			_, err = fmt.Fprintf(out, "channel %d had already ended; run chit reclaim 24 hours after its end\n", id)
			return err
		}
		_, err = fmt.Fprintf(out, "channel %d closed in tx %s; run chit reclaim in 24 hours\n", id, tx)
		return err
	case "reclaim":
		res, err := o.ReclaimDue(ctx)
		if err != nil {
			return err
		}
		for _, r := range res {
			if r.Err != nil {
				_, _ = fmt.Fprintf(out, "channel %d: %v\n", r.ChannelID, r.Err)
				continue
			}
			_, _ = fmt.Fprintf(out, "channel %d reclaimed in tx %s\n", r.ChannelID, r.Tx)
		}
		if len(res) == 0 {
			_, err = fmt.Fprintln(out, "no channel is past its deadline")
		}
		return err
	}
	return fmt.Errorf("unknown command %q", fs.Arg(0))
}

// closeGas sets the gas of Close and Reclaim from the flags, where given.
func closeGas(net *chain.Network, wanted int64, fee string) error {
	if wanted < 0 {
		return errors.New("-close-gas-wanted must be positive")
	}
	if wanted > 0 {
		net.CloseGasWanted = wanted
	}
	if fee != "" {
		net.CloseGasFee = fee
	}
	return nil
}

func list(ctx context.Context, out io.Writer, store *agent.Store, net chain.Network) error {
	rows, err := store.Rows(ctx, net.ChainID, net.Realm)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "CHANNEL\tSTATE\tPAID\tDEPOSIT\tEXPIRES\tRECEIVERS")
	for _, r := range rows {
		id := "-"
		if r.ChannelID != 0 {
			id = strconv.FormatUint(r.ChannelID, 10)
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\t%s\n", id, r.State, r.Acked, r.Deposit,
			time.Unix(r.ExpiresAt, 0).UTC().Format(time.RFC3339), r.Splits)
	}
	return w.Flush()
}
