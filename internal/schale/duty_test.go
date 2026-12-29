package schale

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSchaleDutyPlanAndStatus(t *testing.T) {
	world := t.TempDir()
	dir := filepath.Join(world, "shared", "schale")
	_ = os.MkdirAll(dir, 0o755)
	csv := "id,name,weight\nhina-sorasaki,Hina Sorasaki,0.5\nkazusa-kyouyama,Kazusa Kyouyama,0.5\n"
	if err := os.WriteFile(filepath.Join(dir, "roster.csv"), []byte(csv), 0o644); err != nil {
		t.Fatal(err)
	}
	noon := time.Date(2026, 12, 28, 13, 30, 0, 0, time.UTC).UnixMilli()
	st, ok := CurrentStatus(world, noon, 0)
	if !ok {
		t.Fatal("expected SCHALE status")
	}
	if st.Shift != "afternoon" || st.OnDuty == "" || st.OnDuty == "nobody" {
		t.Fatalf("unexpected status: %+v", st)
	}
	if !strings.Contains(st.Text, "On duty now (afternoon") {
		t.Fatalf("unexpected formatted text: %s", st.Text)
	}
}
