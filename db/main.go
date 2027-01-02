package db

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	// The driver open uses. Imported here so that no command can forget it; the
	// SQLite one comes with sqlite_placeholders.go.
	_ "github.com/lib/pq"
	migrate "github.com/rubenv/sql-migrate"
)

// DBConfig holds database connection configuration.
type DBConfig struct {
	Driver   string // "sqlite" or "postgres"
	DSN      string // Connection string
	Host     string // PostgreSQL host
	Port     int    // PostgreSQL port
	User     string // PostgreSQL user
	Password string // PostgreSQL password
	Database string // PostgreSQL database name
	SSLMode  string // PostgreSQL SSL mode
	// MaxOpenConns limits PostgreSQL connections; 0 means DefaultMaxOpenConns.
	MaxOpenConns int
}

// DefaultMaxOpenConns is half of what the shared connection pool gives this
// service for both its replicas. Callers wait for one, bounded by their context.
const DefaultMaxOpenConns = 5

// NewDB creates a new database connection with the legacy SQLite-only interface.
// Deprecated: Use NewDBWithConfig instead.
func NewDB(
	path string,
	migrationsPath string,
) (*sql.DB, error) {
	return NewDBWithConfig(DBConfig{
		Driver: "sqlite",
		DSN:    path,
	}, migrationsPath)
}

// NewDBWithConfig creates a new database connection with the given configuration.
func NewDBWithConfig(cfg DBConfig, migrationsPath string) (*sql.DB, error) {
	dbi, dialect, err := open(cfg)
	if err != nil {
		return nil, err
	}

	// Run migrations based on dialect
	migrationDir := migrationsPath
	if dialect == "postgres" {
		migrationDir = migrationsPath + "/postgres"
	}

	migrations := &migrate.FileMigrationSource{
		Dir: migrationDir,
	}
	before := countOwnerless(dbi)
	// A database may already hold changes of a newer version: after going back
	// to this one, or when an old pod restarts during a release. Without
	// IgnoreUnknown the server would refuse to start then. It is safe only as
	// long as migrations add and never drop or rename what a version before
	// them uses.
	_, err = migrate.MigrationSet{IgnoreUnknown: true}.Exec(dbi, dialect, migrations, migrate.Up)
	if err != nil {
		dbi.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}
	if after := countOwnerless(dbi); before != after {
		log.Printf("migrations: files without an owner: %d before, %d after", before, after)
	}

	return dbi, nil
}

// OpenDBWithConfig opens a database connection without running migrations,
// for tools that run beside a live server and must not change its schema.
func OpenDBWithConfig(cfg DBConfig) (*sql.DB, error) {
	dbi, _, err := open(cfg)
	return dbi, err
}

// countOwnerless counts files with no owner. It is 0 on a database that does
// not have the tables yet.
func countOwnerless(dbi *sql.DB) int64 {
	n, err := New(dbi).CountOwnerlessBlobs(context.Background())
	if err != nil {
		return 0
	}
	return n
}

// dsnValue quotes a value for a Postgres connection string. Unquoted, a
// password with a space ends early and the driver's error quotes the rest, and
// an empty value takes the next setting as its own.
func dsnValue(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

func open(cfg DBConfig) (*sql.DB, string, error) {
	var dbi *sql.DB
	var err error
	var dialect string

	switch cfg.Driver {
	case "postgres":
		dsn := cfg.DSN
		if dsn == "" {
			dsn = fmt.Sprintf(
				"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
				dsnValue(cfg.Host), cfg.Port, dsnValue(cfg.User), dsnValue(cfg.Password),
				dsnValue(cfg.Database), dsnValue(cfg.SSLMode),
			)
		}
		dbi, err = sql.Open("postgres", dsn)
		if err == nil {
			limit := cfg.MaxOpenConns
			if limit <= 0 {
				limit = DefaultMaxOpenConns
			}
			dbi.SetMaxOpenConns(limit)
			dbi.SetMaxIdleConns(min(limit, 5))
		}
		dialect = "postgres"

	case "sqlite", "":
		if dir := filepath.Dir(cfg.DSN); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return nil, "", fmt.Errorf("create database directory: %w", err)
			}
		}
		dbi, err = sql.Open(sqliteDriverName, cfg.DSN)
		dialect = "sqlite3"

	default:
		return nil, "", fmt.Errorf("unsupported database driver: %s", cfg.Driver)
	}

	if err != nil {
		return nil, "", fmt.Errorf("open database: %w", err)
	}
	return dbi, dialect, nil
}
