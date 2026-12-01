// Command import reads a Capy desktop profile and writes capy2api account
// files into the gateway's auths/ directory.
//
// The gateway itself does this through the panel when it runs on the same
// Windows box as Capy. This command exists for the other cases: preparing an
// auths directory ahead of a deploy, or using -dump to copy one account's
// values into a panel running elsewhere.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"capy2api/internal/capyprofile"
	"capy2api/internal/store"
)

func main() {
	profile := flag.String("profile", capyprofile.DefaultDir(), "Capy desktop profile dir (%APPDATA%\\Capy)")
	authDir := flag.String("auths", "./auths", "gateway auths directory")
	dump := flag.Bool("dump", false, "print the decrypted values as JSON instead of writing files")
	flag.Parse()

	if err := run(*profile, *authDir, *dump); err != nil {
		fmt.Fprintf(os.Stderr, "import: %v\n", err)
		os.Exit(1)
	}
}

func run(profileDir, authDir string, dump bool) error {
	cred, err := capyprofile.Read(profileDir)
	if err != nil {
		return err
	}

	if dump {
		// The client JWT is a long-lived credential; this is the one place it
		// is written to stdout, and only because the operator asked for it in
		// order to paste it into a panel on another machine.
		out := map[string]any{
			"uid":        cred.UID,
			"session_id": cred.SessionID,
			"client_jwt": cred.ClientJWT,
			"org_ids":    cred.OrgIDs,
			"device_id":  cred.DeviceID,
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	st, err := store.Open(authDir)
	if err != nil {
		return err
	}
	acc := &store.Account{
		UID:       cred.UID,
		SessionID: cred.SessionID,
		ClientJWT: cred.ClientJWT,
		OrgIDs:    cred.OrgIDs,
		DeviceID:  cred.DeviceID,
		Enabled:   true,
		CreatedAt: time.Now().UTC(),
	}
	if err := st.Save(acc); err != nil {
		return err
	}
	fmt.Printf("imported account %s (session %s, orgs %v, device %s) -> %s\n",
		acc.UID, acc.SessionID, acc.OrgIDs, acc.DeviceID, st.Dir())
	return nil
}
