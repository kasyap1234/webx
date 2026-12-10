package index

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestMigrationWritesV1Backup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	seedV1(t, path)
	idx, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	idx.Close()

	bak, err := sql.Open("sqlite", path+".v1.bak")
	if err != nil {
		t.Fatal(err)
	}
	defer bak.Close()
	var pages, embeds int
	if err := bak.QueryRow(`SELECT count(*) FROM pages`).Scan(&pages); err != nil || pages != 3 {
		t.Fatalf("backup pages = %d, err %v (want pristine v1 rows)", pages, err)
	}
	if err := bak.QueryRow(`SELECT count(*) FROM embeds`).Scan(&embeds); err != nil || embeds != 2 {
		t.Fatalf("backup embeds = %d, err %v", embeds, err)
	}
	if _, err := os.Stat(path + ".v1.bak.tmp"); !os.IsNotExist(err) {
		t.Fatal("temp backup left behind")
	}
}

func TestMigrationKeepsExistingBackupAndSkipsFreshFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	seedV1(t, path)
	if err := os.WriteFile(path+".v1.bak", []byte("pristine"), 0o644); err != nil {
		t.Fatal(err)
	}
	idx, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	idx.Close()
	if b, _ := os.ReadFile(path + ".v1.bak"); string(b) != "pristine" {
		t.Fatalf("existing backup overwritten: %q", b)
	}

	fresh := filepath.Join(dir, "fresh.db")
	idx, err = Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	idx.Close()
	if _, err := os.Stat(fresh + ".v1.bak"); !os.IsNotExist(err) {
		t.Fatal("fresh index must not produce a v1 backup")
	}
}
