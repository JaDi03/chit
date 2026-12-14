package main

import (
	"errors"
	"flag"
	"log/slog"

	"github.com/JaDi03/chit/agent"
	"github.com/JaDi03/chit/chain"
)

// limits are the owner's limits for pay and mcp.
type limits struct {
	maxPrice    int64
	deposit     int64
	maxChannels int
	gasWanted   int64
	gasFee      string
}

func limitFlags(fs *flag.FlagSet) *limits {
	l := &limits{}
	fs.Int64Var(&l.maxPrice, "max-price", 0, "the most one call may cost, in ugnot (pay, mcp)")
	fs.Int64Var(&l.deposit, "deposit", 0, "what each new channel locks from the owner, in ugnot (pay, mcp)")
	fs.IntVar(&l.maxChannels, "max-channels", 10, "the most channels open at once (pay, mcp)")
	fs.Int64Var(&l.gasWanted, "open-gas-wanted", 0, "gas wanted to open a channel (default: the network's)")
	fs.StringVar(&l.gasFee, "open-gas-fee", "", "gas fee to open a channel, such as 2000000ugnot (default: the network's)")
	return l
}

// apply checks the limits and sets the gas of OpenChannel from the flags,
// where given.
func (l *limits) apply(net *chain.Network) error {
	if l.maxPrice <= 0 {
		return errors.New("-max-price is required and must be positive")
	}
	if l.deposit < l.maxPrice {
		return errors.New("-deposit must be at least -max-price")
	}
	if l.maxChannels <= 0 {
		return errors.New("-max-channels must be positive")
	}
	if l.gasWanted < 0 {
		return errors.New("-open-gas-wanted must be positive")
	}
	if l.gasWanted > 0 {
		net.OpenGasWanted = l.gasWanted
	}
	if l.gasFee != "" {
		net.OpenGasFee = l.gasFee
	}
	return nil
}

func (l *limits) config(net chain.Network, logger *slog.Logger) agent.Config {
	return agent.Config{
		Network:        net,
		MaxPrice:       l.maxPrice,
		ChannelDeposit: l.deposit,
		MaxChannels:    l.maxChannels,
		Logger:         logger,
	}
}
