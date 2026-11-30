//go:build personalintegration

// Package personaltest creates a disposable schema only in the dedicated local
// account database. It neither uses the Demo DB nor provisions an OTP identity.
package personaltest

import (
	"context"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/url"
	"strings"
	"testing"
)

func Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	env, e := pl.Load()
	if e != nil {
		t.Fatal("isolated personal test environment required")
	}
	admin, e := personal.DedicatedPool(ctx, env.DSN)
	if e != nil {
		t.Fatal("dedicated database unavailable")
	}
	schema := "feat178_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ident := pgx.Identifier{schema}.Sanitize()
	if _, e = admin.Exec(ctx, "CREATE SCHEMA "+ident); e != nil {
		admin.Close()
		t.Fatal("create test schema")
	}
	t.Cleanup(func() {
		defer admin.Close()
		if _, e := admin.Exec(ctx, "DROP SCHEMA "+ident+" CASCADE"); e != nil {
			t.Error("cleanup isolated schema")
		}
	})
	u, e := url.Parse(env.DSN)
	if e != nil {
		t.Fatal("invalid database target")
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	if e = personal.Migrate(ctx, u.String()); e != nil {
		t.Fatal("migrate isolated test schema", e)
	}
	pool, e := personal.DedicatedPool(ctx, u.String())
	if e != nil {
		t.Fatal("open test schema")
	}
	t.Cleanup(pool.Close)
	var active string
	if pool.QueryRow(ctx, "SELECT current_schema()").Scan(&active) != nil || active != schema {
		t.Fatal("test schema isolation failed")
	}
	return pool
}
