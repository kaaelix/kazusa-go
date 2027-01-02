package recorder

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// PromptRecord mirrors `PromptRecord` in kazusa-ref `recorder/recorder.ts`.
type PromptRecord struct {
	SimTime         int64    `json:"simTime"`
	AgentID         string   `json:"agentId"`
	RunID           string   `json:"runId"`
	SessionKey      string   `json:"sessionKey,omitempty"`
	Purpose         string   `json:"purpose"`
	Provider        string   `json:"provider,omitempty"`
	Model           string   `json:"model,omitempty"`
	SystemPrompt    string   `json:"-"`
	Prompt          string   `json:"prompt"`
	HistoryMessages []any    `json:"historyMessages,omitempty"`
	Tools           []string `json:"tools,omitempty"`
	Turn            any      `json:"turn,omitempty"`
}

// PurposeOf mirrors `purposeOf` in kazusa-ref `recorder/register.ts`.
func PurposeOf(sessionKeys []string) string {
	for _, key := range sessionKeys {
		if len(key) > 0 && containsSubstr(key, ":chat:") {
			return "chat"
		}
	}
	for _, key := range sessionKeys {
		if len(key) >= 6 && key[len(key)-6:] == ":tasks" {
			return "task"
		}
	}
	return "idle"
}

func containsSubstr(s, sub string) bool {
	if len(sub) > len(s) {
		return false
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// Recorder writes opt-in compressed research traces (`KAZUSA_RECORD=1`),
// mirroring kazusa-ref `recorder/recorder.ts`.
type Recorder struct {
	mu           sync.Mutex
	dir          string
	enabled      bool
	memorySeen   map[string]string
	blobsSeen    map[string]bool
	watchedRoots []MemoryRoot
	simTimeFn    func() int64
	stopCh       chan struct{}
	closed       bool
}

func New(dir string, enabled bool) *Recorder {
	if enabled && dir != "" {
		_ = os.MkdirAll(filepath.Join(dir, "prompts", "system"), 0o755)
	}
	return &Recorder{dir: dir, enabled: enabled}
}

func (r *Recorder) Enabled() bool {
	return r != nil && r.enabled
}

func (r *Recorder) RecordPrompt(simTime int64, agentID, runID, purpose, systemPrompt, prompt string) {
	r.RecordPromptFull(PromptRecord{
		SimTime:      simTime,
		AgentID:      agentID,
		RunID:        runID,
		Purpose:      purpose,
		SystemPrompt: systemPrompt,
		Prompt:       prompt,
	})
}

// RecordPromptFull writes a complete prompt record matching `recorder.ts:226-247`.
func (r *Recorder) RecordPromptFull(pr PromptRecord) {
	if r == nil || !r.enabled || r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	sysHash := ""
	if pr.SystemPrompt != "" {
		sum := sha256.Sum256([]byte(pr.SystemPrompt))
		sysHash = hex.EncodeToString(sum[:])
		sysPath := filepath.Join(r.dir, "prompts", "system", sysHash+".txt.gz")
		if _, err := os.Stat(sysPath); err != nil {
			tmp := fmt.Sprintf("%s.%d.tmp", sysPath, os.Getpid())
			if werr := writeGzipFile(tmp, []byte(pr.SystemPrompt)); werr == nil {
				if rerr := os.Rename(tmp, sysPath); rerr != nil {
					_ = os.Remove(tmp)
				}
			} else {
				_ = os.Remove(tmp)
			}
		}
	}

	day := time.Now().UTC().Format("2006-01-02")
	logPath := filepath.Join(r.dir, "prompts", day+".jsonl.gz")
	rec := map[string]any{
		"wallTime": time.Now().UnixMilli(),
		"simTime":  pr.SimTime,
		"agentId":  pr.AgentID,
		"runId":    pr.RunID,
		"purpose":  pr.Purpose,
		"prompt":   pr.Prompt,
	}
	if pr.SessionKey != "" {
		rec["sessionKey"] = pr.SessionKey
	}
	if pr.Provider != "" {
		rec["provider"] = pr.Provider
	}
	if pr.Model != "" {
		rec["model"] = pr.Model
	}
	if sysHash != "" {
		rec["system"] = sysHash
		rec["systemHash"] = sysHash
	}
	if len(pr.HistoryMessages) > 0 {
		rec["historyMessages"] = pr.HistoryMessages
	}
	if len(pr.Tools) > 0 {
		rec["tools"] = pr.Tools
	}
	if pr.Turn != nil {
		rec["turn"] = pr.Turn
	}
	b, _ := json.Marshal(rec)
	appendGzipLine(logPath, append(b, '\n'))
}

func (r *Recorder) RecordCall(rec map[string]any) {
	if r == nil || !r.enabled || r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, has := rec["wallTime"]; !has {
		cp := make(map[string]any, len(rec)+1)
		for k, v := range rec {
			cp[k] = v
		}
		cp["wallTime"] = time.Now().UnixMilli()
		rec = cp
	}
	b, _ := json.Marshal(rec)
	appendPlainLine(filepath.Join(r.dir, "calls.jsonl"), append(b, '\n'))
}

func (r *Recorder) RecordReply(rec map[string]any) {
	if r == nil || !r.enabled || r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, has := rec["wallTime"]; !has {
		cp := make(map[string]any, len(rec)+1)
		for k, v := range rec {
			cp[k] = v
		}
		cp["wallTime"] = time.Now().UnixMilli()
		rec = cp
	}
	b, _ := json.Marshal(rec)
	appendPlainLine(filepath.Join(r.dir, "replies.jsonl"), append(b, '\n'))
}

func writeGzipFile(path string, data []byte) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	gw := gzip.NewWriter(f)
	if _, err := gw.Write(data); err != nil {
		_ = gw.Close()
		_ = f.Close()
		return err
	}
	if err := gw.Close(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func appendGzipLine(path string, line []byte) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	_, _ = gw.Write(line)
	_ = gw.Close()
}

func appendPlainLine(path string, line []byte) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(line)
}
