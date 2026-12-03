// Package postgres connects to Postgres via pgxpool. *pgxpool.Pool is the
// only connection type exposed — Migrate needs a database/sql handle
// internally to satisfy golang-migrate's driver API, but that handle is
// opened from the pool, scoped to the function, and never returned.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"

	"github.com/manhrev/mkit/config"

	"github.com/exaring/otelpgx"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/cockroachdb"
	migratepgx "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// DefaultMigrationsPath is used by New when cfg.IsMigrateSchema is set.
const DefaultMigrationsPath = "migrations"

var validSchemaRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func validateSchema(schema string) error {
	if !validSchemaRe.MatchString(schema) {
		return fmt.Errorf("invalid schema %q: must match %s", schema, validSchemaRe.String())
	}
	return nil
}

func buildPoolConfig(cfg *config.Postgres) (*pgxpool.Config, error) {
	if cfg == nil || cfg.ConnectionParams == nil {
		return nil, fmt.Errorf("postgres: config is nil")
	}
	cp := cfg.ConnectionParams
	if cp.Schema != "" {
		if err := validateSchema(cp.Schema); err != nil {
			return nil, fmt.Errorf("postgres: %w", err)
		}
	}

	// Built via net/url (not raw Sprintf interpolation) so a password
	// containing special characters (space, @, :, ...) doesn't corrupt the
	// connection string.
	dsn := (&url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(cp.User, cp.Password),
		Host:     fmt.Sprintf("%s:%d", cp.Host, cp.Port),
		Path:     "/" + cp.DBName,
		RawQuery: url.Values{"sslmode": {cp.SSLMode}}.Encode(),
	}).String()

	poolConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres: unable to parse pool config: %w", err)
	}

	poolConfig.MaxConns = int32(cfg.MaxOpenConn)
	poolConfig.MinConns = int32(cfg.MaxIdleConn) // pgxpool has no direct MaxIdleConn analog; MinConns is the closest fit
	if cp.Schema != "" {
		poolConfig.ConnConfig.RuntimeParams["search_path"] = cp.Schema
	}

	// Safe unconditionally: when tracing is disabled, no TracerProvider is
	// ever registered, so otelpgx falls back to the global no-op provider
	// (negligible overhead), matching the otelhttp wiring in serve.go.
	poolConfig.ConnConfig.Tracer = otelpgx.NewTracer(otelpgx.WithDisableAcquireTracer())

	return poolConfig, nil
}

// New connects to Postgres via pgxpool and, if cfg.IsMigrateSchema is set,
// runs schema migrations before returning. With cfg.SkipPing it skips the
// startup ping (migrations still connect). When ConnectionParams.Schema is set,
// every connection sets search_path to it and migrations target that schema.
func New(ctx context.Context, appCfg *config.App, logger *slog.Logger) (*pgxpool.Pool, error) {
	cfg := appCfg.Postgres
	poolConfig, err := buildPoolConfig(cfg)
	if err != nil {
		return nil, err
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("postgres: failed to create connection pool: %w", err)
	}

	if !cfg.SkipPing {
		if err := pool.Ping(ctx); err != nil {
			pool.Close()
			return nil, fmt.Errorf("postgres: failed to connect: %w", err)
		}
	}

	if cfg.IsMigrateSchema {
		if err := MigrateSchema(ctx, pool, DefaultMigrationsPath, cfg.ConnectionParams.Schema, cfg.IsCockroach, logger); err != nil {
			pool.Close()
			return nil, fmt.Errorf("postgres: error migrating database: %w", err)
		}
	}

	return pool, nil
}

// Migrate runs schema migrations found under migrationsPath against pool using
// the connection's default schema. Kept for backwards compatibility; use
// MigrateSchema to target a specific schema.
func Migrate(pool *pgxpool.Pool, migrationsPath string, cockroach bool, logger *slog.Logger) error {
	return MigrateSchema(context.Background(), pool, migrationsPath, "", cockroach, logger)
}

// MigrateSchema runs schema migrations found under migrationsPath against pool.
// When schema is non-empty, it ensures the schema exists (CREATE SCHEMA IF NOT
// EXISTS) and stores golang-migrate's schema_migrations table inside it.
// cockroach picks the cockroachdb driver; its lock fails fast
// (database.ErrLocked) instead of waiting, and a crash mid-migration leaves the
// row in schema_lock until deleted by hand.
func MigrateSchema(ctx context.Context, pool *pgxpool.Pool, migrationsPath, schema string, cockroach bool, logger *slog.Logger) error {
	if schema != "" {
		if err := validateSchema(schema); err != nil {
			return fmt.Errorf("postgres: %w", err)
		}
	}

	logger.Info("postgres: running migrations", "path", migrationsPath, "schema", schema, "cockroach", cockroach)

	if schema != "" {
		if _, err := pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{schema}.Sanitize()); err != nil {
			return fmt.Errorf("postgres: ensure schema %q: %w", schema, err)
		}
	}

	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()

	var (
		driver database.Driver
		err    error
	)
	if cockroach {
		driver, err = cockroachdb.WithInstance(db, &cockroachdb.Config{})
	} else {
		driver, err = migratepgx.WithInstance(db, &migratepgx.Config{
			SchemaName: schema,
		})
	}
	if err != nil {
		return fmt.Errorf("postgres: init migrate driver: %w", err)
	}

	m, err := migrate.NewWithDatabaseInstance("file://"+migrationsPath, "postgres", driver)
	if err != nil {
		return fmt.Errorf("postgres: init migrate instance: %w", err)
	}

	if err := m.Up(); err != nil {
		if errors.Is(err, migrate.ErrNoChange) {
			logger.Info("postgres: no pending migrations")
		} else {
			// Release the driver's pooled conn, or pool.Close() blocks forever and hides err.
			m.Close()
			return fmt.Errorf("postgres: run migrations: %w", err)
		}
	} else {
		version, _, verErr := m.Version()
		if verErr != nil {
			logger.Info("postgres: migrations applied")
		} else {
			logger.Info("postgres: migrations applied", "version", version)
		}
	}

	srcErr, dbErr := m.Close()
	if srcErr != nil {
		return fmt.Errorf("postgres: close migration source: %w", srcErr)
	}
	if dbErr != nil {
		return fmt.Errorf("postgres: close migration db: %w", dbErr)
	}

	return nil
}
