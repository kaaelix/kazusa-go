package memory

import "os"

// UndoSleepFileSnapshots restores preimage file states from a SleepRun (mirroring `sleep.ts` undo support).
func UndoSleepFileSnapshots(preimages map[string]*string) error {
	for filePath, prev := range preimages {
		if prev == nil {
			_ = os.Remove(filePath)
			continue
		}
		if err := ApplyOperation(filePath, func(_ string, _ bool) string { return *prev }); err != nil {
			return err
		}
	}
	return nil
}
