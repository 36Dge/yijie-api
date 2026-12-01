// Package rehearsal owns short-lived schemas in the fixed local account
// database. All migrations and product operations use an isolated search path.
package rehearsal

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Schema struct {
	Pool  *pgxpool.Pool
	admin *pgxpool.Pool
	name  string
}

func Create(ctx context.Context, dsn string) (_ *Schema, err error) {
	admin, err := personal.DedicatedPool(ctx, dsn)
	if err != nil {
		return nil, err
	}
	s := &Schema{admin: admin, name: "feat179_rehearsal_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{s.name}.Sanitize()); err != nil {
		admin.Close()
		return nil, err
	}
	defer func() {
		if err != nil {
			if cleanup := s.Close(); cleanup != nil {
				s.admin.Close()
				err = errors.Join(err, cleanup)
			}
		}
	}()
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("search_path", s.name)
	u.RawQuery = q.Encode()
	s.Pool, err = personal.DedicatedPool(ctx, u.String())
	if err != nil {
		return nil, err
	}
	var actual string
	if err = s.Pool.QueryRow(ctx, "SELECT current_schema()").Scan(&actual); err != nil || actual != s.name {
		return nil, errors.New("rehearsal schema ownership mismatch")
	}
	if err = personal.Migrate(ctx, u.String()); err != nil {
		return nil, err
	}
	return s, nil
}

// Close operates only on the namespace created by this instance. A second
// close is harmless. Never fall back to a different namespace on failure.
func (s *Schema) Close() error {
	if s.admin == nil {
		return nil
	}
	if s.Pool != nil {
		s.Pool.Close()
		s.Pool = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := s.admin.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{s.name}.Sanitize()+" CASCADE")
	if err != nil {
		return err
	}
	s.admin.Close()
	s.admin = nil
	return nil
}

// HasBeenReleased provides independent, content-free cleanup evidence.
func (s *Schema) HasBeenReleased(ctx context.Context, observer *pgxpool.Pool) (bool, error) {
	var released bool
	err := observer.QueryRow(ctx, "SELECT to_regnamespace($1) IS NULL", s.name).Scan(&released)
	return released, err
}
