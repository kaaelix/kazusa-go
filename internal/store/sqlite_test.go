package store

import (
	"path/filepath"
	"testing"
)

func TestStoreCRUDAndWALBackup(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "kazusa.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}

	if err := st.UpsertCharacter(Character{ID: "kazusa", Name: "Kazusa", Location: "cafe", Mood: "calm"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetAgentJSON("kazusa", "location", map[string]string{"placeId": "cafe"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetWorldJSON("meta", map[string]string{"name": "kivotos"}); err != nil {
		t.Fatal(err)
	}

	// BackupTo must capture uncheckpointed WAL writes cleanly into a standalone DB.
	backupPath := filepath.Join(dir, "saves", "snap.sqlite")
	if err := st.BackupTo(backupPath); err != nil {
		t.Fatalf("BackupTo failed: %v", err)
	}
	restored, err := Open(backupPath)
	if err != nil {
		t.Fatalf("open backup failed: %v", err)
	}
	defer restored.Close()

	chars, err := restored.ListCharacters()
	if err != nil || len(chars) != 1 || chars[0].ID != "kazusa" {
		t.Fatalf("expected kazusa in backup, got %+v err=%v", chars, err)
	}
	var loc map[string]string
	if !restored.GetAgentJSON("kazusa", "location", &loc) || loc["placeId"] != "cafe" {
		t.Fatalf("expected agent JSON preserved in backup, got %+v", loc)
	}
	var meta map[string]string
	if !restored.GetWorldJSON("meta", &meta) || meta["name"] != "kivotos" {
		t.Fatalf("expected world JSON preserved in backup, got %+v", meta)
	}
}
