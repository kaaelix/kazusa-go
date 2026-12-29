package machine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMachineReadAndWatch(t *testing.T) {
	cg := t.TempDir()
	_ = os.WriteFile(filepath.Join(cg, "memory.current"), []byte("1000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cg, "memory.max"), []byte("2000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cg, "memory.stat"), []byte("inactive_file 200\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cg, "cpu.max"), []byte("200000 100000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cg, "cpu.stat"), []byte("usage_usec 5000000\n"), 0o644)

	r := ReadMachine(cg, cg)
	if r.Memory == nil || r.Memory.Used != 800 || r.Memory.Limit != 2000 {
		t.Fatalf("unexpected memory reading: %+v", r.Memory)
	}
	if r.Processor == nil || r.Processor.Cores != 2 || r.Processor.Seconds != 5 {
		t.Fatalf("unexpected processor reading: %+v", r.Processor)
	}
	if r.Storage == nil || r.Storage.Limit <= 0 {
		t.Fatalf("expected storage reading: %+v", r.Storage)
	}

	w := NewMachineWatch()
	w.Add(0, MachineReading{Memory: &MemoryUsage{Used: 95, Limit: 100}})
	if cur := w.Current(); cur[0].IsLow {
		t.Fatalf("should not warn before full window")
	}
	w.Add(WindowMS, MachineReading{Memory: &MemoryUsage{Used: 95, Limit: 100}})
	if cur := w.Current(); !cur[0].IsLow {
		t.Fatalf("expected low warning at 95%% after window")
	}
	// Hysteresis: 87% stays low until below 85%.
	w.Add(WindowMS*2, MachineReading{Memory: &MemoryUsage{Used: 80, Limit: 100}})
	if cur := w.Current(); !cur[0].IsLow {
		t.Fatalf("expected hysteresis to keep low at avg 87.5%%: %+v", cur)
	}
	w.Add(WindowMS*3, MachineReading{Memory: &MemoryUsage{Used: 80, Limit: 100}})
	if cur := w.Current(); cur[0].IsLow {
		t.Fatalf("expected cleared below 85%%: %+v", cur)
	}
}
