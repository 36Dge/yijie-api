package personal

import (
	"context"
	"database/sql"
	"embed"
	"io/fs"

	"github.com/36Dge/yijie-api/internal/platform/migrations"
	"github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var ddl embed.FS

const DatabaseName = personallocal.DatabaseName

func DedicatedPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return personallocal.DedicatedPool(ctx, dsn)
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
	if _, err = p.Up(ctx); err != nil {
		return err
	}
	return backfillUsageRoots(ctx, pool)
}
