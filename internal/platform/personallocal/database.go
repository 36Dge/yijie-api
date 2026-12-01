package personallocal

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgxpool"
)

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
