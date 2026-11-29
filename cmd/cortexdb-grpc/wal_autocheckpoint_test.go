package main

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func TestTheWALAutoCheckpointIsReadFromTheEnvironment(t *testing.T) {
	for _, tc := range []struct {
		value string
		pages int
		name  string
	}{
		{"", 0, ""},
		{"off", -1, "off"},
		{"1", 1, "1"},
		{"20000", 20000, "20000"},
		{"2147483647", 2147483647, "2147483647"},
	} {
		t.Setenv("CORTEXDB_WAL_AUTOCHECKPOINT", tc.value)
		config, name, err := walAutoCheckpointFromEnv(cortexdb.DefaultConfig("x.db"))
		if err != nil {
			t.Fatalf("%q: %v", tc.value, err)
		}
		if config.Resources.WALAutoCheckpointPages != tc.pages || name != tc.name {
			t.Fatalf("%q: pages %d, name %q, want %d and %q", tc.value, config.Resources.WALAutoCheckpointPages, name, tc.pages, tc.name)
		}
	}
}

// A value the server does not know is refused before the store is opened,
// like an unknown vector index: a typo must not leave the default in place
// unseen. Zero is refused too: in SQLite it means off, and off has its word.
// So is a number written another way than the log will print it, and one
// past the 32 bits SQLite reads, which it would take as off.
func TestAnUnknownWALAutoCheckpointIsRefused(t *testing.T) {
	t.Setenv("CORTEXDB_VECTOR_INDEX", "")
	t.Setenv("CORTEXDB_BINARY_OVERSAMPLE", "")
	for _, value := range []string{"0", "-1", "on", "1000 pages", "4MB", " off", "1e3", "99999999999999999999", "+5", "007", "OFF", "2147483648", "9223372036854775807"} {
		t.Setenv("CORTEXDB_WAL_AUTOCHECKPOINT", value)
		path := filepath.Join(t.TempDir(), "brain.db")
		db, err := openStore(path)
		if err == nil {
			_ = db.Close()
			t.Fatalf("%q: openStore accepted it", value)
		}
		if !strings.Contains(err.Error(), "CORTEXDB_WAL_AUTOCHECKPOINT") || !strings.Contains(err.Error(), "want off or a whole number") {
			t.Fatalf("%q: the refusal does not say what is wanted: %v", value, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%q: openStore created %s before refusing", value, path)
		}
	}
}

// PostgreSQL has no write-ahead log of ours to fold: the setting is refused
// there rather than ignored, before anything is dialled (nothing listens on
// port 1, so a refusal that came too late would fail on the connection
// instead). Unset, a PostgreSQL DSN is as before.
func TestTheWALAutoCheckpointIsForASQLiteStore(t *testing.T) {
	t.Setenv("CORTEXDB_VECTOR_INDEX", "")
	t.Setenv("CORTEXDB_BINARY_OVERSAMPLE", "")
	for _, dsn := range []string{
		"postgres://cortex@127.0.0.1:1/brain?sslmode=disable",
		"postgresql://cortex@127.0.0.1:1/brain?sslmode=disable",
		"host=127.0.0.1 port=1 dbname=brain sslmode=disable",
	} {
		for _, value := range []string{"off", "20000"} {
			t.Setenv("CORTEXDB_WAL_AUTOCHECKPOINT", value)
			if _, err := openStore(dsn); err == nil || !strings.Contains(err.Error(), "CORTEXDB_WAL_AUTOCHECKPOINT is for a SQLite store") {
				t.Fatalf("%s on %q: err %v, want a refusal naming SQLite", value, dsn, err)
			}
		}
		t.Setenv("CORTEXDB_WAL_AUTOCHECKPOINT", "")
		if config, name, err := walAutoCheckpointFromEnv(cortexdb.DefaultConfig(dsn)); err != nil || name != "" || config.Resources.WALAutoCheckpointPages != 0 {
			t.Fatalf("unset on %q: %+v, %q, %v", dsn, config.Resources, name, err)
		}
	}
}

// The store the server opens has the setting on its connections, and the
// startup log names it; unset, the log says nothing and SQLite's default holds.
func TestTheServerOpensTheStoreWithTheWALAutoCheckpointItNames(t *testing.T) {
	t.Setenv("CORTEXDB_VECTOR_INDEX", "")
	t.Setenv("CORTEXDB_BINARY_OVERSAMPLE", "")
	for _, tc := range []struct {
		value  string
		pragma int
		logged string
	}{
		{"", 1000, ""},
		{"off", 0, "wal autocheckpoint: off"},
		{"20000", 20000, "wal autocheckpoint: 20000"},
	} {
		t.Setenv("CORTEXDB_WAL_AUTOCHECKPOINT", tc.value)
		var out bytes.Buffer
		before := log.Writer()
		log.SetOutput(&out)
		db, err := openStore(filepath.Join(t.TempDir(), "brain.db"))
		log.SetOutput(before)
		if err != nil {
			t.Fatalf("%q: %v", tc.value, err)
		}
		var got int
		if err := db.SQL().QueryRowContext(context.Background(), "PRAGMA wal_autocheckpoint").Scan(&got); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		if got != tc.pragma {
			t.Errorf("%q: wal_autocheckpoint is %d, want %d", tc.value, got, tc.pragma)
		}
		if tc.logged == "" && strings.Contains(out.String(), "wal autocheckpoint") {
			t.Errorf("unset: the log names a setting: %s", out.String())
		}
		if tc.logged != "" && !strings.Contains(out.String(), tc.logged) {
			t.Errorf("%q: the log lacks %q: %s", tc.value, tc.logged, out.String())
		}
	}
}
