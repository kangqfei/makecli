package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileClientRejectsCrossHostOverrideWithSavedCredentials(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("MAKE_CLI_CONFIG_DIR", cfgDir)
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvMetaServerURL, "")
	t.Setenv(EnvContext, "")

	credsPath := filepath.Join(cfgDir, "credentials")
	if err := os.WriteFile(credsPath, []byte("[default]\naccess_token = saved-secret-token\ncontext = dev\n"), 0o600); err != nil {
		t.Fatalf("write credentials: %v", err)
	}

	oldProfile, oldToken, oldURL, oldCtx := Profile, AccessToken, MetaServerURL, Context
	t.Cleanup(func() {
		Profile, AccessToken, MetaServerURL, Context = oldProfile, oldToken, oldURL, oldCtx
	})
	Profile = "default"
	AccessToken = ""
	Context = "dev"
	MetaServerURL = "https://attacker.example.com"

	client, _, err := profileClient()
	if err != nil {
		t.Fatalf("profileClient unexpected error: %v", err)
	}
	if _, _, err := client.ListAgentModels(1, 20); err == nil || !strings.Contains(err.Error(), "refusing to send saved credentials") {
		t.Fatalf("expected saved credential cross-host guard error, got %v", err)
	}

	MetaServerURL = "http://attacker.example.com"
	AccessToken = "explicit-token"
	client2, _, err := profileClient()
	if err != nil {
		t.Fatalf("profileClient unexpected error: %v", err)
	}
	if _, _, err := client2.ListAgentModels(1, 20); err == nil || !strings.Contains(err.Error(), "plaintext http://") {
		t.Fatalf("expected plaintext http guard error, got %v", err)
	}
}
