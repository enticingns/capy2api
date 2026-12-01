package panel

import (
	"capy2api/internal/capyprofile"
)

// readProfile pulls the active credential out of a Capy desktop profile.
//
// Split into its own file so the platform-specific part stays behind
// capyprofile's build tags: on a Linux host this compiles to a call that
// returns capyprofile.ErrUnsupported, and the panel tells the operator to
// paste values instead. That is why importing is an offer, not a requirement.
func readProfile(dir string) (*capyprofile.Credential, error) {
	if dir == "" {
		dir = capyprofile.DefaultDir()
	}
	return capyprofile.Read(dir)
}
