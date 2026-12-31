package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ZeroPointSix/metamcp-cli/internal/output"
)

func setup(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	t.Setenv(EnvConfig, path)
	t.Setenv(EnvURL, "")
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvID, "")
	t.Setenv(EnvSecret, "")
	t.Setenv(EnvBearer, "")
	return path
}

func TestSaveLoadPermissions(t *testing.T) {
	path := setup(t)
	if _, err := Save(&File{URL: "https://h/metamcp/e/mcp", APIKey: "sk_secret_1234"}); err != nil {
		t.Fatal(err)
	}
	f, err := Load()
	if err != nil || f.URL != "https://h/metamcp/e/mcp" || f.APIKey != "sk_secret_1234" {
		t.Fatalf("load: %+v %v", f, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v, want 0600", st.Mode().Perm())
	}
	dst, _ := os.Stat(filepath.Dir(path))
	if dst.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v, want 0700", dst.Mode().Perm())
	}
}

func TestResolvePrecedence(t *testing.T) {
	setup(t)
	if _, err := Save(&File{URL: "https://file/metamcp/e/mcp", APIKey: "file-key"}); err != nil {
		t.Fatal(err)
	}
	r, _ := Resolve("")
	if r.URL != "https://file/metamcp/e/mcp" || r.URLSource != "file" || r.APIKey != "file-key" || r.KeySource != "file" {
		t.Fatalf("file: %+v", r)
	}
	t.Setenv(EnvURL, "https://env/metamcp/e/mcp")
	t.Setenv(EnvAPIKey, "env-key")
	r, _ = Resolve("")
	if r.URLSource != "env" || r.APIKey != "env-key" || r.KeySource != "env" {
		t.Fatalf("env: %+v", r)
	}
	r, err := Resolve("https://env/metamcp/e/mcp")
	if err != nil || r.URL != "https://env/metamcp/e/mcp" || r.URLSource != "flag" || r.KeySource != "env" {
		t.Fatalf("flag: %+v", r)
	}
}

func TestCredentialsBoundToURL(t *testing.T) {
	setup(t)
	path, err := Save(&File{URL: "https://first/mcp", ClientID: "id", ClientSecret: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvURL, "https://second/mcp")
	r, err := Resolve("")
	if err == nil || r != nil {
		t.Fatal("credential reused")
	}
	t.Setenv(EnvBearer, "bearer")
	r, err = Resolve("https://third/mcp")
	if err == nil || r != nil {
		t.Fatal("environment credentials followed flag URL")
	}
	t.Setenv(EnvID, "id")
	if _, err := Resolve(""); err == nil {
		t.Fatal("incomplete pair accepted")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(); err == nil {
			t.Fatal("world-readable profile accepted")
		}
	}
}

func TestEnvironmentAuthNeedsExplicitTarget(t *testing.T) {
	for _, profile := range []*File{
		{URL: "https://old/mcp"},
		{URL: "https://old/mcp", Bearer: "stored"},
		{URL: "https://old/mcp", ClientID: "stored", ClientSecret: "secret"},
		{URL: "https://old/metamcp/default/mcp", APIKey: "stored"},
	} {
		setup(t)
		if _, err := Save(profile); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{EnvAPIKey, EnvBearer, EnvID, EnvSecret} {
			t.Setenv(key, "ambient")
			var e *output.Error
			if r, err := Resolve(""); r != nil || !errors.As(err, &e) || e.Code != output.CodeConfig {
				t.Errorf("unbound %s accepted", key)
			}
			t.Setenv(key, "")
		}
		t.Setenv(EnvURL, "https://new/mcp")
		t.Setenv(EnvBearer, "replacement")
		r, err := Resolve("")
		if err != nil || r.Bearer != "replacement" || r.APIKey != "" || r.ClientID != "" || r.ClientSecret != "" || r.URL != "https://new/mcp" {
			t.Fatal("explicit environment profile must replace the complete stored profile")
		}
		for _, url := range []string{"http://new/mcp", "https://new:8443/mcp", "https://other/mcp", "https://new/other"} {
			if r, err := Resolve(url); err == nil || r != nil {
				t.Error("mismatched override accepted")
			}
		}
	}
}

func TestTransportPolicy(t *testing.T) {
	for _, target := range []string{"http://LOCALHOST:8181/mcp", "http://127.0.0.1/mcp", "http://[::1]/mcp", "https://remote/mcp"} {
		if err := validateTransport(target, true); err != nil {
			t.Error(target, err)
		}
	}
	for _, target := range []string{"http://remote/mcp", "http://localhost.example/mcp"} {
		if err := validateTransport(target, true); err == nil {
			t.Error("insecure target accepted")
		}
	}
}

func TestRequire(t *testing.T) {
	setup(t)
	r, _ := Resolve("")
	var e *output.Error
	if err := r.Require(); !errors.As(err, &e) || e.Code != output.CodeConfig || e.Exit != output.ExitUsage {
		t.Fatalf("missing config: %v", err)
	}
	r = &Resolved{URL: "ftp://x", APIKey: "k"}
	if err := r.Require(); !errors.As(err, &e) || e.Code != output.CodeConfig {
		t.Fatalf("bad URL: %v", err)
	}
}

func TestMaskKey(t *testing.T) {
	if MaskKey("sk_abcdef1234") != "****1234" || MaskKey("abc") != "****" || MaskKey("") != "" {
		t.Fatal("unexpected masking")
	}
}
