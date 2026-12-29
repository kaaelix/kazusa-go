package config

import (
	"os"
	"path/filepath"
	"strconv"
)

// Config holds runtime configuration for kazusa-go.
// Designed for low memory footprint (<259 MB RAM).
type Config struct {
	Port           string
	DataDir        string
	WebDir         string
	OwnerToken     string
	DefaultProv    string
	DefaultKey     string
	DefaultBaseURL string
	DefaultModel   string
	DiscordToken   string
	TTSBaseURL     string
	TTSAPIKey      string
	MaxConcurrent  int
}

func Load() Config {
	dataDir := envOr("KAZUSA_DATA_DIR", "./data")
	maxConc := 16
	if v := os.Getenv("KAZUSA_MAX_CONCURRENT_LLM"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxConc = n
		}
	}
	return Config{
		Port:          envOr("KAZUSA_PORT", "3000"),
		DataDir:       dataDir,
		WebDir:        envOr("KAZUSA_WEB_DIR", "./web"),
		OwnerToken:    os.Getenv("KAZUSA_OWNER_TOKEN"),
		DefaultProv:    envOr("KAZUSA_PROVIDER", "openrp"),
		DefaultKey:     os.Getenv("KAZUSA_PROVIDER_KEY"),
		DefaultBaseURL: os.Getenv("KAZUSA_BASE_URL"),
		DefaultModel:   os.Getenv("KAZUSA_DEFAULT_MODEL"),
		DiscordToken:   os.Getenv("DISCORD_TOKEN"),
		TTSBaseURL:    envOr("KAZUSA_TTS_URL", "http://127.0.0.1:8000"),
		TTSAPIKey:     os.Getenv("KAZUSA_TTS_KEY"),
		MaxConcurrent: maxConc,
	}
}

func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "kazusa.sqlite")
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
