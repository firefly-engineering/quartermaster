package vm

import (
	_ "embed"
	"encoding/json"
)

// Every name of devbox's that the kind uses is in devbox.json. The devbox meant is the input `devbox`
// of this repo's flake, at the revision flake.lock pins, which lib.mkGuest (nix/guest.nix) makes guests
// with. It is a file for nix to read too: nix/guest.nix takes the public key's variable from it, and in
// nix/checks.nix the check `guest` fails when the pinned devbox gives
// a guest no such installer, or its installer reads no such variable.
//
// The switch to the whole configuration also needs three things of the small system that the installer
// writes, which have no name to put there: root let in over ssh, and with the environment's key, which
// VM.copy uses, and sudo with no password, which VM.bootNext does. The same check searches for them.
//
//go:embed devbox.json
var devboxFile []byte

var devbox = func() (names struct {
	// Installer is the attribute, under a NixOS configuration's `config`, of the installer's image.
	Installer string `json:"installer"`
	// The variables devbox's installer (modules/tart/installer.nix), and lib.mkGuest the first of them,
	// reads as it is evaluated: the paths
	// of the public key a guest lets in, and of a private key to bake into the image. devbox ignores one
	// it does not know.
	ParentPublicKeyVar string `json:"parentPublicKeyVar"`
	PrivateKeyVar      string `json:"privateKeyVar"`
}) {
	if err := json.Unmarshal(devboxFile, &names); err != nil {
		panic("devbox.json: " + err.Error()) // embedded: every test of the package would fail
	}
	return names
}()
