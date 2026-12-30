package recorder

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Recorder writes opt-in compressed research traces (`KAZUSA_RECORD=1`),
// mirroring kazusa-ref `recorder/recorder.ts`.
type Recorder struct {
	mu           sync.Mutex
	dir          string
	enabled      bool
	memorySeen   map[string]string
	blobsSeen    map[string]bool
	watchedRoots []MemoryRoot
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
	if !r.enabled || r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	sysHash := ""
	if systemPrompt != "" {
		sum := sha256.Sum256([]byte(systemPrompt))
		sysHash = hex.EncodeToString(sum[:])
		sysPath := filepath.Join(r.dir, "prompts", "system", sysHash+".txt.gz")
		if _, err := os.Stat(sysPath); err != nil {
			writeGzipFile(sysPath, []byte(systemPrompt))
		}
	}

	day := time.Now().UTC().Format("2006-01-02")
	logPath := filepath.Join(r.dir, "prompts", day+".jsonl.gz")
	rec := map[string]any{
		"simTime":    simTime,
		"agentId":    agentID,
		"runId":      runID,
		"purpose":    purpose,
		"systemHash": sysHash,
		"prompt":     prompt,
	}
	b, _ := json.Marshal(rec)
	appendGzipLine(logPath, append(b, '\n'))
}

func (r *Recorder) RecordCall(rec map[string]any) {
	if !r.enabled || r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b, _ := json.Marshal(rec)
	appendPlainLine(filepath.Join(r.dir, "calls.jsonl"), append(b, '\n'))
}

func (r *Recorder) RecordReply(rec map[string]any) {
	if !r.enabled || r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b, _ := json.Marshal(rec)
	appendPlainLine(filepath.Join(r.dir, "replies.jsonl"), append(b, '\n'))
}

func writeGzipFile(path string, data []byte) {
	f, err := os.Create(path)
	if err != nil {
		return
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	_, _ = gw.Write(data)
	_ = gw.Close()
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
