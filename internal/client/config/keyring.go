package config

import (
	"os"

	"github.com/zalando/go-keyring"
)

func init() {
	// GOCD_NO_KEYRING=1 forces the file store (used by tests and when
	// running several clients side by side).
	if os.Getenv("GOCD_NO_KEYRING") == "1" {
		return
	}
	keyringGet = keyring.Get
	keyringSet = keyring.Set
	keyringDelete = keyring.Delete
}
