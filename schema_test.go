package main

import (
	"database/sql"
	"testing"
)

func TestInitializeSchemaPreservesExistingData(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	if err := initializeSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO ingredients(name_key,name) VALUES('rice','Rice')"); err != nil {
		t.Fatal(err)
	}
	if err := initializeSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("unexpected schema version: %d, %v", version, err)
	}
	for _, marker := range []string{"PRAGMA user_version=0", "PRAGMA user_version=99"} {
		if _, err := db.Exec(marker); err != nil {
			t.Fatal(err)
		}
		if err := initializeSchema(ctx, db); err == nil {
			t.Fatal("accepted an incompatible database")
		}
		var name string
		if err := db.QueryRow("SELECT name FROM ingredients WHERE name_key='rice'").Scan(&name); err != nil || name != "Rice" {
			t.Fatalf("catalog entry changed: %q, %v", name, err)
		}
	}
}
