// Package config stores an endpoint and its authentication settings and resolves the
// effective values with precedence flag > environment > config file.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ZeroPointSix/metamcp-cli/internal/output"
)

// Environment variables recognised by mcli.
const (
	EnvURL      = "MCLI_URL"
	EnvAPIKey   = "MCLI_API_KEY"
	EnvBearer   = "MCLI_BEARER_TOKEN"
	EnvID       = "MCLI_CF_CLIENT_ID"
	EnvSecret   = "MCLI_CF_CLIENT_SECRET"
	EnvConfig   = "MCLI_CONFIG" // overrides the config file path
	EnvNoDaemon = "MCLI_NO_DAEMON"
	EnvIdle     = "MCLI_DAEMON_IDLE"
	EnvRuntime  = "MCLI_RUNTIME_DIR"
)

// File is the on-disk configuration (0600).
type File struct {
	URL          string `json:"url,omitempty"`
	APIKey       string `json:"api_key,omitempty"`
	Bearer       string `json:"bearer_token,omitempty"`
	ClientID     string `json:"cf_client_id,omitempty"`
	ClientSecret string `json:"cf_client_secret,omitempty"`
}

// Resolved is the effective configuration for one invocation.
type Resolved struct {
	URL                            string
	APIKey                         string
	Bearer, ClientID, ClientSecret string
	URLSource                      string // "flag", "env", "file" or ""
	KeySource                      string
}

// Path returns the config file location.
func Path() (string, error) {
	if p := os.Getenv(EnvConfig); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate config directory: %w", err)
	}
	return filepath.Join(dir, "mcli", "config.json"), nil
}

// Load reads the config file. A missing file is an empty config.
func Load() (*File, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	fd, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return &File{}, nil
	}
	if err != nil {
		return nil, output.Newf(output.CodeConfig, "read %s: %v", path, err)
	}
	defer fd.Close()
	info, err := fd.Stat()
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, output.New(output.CodeConfig, "config must be a private regular file (chmod 600)")
	}
	var f File
	data, err := io.ReadAll(fd)
	if err != nil || json.Unmarshal(data, &f) != nil {
		return nil, output.Newf(output.CodeConfig, "invalid config file %s", path)
	}
	return &f, nil
}

// Save writes the config atomically (temp file + rename) with owner-only
// permissions on both the directory and the file.
func Save(f *File) (string, error) {
	path, err := Path()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	_ = os.Chmod(dir, 0o700)
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.json")
	if err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write config: %w", err)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}
	return path, nil
}

// Resolve merges flag, environment and file values.
func Resolve(flagURL string) (*Resolved, error) {
	f, err := Load()
	if err != nil {
		return nil, err
	}
	r := &Resolved{}
	switch {
	case flagURL != "":
		r.URL, r.URLSource = flagURL, "flag"
	case os.Getenv(EnvURL) != "":
		r.URL, r.URLSource = os.Getenv(EnvURL), "env"
	case f.URL != "":
		r.URL, r.URLSource = f.URL, "file"
	}
	if r.URL != "" {
		if err := ValidateURL(r.URL); err != nil {
			return nil, err
		}
	}
	// Never combine a partial environment override with stored credentials.
	e := FromEnv()
	// A legacy key exported by an old shell profile must not go to a
	// portal selected only by its file. Require a URL to switch schemes.
	if e.URL == "" && f.URL == r.URL && (f.ClientID != "" || f.Bearer != "") && e.APIKey != "" && e.ClientID == "" && e.ClientSecret == "" && e.Bearer == "" {
		e.APIKey = ""
	}
	if e.HasAuth() && (flagURL == "" || flagURL == e.URL || (e.URL == "" && (f.URL == "" || f.URL == flagURL))) {
		f = e
		r.KeySource = "env"
	} else if f.HasAuth() && r.URL == f.URL {
		r.KeySource = "file"
	} else {
		return r, nil
	}
	r.APIKey, r.Bearer, r.ClientID, r.ClientSecret = f.APIKey, f.Bearer, f.ClientID, f.ClientSecret
	if err := f.ValidateAuth(); err != nil {
		return nil, err
	}
	return r, validateTransport(r.URL, r.Bearer != "" || r.ClientID != "")
}

func FromEnv() *File {
	return &File{
		URL: os.Getenv(EnvURL), APIKey: os.Getenv(EnvAPIKey), Bearer: os.Getenv(EnvBearer),
		ClientID: os.Getenv(EnvID), ClientSecret: os.Getenv(EnvSecret),
	}
}

func (f *File) HasAuth() bool {
	return f.APIKey != "" || f.Bearer != "" || f.ClientID != "" || f.ClientSecret != ""
}

func (f *File) ValidateAuth() error {
	if (f.ClientID == "") != (f.ClientSecret == "") {
		return output.New(output.CodeConfig, "set both MCLI_CF_CLIENT_ID and MCLI_CF_CLIENT_SECRET")
	}
	if f.APIKey != "" && (f.Bearer != "" || f.ClientID != "") {
		return output.New(output.CodeConfig, "unset MCLI_API_KEY before selecting Bearer or CF Access")
	}
	for _, v := range []string{f.APIKey, f.Bearer, f.ClientID, f.ClientSecret} {
		if strings.ContainsAny(v, "\r\n\x00") || strings.TrimSpace(v) != v {
			return output.New(output.CodeConfig, "invalid authentication header")
		}
	}
	return validateTransport(f.URL, f.Bearer != "" || f.ClientID != "")
}

func validateTransport(endpoint string, protected bool) error {
	if !protected || endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback()) {
		return output.New(output.CodeConfig, "Bearer and CF Access require HTTPS except on loopback")
	}
	return nil
}

// Only the legacy API-key connection can be shared with the daemon.
func (r *Resolved) Legacy() bool { return r.APIKey != "" && strings.Contains(r.URL, "/metamcp/") }

func (r *Resolved) Require() error {
	var missing []string
	if r.URL == "" {
		missing = append(missing, "endpoint URL")
	}
	if strings.Contains(r.URL, "/metamcp/") && r.APIKey == "" && r.Bearer == "" && r.ClientID == "" {
		missing = append(missing, "API key")
	}
	if len(missing) > 0 {
		return output.Newf(output.CodeConfig, "missing %s", strings.Join(missing, " and "))
	}
	return ValidateURL(r.URL)
}

// ValidateURL checks that s is an absolute http(s) URL.
func ValidateURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return output.New(output.CodeConfig, "expected an HTTP(S) endpoint without userinfo, query or fragment")
	}
	return nil
}

// MaskKey shows only the last four characters of a key.
func MaskKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return "****"
	}
	return "****" + key[len(key)-4:]
}
