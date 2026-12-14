package main

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JaDi03/chit/chain"
)

func TestChannelsListsAnEmptyFile(t *testing.T) {
	var out bytes.Buffer
	db := filepath.Join(t.TempDir(), "agent.db")
	if err := run([]string{"-network", "dev", "-db", db, "channels"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "CHANNEL") {
		t.Fatalf("%q", out.String())
	}
}

// The networks with no measured gas can still close and reclaim with flags.
func TestCloseGasFlags(t *testing.T) {
	for _, name := range []string{"onyx-1", "gnoland-1"} {
		net, err := chain.LookupNetwork(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := closeGas(&net, 20000000, "2000000ugnot"); err != nil {
			t.Fatal(err)
		}
		if net.CloseGasWanted != 20000000 || net.CloseGasFee != "2000000ugnot" {
			t.Fatalf("%s: %+v", name, net)
		}
	}
	net, _ := chain.LookupNetwork("dev")
	want := net
	if err := closeGas(&net, 0, ""); err != nil || net != want {
		t.Fatalf("defaults changed: %+v", net)
	}
}

func TestUsageErrors(t *testing.T) {
	db := filepath.Join(t.TempDir(), "agent.db")
	for _, args := range [][]string{
		{"-db", db},
		{"-network", "nope", "-db", db, "channels"},
		{"-network", "dev", "-db", db, "close", "1"},
		{"-network", "dev", "-db", db, "-close-gas-wanted", "-1", "channels"},
		{"-network", "dev", "-db", db, "-key", "k", "-owner", "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5", "-home", t.TempDir(), "close"},
		{"-network", "dev", "-db", db, "-key", "k", "-owner", "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5", "-home", t.TempDir(), "close", "0"},
		{"-network", "dev", "-db", db, "-key", "k", "-owner", "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5", "-home", t.TempDir(), "fly"},
	} {
		if err := run(args, &bytes.Buffer{}, io.Discard); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}
