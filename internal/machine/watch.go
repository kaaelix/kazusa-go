package machine

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

const (
	DefaultCgroup = "/sys/fs/cgroup"
	WindowMS      = int64(30 * 60_000)
	lowThreshold  = 0.9
	enoughThresh  = 0.85
	diskFilling   = 0.8
	roomyBytes    = 10.0 * (1 << 30)
)

type MemoryUsage struct {
	Used  float64 `json:"used"`
	Limit float64 `json:"limit"`
}

type ProcessorUsage struct {
	Seconds float64 `json:"seconds"`
	Cores   float64 `json:"cores"`
}

type StorageUsage struct {
	Used  float64 `json:"used"`
	Limit float64 `json:"limit"`
}

type MachineReading struct {
	Memory    *MemoryUsage    `json:"memory,omitempty"`
	Processor *ProcessorUsage `json:"processor,omitempty"`
	Storage   *StorageUsage   `json:"storage,omitempty"`
}

type MachineResource struct {
	Resource string  `json:"resource"` // "memory" | "storage" | "processor"
	Used     float64 `json:"used"`
	Limit    float64 `json:"limit"`
	IsLow    bool    `json:"isLow"`
}

func numberIn(text, key string) (float64, bool) {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + ` (\d+)$`)
	m := re.FindStringSubmatch(text)
	if len(m) != 2 {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readFileQuiet(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

// ReadMachine mirrors `readMachine` in kazusa-ref `machine/readings.ts` (Linux cgroup v2 + statfs).
func ReadMachine(folder, cgroup string) MachineReading {
	if cgroup == "" {
		cgroup = DefaultCgroup
	}
	var out MachineReading

	currentStr := strings.TrimSpace(readFileQuiet(filepath.Join(cgroup, "memory.current")))
	maxStr := strings.TrimSpace(readFileQuiet(filepath.Join(cgroup, "memory.max")))
	memStat := readFileQuiet(filepath.Join(cgroup, "memory.stat"))
	if cur, err := strconv.ParseFloat(currentStr, 64); err == nil {
		inactive, _ := numberIn(memStat, "inactive_file")
		used := cur - inactive
		var limit float64
		if maxStr == "max" {
			// Fallback to host MemTotal from /proc/meminfo matching `machine/readings.ts:44`.
			if mi := readFileQuiet("/proc/meminfo"); mi != "" {
				for _, line := range strings.Split(mi, "\n") {
					if strings.HasPrefix(line, "MemTotal:") {
						f := strings.Fields(line)
						if len(f) >= 2 {
							if kb, err := strconv.ParseFloat(f[1], 64); err == nil && kb > 0 {
								limit = kb * 1024
							}
						}
						break
					}
				}
			}
		} else if l, err := strconv.ParseFloat(maxStr, 64); err == nil {
			limit = l
		}
		if used >= 0 && limit > 0 {
			out.Memory = &MemoryUsage{Used: used, Limit: limit}
		}
	}

	cpuMax := strings.TrimSpace(readFileQuiet(filepath.Join(cgroup, "cpu.max")))
	cpuStat := readFileQuiet(filepath.Join(cgroup, "cpu.stat"))
	if cpuMax != "" {
		fields := strings.Fields(cpuMax)
		var cores float64
		if fields[0] == "max" {
			cores = float64(runtime.NumCPU())
		} else if len(fields) >= 2 {
			q, err1 := strconv.ParseFloat(fields[0], 64)
			p, err2 := strconv.ParseFloat(fields[1], 64)
			if err1 == nil && err2 == nil && p > 0 {
				cores = q / p
			}
		}
		if usec, ok := numberIn(cpuStat, "usage_usec"); ok && cores > 0 {
			out.Processor = &ProcessorUsage{Seconds: usec / 1e6, Cores: cores}
		}
	}

	var st syscall.Statfs_t
	if err := syscall.Statfs(folder, &st); err == nil && st.Blocks > 0 {
		bsize := float64(st.Bsize)
		used := float64(st.Blocks-st.Bfree) * bsize
		limit := float64(st.Blocks-st.Bfree+st.Bavail) * bsize
		out.Storage = &StorageUsage{Used: used, Limit: limit}
	}
	return out
}

type timedReading struct {
	at      int64
	reading MachineReading
}

// MachineWatch mirrors `createMachineWatch` in kazusa-ref `machine/watch.ts`.
type MachineWatch struct {
	mu        sync.Mutex
	readings  []timedReading
	resources []MachineResource
}

func NewMachineWatch() *MachineWatch {
	return &MachineWatch{}
}

func (w *MachineWatch) Add(at int64, reading MachineReading) {
	w.mu.Lock()
	defer w.mu.Unlock()
	start := -1
	for i := len(w.readings) - 1; i >= 0; i-- {
		if at-w.readings[i].at >= WindowMS {
			start = i
			break
		}
	}
	if start >= 0 {
		w.readings = append(append([]timedReading(nil), w.readings[start:]...), timedReading{at: at, reading: reading})
	} else {
		w.readings = append(w.readings, timedReading{at: at, reading: reading})
	}
	isMeasured := start >= 0

	wasLow := func(name string) bool {
		for _, r := range w.resources {
			if r.Resource == name && r.IsLow {
				return true
			}
		}
		return false
	}

	var next []MachineResource
	// Memory average across window.
	var memSum, memLimit float64
	memCount := 0
	for _, tr := range w.readings {
		if tr.reading.Memory != nil {
			memSum += tr.reading.Memory.Used
			memLimit = tr.reading.Memory.Limit
			memCount++
		}
	}
	if memCount > 0 && memLimit > 0 {
		used := memSum / float64(memCount)
		thresh := lowThreshold
		if wasLow("memory") {
			thresh = enoughThresh
		}
		next = append(next, MachineResource{
			Resource: "memory",
			Used:     used,
			Limit:    memLimit,
			IsLow:    isMeasured && used/memLimit >= thresh,
		})
	}

	// Storage latest reading.
	if last := w.readings[len(w.readings)-1].reading.Storage; last != nil && last.Limit > 0 {
		next = append(next, MachineResource{
			Resource: "storage",
			Used:     last.Used,
			Limit:    last.Limit,
			IsLow:    last.Used/last.Limit >= diskFilling && last.Limit-last.Used < roomyBytes,
		})
	}

	// Processor delta across window.
	if len(w.readings) >= 2 {
		first := w.readings[0]
		last := w.readings[len(w.readings)-1]
		if first.reading.Processor != nil && last.reading.Processor != nil && last.at != first.at && last.reading.Processor.Cores > 0 {
			used := (last.reading.Processor.Seconds - first.reading.Processor.Seconds) / (float64(last.at-first.at) / 1000.0)
			limit := last.reading.Processor.Cores
			thresh := lowThreshold
			if wasLow("processor") {
				thresh = enoughThresh
			}
			next = append(next, MachineResource{
				Resource: "processor",
				Used:     used,
				Limit:    limit,
				IsLow:    isMeasured && used/limit >= thresh,
			})
		}
	}
	w.resources = next
}

func (w *MachineWatch) Current() []MachineResource {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]MachineResource(nil), w.resources...)
}
