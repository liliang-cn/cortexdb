package main

import (
	"fmt"
	"math"
	"os"
	"strconv"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/sqldialect"
)

// walAutoCheckpointFromEnv sets SQLite's wal_autocheckpoint from
// CORTEXDB_WAL_AUTOCHECKPOINT, and returns the name the startup log prints
// (empty when the variable is unset and SQLite's default holds).
//
//   - unset: SQLite's default. The commit that takes the write-ahead log past
//     1000 pages (4 MB) folds it into the database and syncs the file.
//   - a whole number of pages, from 1 to 2147483647 (SQLite reads the
//     threshold as a 32-bit number, and a larger one as off): that threshold
//     instead.
//   - off: no commit folds the log. The store's periodic checkpoint (every 30
//     seconds) and Close do. For a server whose writes are many megabytes
//     each, on a disk where a sync is slow: the sync is then paid once per
//     period, not once per write. The log then holds a whole period of
//     writes, and a power cut can lose the commits of that period.
//
// SQLite only: a PostgreSQL store has no log of ours to fold, and the value
// is refused there rather than ignored, like any value this function does not
// know. Zero is not taken: SQLite reads it as off, and off is said in a word.
func walAutoCheckpointFromEnv(config cortexdb.Config) (cortexdb.Config, string, error) {
	value := os.Getenv("CORTEXDB_WAL_AUTOCHECKPOINT")
	if value == "" {
		return config, "", nil
	}
	if sqldialect.KindForDSN(config.Path) == sqldialect.Postgres {
		return config, "", fmt.Errorf("CORTEXDB_WAL_AUTOCHECKPOINT is for a SQLite store, not a PostgreSQL one")
	}
	if value == "off" {
		config.Resources.WALAutoCheckpointPages = -1
		return config, "off", nil
	}
	// A value that is not a number reads as 0, and a number written another
	// way than it prints ("+5", "007") does not print back: the tests below
	// refuse both, so Atoi's error has nothing left to say.
	pages, _ := strconv.Atoi(value)
	if pages < 1 || pages > math.MaxInt32 || strconv.Itoa(pages) != value {
		return config, "", fmt.Errorf("invalid CORTEXDB_WAL_AUTOCHECKPOINT %q: want off or a whole number of pages from 1 to %d", value, math.MaxInt32)
	}
	config.Resources.WALAutoCheckpointPages = pages
	return config, value, nil
}
