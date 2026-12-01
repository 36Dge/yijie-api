//go:build personalintegration

// Package personaltest creates a disposable schema only in the dedicated local
// account database. It neither uses the Demo DB nor provisions an OTP identity.
package personaltest

import (
	"context"
	"testing"

	"github.com/36Dge/yijie-api/internal/modules/personal/rehearsal"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/jackc/pgx/v5/pgxpool"
)

func Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	env, err := pl.Load()
	if err != nil {
		t.Fatal("isolated personal test environment required")
	}
	s, err := rehearsal.Create(context.Background(), env.DSN)
	if err != nil {
		t.Fatal("prepare isolated personal schema", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error("cleanup isolated personal schema", err)
		}
	})
	return s.Pool
}
