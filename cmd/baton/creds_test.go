package main

import (
	"os"
	"path/filepath"
	"testing"

	"baton/internal/config"
	"baton/internal/credentials"
)

// TestCredentialStoresWired: the auth and satellite commands use the role's
// credential store (credentials.Default). Only the server role is checked
// here: the others use the Keychain, which tests never touch.
func TestCredentialStoresWired(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.CredentialsDir = filepath.Join(t.TempDir(), "creds")
	for name, open := range map[string]func(config.Config) (credentials.Store, error){
		"auth": authCreds, "satellite": credentialStore,
	} {
		st, err := open(cfg)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := st.Set("probe-"+name, "v"); err != nil {
			t.Fatalf("%s set: %v", name, err)
		}
		fi, err := os.Stat(filepath.Join(cfg.Server.CredentialsDir, "probe-"+name))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: credential file %v %v, want mode 0600 in credentials_dir", name, fi, err)
		}
	}
}
