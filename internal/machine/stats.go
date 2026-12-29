package machine

import (
	"runtime"
	"time"
)

type Reading struct {
	AllocMB    float64 `json:"allocMB"`
	HeapInUse  float64 `json:"heapInUseMB"`
	SysMB      float64 `json:"sysMB"`
	NumGC      uint32  `json:"numGC"`
	Goroutines int     `json:"goroutines"`
	UptimeSec  int64   `json:"uptimeSec"`
}

var startedAt = time.Now()

func Read() Reading {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	const mb = 1024.0 * 1024.0
	return Reading{
		AllocMB:    float64(ms.Alloc) / mb,
		HeapInUse:  float64(ms.HeapInuse) / mb,
		SysMB:      float64(ms.Sys) / mb,
		NumGC:      ms.NumGC,
		Goroutines: runtime.NumGoroutine(),
		UptimeSec:  int64(time.Since(startedAt).Seconds()),
	}
}
