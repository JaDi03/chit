package agent

import (
	"errors"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/gnovm/pkg/gnoenv"
	"github.com/gnolang/gno/tm2/pkg/crypto"
	"github.com/gnolang/gno/tm2/pkg/crypto/keys"
)

// SessionSigner signs as the owner's session account: the session key
// keyName in the gnokey keybase of home (empty: gnokey's default home),
// unlocked with password, acting for the owner's address. The session should
// be created with --allow-paths vm/exec:<realm> so it can call nothing else.
func SessionSigner(home, keyName, password, owner, chainID string) (gnoclient.Signer, error) {
	if home == "" {
		home = gnoenv.HomeDir()
	}
	master, err := crypto.AddressFromBech32(owner)
	if err != nil {
		return nil, err
	}
	if master.IsZero() {
		return nil, errors.New("agent: owner address is required")
	}
	kb, err := keys.NewKeyBaseFromDir(home)
	if err != nil {
		return nil, err
	}
	return gnoclient.SignerFromKeybase{
		Keybase:  kb,
		Account:  keyName,
		Password: password,
		ChainID:  chainID,
		Master:   master,
	}, nil
}
