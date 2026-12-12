package storage

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"sync"

	"github.com/mattn/go-sqlite3"
)

const (
	sqliteHardHeapLimit = 96 << 20
	sqliteSoftHeapLimit = 48 << 20

	storageSQLiteDriver = "ragd-sqlite3"
	// A negative cache_size is measured in KiB instead of database pages.
	sqliteCacheSize        = "-2048"
	sqliteConnectionMemory = `PRAGMA cache_size=` + sqliteCacheSize + `;
		PRAGMA mmap_size=0; PRAGMA temp_store=FILE; PRAGMA cache_spill=ON;`
	// temp_store and boolean cache_spill already apply to attached databases.
	sqliteStageMemory = `PRAGMA stage.cache_size=` + sqliteCacheSize + `; PRAGMA stage.mmap_size=0;`
)

// LimitSQLiteMemory bounds SQLite's native heap across the process. ragd calls
// it before opening any database files; importing storage or opening a Store
// in another binary does not change that process's heap limits.
func LimitSQLiteMemory(ctx context.Context) error {
	db, err := openSQLite(":memory:", 1)
	if err != nil {
		return err
	}
	defer db.Close()

	// The hard limit PRAGMA only tightens the limit and returns its effective
	// value. SQLite also lowers the soft limit to the hard one if necessary.
	var hard, soft int64
	// PRAGMA assignments take literals, not bind parameters. Both values are constants.
	setHard := "PRAGMA hard_heap_limit=" + strconv.Itoa(sqliteHardHeapLimit)
	if err := db.QueryRowContext(ctx, setHard).Scan(&hard); err != nil {
		return fmt.Errorf("set SQLite hard heap limit: %w", err)
	}
	if hard <= 0 || hard > sqliteHardHeapLimit {
		return fmt.Errorf("unexpected SQLite hard heap limit: %d", hard)
	}
	// Unlike hard_heap_limit, assigning soft_heap_limit can raise a limit.
	if err := db.QueryRowContext(ctx, "PRAGMA soft_heap_limit").Scan(&soft); err != nil {
		return fmt.Errorf("read SQLite soft heap limit: %w", err)
	}
	if soft == 0 || soft > sqliteSoftHeapLimit {
		setSoft := "PRAGMA soft_heap_limit=" + strconv.Itoa(sqliteSoftHeapLimit)
		if err := db.QueryRowContext(ctx, setSoft).Scan(&soft); err != nil {
			return fmt.Errorf("set SQLite soft heap limit: %w", err)
		}
	}
	if soft <= 0 || soft > sqliteSoftHeapLimit || soft > hard {
		return fmt.Errorf("unexpected SQLite soft heap limit: %d", soft)
	}
	return nil
}

// Only storage pools use this driver. The hook runs on every new physical
// connection, including replacements opened by database/sql after an error.
var registerStorageSQLite = sync.OnceFunc(func() {
	sql.Register(storageSQLiteDriver, &sqlite3.SQLiteDriver{
		ConnectHook: func(conn *sqlite3.SQLiteConn) error {
			_, err := conn.Exec(sqliteConnectionMemory, nil)
			return err
		},
	})
})

func openSQLite(dsn string, maxOpen int) (*sql.DB, error) {
	registerStorageSQLite()
	db, err := sql.Open(storageSQLiteDriver, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(1)
	return db, nil
}
