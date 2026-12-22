package assistant

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Config says which model to talk to and how the assistant behaves. The API key is never part of the client's own config:
// it is read, when needed, from the opencode config the user already keeps it in (or from a file or variable named there).
type Config struct {
	BaseURL   string
	APIKey    string
	Model     string
	Provider  string // the opencode provider the settings came from
	Proactive bool   // react to incidents without being asked
	Redact    bool   // mask the device part of MAC addresses before results leave the machine
	Enabled   bool
	Problem   string // why it is not usable, for the sidebar
}

// settings is the "assistant" section of the client config. Every field is optional.
type settings struct {
	Enabled         *bool  `json:"enabled"`
	Proactive       *bool  `json:"proactive"`
	Redact          bool   `json:"redact_macs"`
	OpencodeConfig  string `json:"opencode_config"`
	OpencodeProvide string `json:"opencode_provider"`
	Model           string `json:"model"`
	BaseURL         string `json:"base_url"`
	APIKeyFile      string `json:"api_key_file"`
	APIKeyEnv       string `json:"api_key_env"`
}

// LoadConfig resolves the configuration from the client's config document and the opencode config. It reads the files each
// time it is called, so a changed key or model applies to the next question.
func LoadConfig(client map[string]any, home string) Config {
	var s settings
	if raw, ok := client["assistant"]; ok {
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &s)
	}
	cfg := Config{Enabled: s.Enabled == nil || *s.Enabled, Proactive: s.Proactive == nil || *s.Proactive, Redact: s.Redact}
	if !cfg.Enabled {
		cfg.Problem = "the assistant is switched off in the client config (assistant.enabled)"
		return cfg
	}
	path := s.OpencodeConfig
	if path == "" {
		path = filepath.Join(home, ".config", "opencode", "config.json")
	}
	var oc struct {
		Model    string `json:"model"`
		Provider map[string]struct {
			Options struct {
				BaseURL string `json:"baseURL"`
				APIKey  string `json:"apiKey"`
			} `json:"options"`
		} `json:"provider"`
	}
	haveOC := false
	if raw, err := os.ReadFile(path); err == nil && json.Unmarshal(raw, &oc) == nil {
		haveOC = true
	}
	provider, model := s.OpencodeProvide, s.Model
	if provider == "" {
		if _, ok := oc.Provider["cpai"]; ok {
			provider = "cpai"
		} else if i := strings.Index(oc.Model, "/"); i > 0 {
			provider = oc.Model[:i]
		}
	}
	if model == "" {
		model = "qwen4-35b-a3b"
		if i := strings.Index(oc.Model, "/"); i > 0 && oc.Model[:i] == provider {
			model = oc.Model[i+1:]
		}
	}
	cfg.Provider, cfg.Model, cfg.BaseURL = provider, model, s.BaseURL
	if p, ok := oc.Provider[provider]; ok {
		if cfg.BaseURL == "" {
			cfg.BaseURL = p.Options.BaseURL
		}
		cfg.APIKey = p.Options.APIKey
	}
	if s.APIKeyFile != "" {
		if raw, err := os.ReadFile(s.APIKeyFile); err == nil {
			cfg.APIKey = strings.TrimSpace(string(raw))
		}
	}
	if s.APIKeyEnv != "" && os.Getenv(s.APIKeyEnv) != "" {
		cfg.APIKey = os.Getenv(s.APIKeyEnv)
	}
	switch {
	case cfg.BaseURL == "" || cfg.APIKey == "":
		if !haveOC {
			cfg.Problem = fmt.Sprintf("no model gateway is set up: %s was not found and the client config has no assistant section", path)
		} else {
			cfg.Problem = fmt.Sprintf("the opencode provider %q has no baseURL and apiKey", provider)
		}
	case !strings.HasPrefix(cfg.BaseURL, "https://") && !strings.HasPrefix(cfg.BaseURL, "http://127.0.0.1") && !strings.HasPrefix(cfg.BaseURL, "http://localhost"):
		cfg.Problem = "the gateway address must be https (the key and the network data would cross the network in clear)"
	}
	return cfg
}

// Ready reports whether the model can be called.
func (c Config) Ready() bool { return c.Enabled && c.Problem == "" }
