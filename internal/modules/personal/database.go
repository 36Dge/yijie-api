package personal

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"io/fs"

	"github.com/36Dge/yijie-api/internal/platform/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var ddl embed.FS

const DatabaseName = "yijie_personal_178"

// DedicatedPool prevents both writing the Demo database and relying on libpq's
// ambient connection defaults when an operator configuration is incomplete.
func DedicatedPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || dsn == "" || cfg.ConnConfig.Host != "127.0.0.1" || cfg.ConnConfig.Port != 19432 ||
		cfg.ConnConfig.Database != DatabaseName || cfg.ConnConfig.User != "yijie_personal" || cfg.ConnConfig.Password == "" || len(cfg.ConnConfig.Fallbacks) != 0 {
		return nil, errors.New("invalid personal database target")
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, errors.New("personal database unavailable")
	}
	var name string
	if err = pool.QueryRow(ctx, "select current_database()").Scan(&name); err != nil || name != DatabaseName {
		pool.Close()
		return nil, errors.New("personal database identity unavailable")
	}
	return pool, nil
}

func Migrate(ctx context.Context, dsn string) error {
	pool, err := DedicatedPool(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err = migrations.Run(ctx, dsn, "up"); err != nil {
		return err
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	sqlFiles, err := fs.Sub(ddl, "migrations")
	if err != nil {
		return err
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, sqlFiles, goose.WithTableName("personal_schema_version"), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return err
	}
	_, err = p.Up(ctx)
	return err
}
