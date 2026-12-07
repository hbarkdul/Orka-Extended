package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Config lives at $XDG_CONFIG_HOME/orkaee/config.json (default ~/.config/orkaee).
type Config struct {
	// Which CLI to delegate to: "auto" (default), "orka" or "orka3".
	// auto = orka 4.0+ if installed, else orka3. orka < 3.0 is never used.
	Backend string `json:"backend,omitempty"`
	// Explicit paths. Empty = look on PATH (skipping orkaee itself, so you can
	// alias orka3=orkaee or name this binary orka).
	OrkaPath  string `json:"orka_path,omitempty"`
	Orka3Path string `json:"orka3_path,omitempty"`

	Harbor HarborConfig `json:"harbor"`

	// Amazon ECR as the image registry (customers deploying straight from ECR).
	ECR *ECRConfig `json:"ecr,omitempty"`

	// User-registered overrides: "image list" -> script path.
	Overrides map[string]string `json:"overrides,omitempty"`

	// Built-in overrides can be switched off individually.
	DisabledBuiltins []string `json:"disabled_builtins,omitempty"`
}

type HarborConfig struct {
	URL      string   `json:"url,omitempty"`      // e.g. https://harbor.orkv10000036.app
	Username string   `json:"username,omitempty"` // optional explicit creds
	Password string   `json:"password,omitempty"` // prefer ORKAEE_HARBOR_PASSWORD
	Insecure bool     `json:"insecure,omitempty"` // skip TLS verify
	Projects []string `json:"projects,omitempty"` // limit to these projects
	CacheTTL string   `json:"cache_ttl,omitempty"`
	// Namespace in which `regcred add` stored the credential.
	// Defaults to the -n flag / orka-default.
	SecretNamespace string `json:"secret_namespace,omitempty"`
}

func (h HarborConfig) TTL() time.Duration {
	if d, err := time.ParseDuration(h.CacheTTL); err == nil {
		return d
	}
	return 60 * time.Second
}

func configDir() string {
	if d := os.Getenv("ORKAEE_CONFIG_DIR"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "orkaee")
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".config", "orkaee")
}

func cacheDir() string {
	if d := os.Getenv("ORKAEE_CACHE_DIR"); d != "" {
		return d
	}
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "orkaee")
	}
	return filepath.Join(os.TempDir(), "orkaee-cache")
}

func configPath() string { return filepath.Join(configDir(), "config.json") }

func loadConfig() (*Config, error) {
	c := &Config{Overrides: map[string]string{}}
	b, err := os.ReadFile(configPath())
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	if c.Overrides == nil {
		c.Overrides = map[string]string{}
	}
	return c, nil
}

func (c *Config) save() error {
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(configPath(), b, 0o600)
}

func (c *Config) builtinDisabled(name string) bool {
	for _, d := range c.DisabledBuiltins {
		if d == name {
			return true
		}
	}
	return false
}
