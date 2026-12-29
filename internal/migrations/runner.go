package migrations

import (
	"log"
	"sort"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

type Migration struct {
	ID  string
	Run func() (string, error)
}

type Record struct {
	At  int64  `json:"at"`
	Did string `json:"did,omitempty"`
}

// Run executes pending migrations in ID order, stopping on the first error (matching `migrations/index.ts`).
func Run(st *store.Store, list []Migration) error {
	var records map[string]Record
	if !st.GetWorldJSON("migrations", &records) || records == nil {
		records = make(map[string]Record)
	}
	sorted := append([]Migration(nil), list...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	for _, m := range sorted {
		if _, done := records[m.ID]; done {
			continue
		}
		did, err := m.Run()
		if err != nil {
			log.Printf("[migrations] %s failed: %v", m.ID, err)
			return err
		}
		records[m.ID] = Record{At: time.Now().UnixMilli(), Did: did}
		if err := st.SetWorldJSON("migrations", records); err != nil {
			return err
		}
		if did != "" {
			log.Printf("[migrations] %s: %s", m.ID, did)
		}
	}
	return nil
}
