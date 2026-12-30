package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// PluginConfig holds raw JSON sections merged from `<worldDir>/openclaw.json`
// (`plugins.entries.kazusa.config`), `<worldDir>/package.json` (`kazusa.plugins.entries.kazusa.config`),
// optional `<worldDir>/kazusa.json` / `<dataDir>/kazusa.json`, and `KAZUSA_CONFIG_FILE`.
type PluginConfig struct {
	sections map[string]json.RawMessage
}

// LoadPluginConfig reads and merges per-world Kazusa plugin configuration overrides.
// Never returns nil; missing or malformed files are skipped gracefully.
func LoadPluginConfig(worldDir, dataDir string) *PluginConfig {
	pc := &PluginConfig{sections: make(map[string]json.RawMessage)}
	mergeOpenClaw := func(file string) {
		raw, err := os.ReadFile(file)
		if err != nil {
			return
		}
		var doc struct {
			Plugins struct {
				Entries struct {
					Kazusa struct {
						Config map[string]json.RawMessage `json:"config"`
					} `json:"kazusa"`
				} `json:"entries"`
			} `json:"plugins"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			pc.merge(doc.Plugins.Entries.Kazusa.Config)
		}
	}
	mergePackage := func(file string) {
		raw, err := os.ReadFile(file)
		if err != nil {
			return
		}
		var doc struct {
			Kazusa struct {
				Plugins struct {
					Entries struct {
						Kazusa struct {
							Config map[string]json.RawMessage `json:"config"`
						} `json:"kazusa"`
					} `json:"entries"`
				} `json:"plugins"`
			} `json:"kazusa"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			pc.merge(doc.Kazusa.Plugins.Entries.Kazusa.Config)
		}
	}
	mergeDirect := func(file string) {
		raw, err := os.ReadFile(file)
		if err != nil {
			return
		}
		var flat map[string]json.RawMessage
		if json.Unmarshal(raw, &flat) == nil {
			pc.merge(flat)
		}
	}

	if worldDir != "" {
		mergePackage(filepath.Join(worldDir, "package.json"))
		mergeOpenClaw(filepath.Join(worldDir, "openclaw.json"))
		mergeDirect(filepath.Join(worldDir, "kazusa.json"))
	}
	if dataDir != "" {
		mergeOpenClaw(filepath.Join(dataDir, "openclaw.json"))
		mergeDirect(filepath.Join(dataDir, "kazusa.json"))
	}
	if envFile := strings.TrimSpace(os.Getenv("KAZUSA_CONFIG_FILE")); envFile != "" {
		mergeOpenClaw(envFile)
		mergeDirect(envFile)
	}
	return pc
}

func (p *PluginConfig) merge(m map[string]json.RawMessage) {
	for k, v := range m {
		if len(v) == 0 || string(v) == "null" {
			continue
		}
		p.sections[k] = v
	}
}

// Decode unmarshals one top-level plugin config section (e.g. "models", "clock", "memory")
// onto `dst` (preserving pre-populated defaults for omitted fields).
func (p *PluginConfig) Decode(section string, dst any) bool {
	if p == nil || len(p.sections) == 0 {
		return false
	}
	raw, ok := p.sections[section]
	if !ok || len(raw) == 0 {
		return false
	}
	return json.Unmarshal(raw, dst) == nil
}
