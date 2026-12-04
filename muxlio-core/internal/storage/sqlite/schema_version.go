package sqlite

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

const schemaVersion = 1

func sqliteDSN(path, mode string) string {
	file := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	return file.String() + "?mode=" + mode + "&_pragma=busy_timeout(5000)"
}

func compatibleSchemaVersion(db interface{ QueryRow(string, ...any) *sql.Row }) (int, error) {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("read SQLite schema version: %w", err)
	}
	if version < 0 || version > schemaVersion {
		return 0, fmt.Errorf("SQLite schema version %d is incompatible with this release (supports 0–%d); use a compatible release or restore an explicit backup", version, schemaVersion)
	}
	return version, nil
}

// CurrentSchemaVersion returns the schema version that this release supports.
// Backups with a higher schema version cannot be restored by this release.
func CurrentSchemaVersion() int {
	return schemaVersion
}

// CheckCompatibility verifies an existing coordinator database without migrating
// it or opening a coordinator epoch. A missing database is valid for a fresh install.
func CheckCompatibility(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", sqliteDSN(path, "ro"))
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = compatibleSchemaVersion(db)
	return err
}
