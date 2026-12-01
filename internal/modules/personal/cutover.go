package personal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	accounts "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// These operations have no HTTP route. The operator must first verify the
// designated SMS identity, frozen source, complete asset manifest and consent.
type OperatorCutover struct {
	Run       uuid.UUID
	Owner     accounts.PersonalWorkspace
	SourceKey []byte
	Manifest  string
	Receipt   json.RawMessage
}

func (r LedgerRehearsal) AuthorizedCutover(ctx context.Context, grant OperatorCutover, workflows json.RawMessage) (LedgerRehearsal, error) {
	if grant.Run == uuid.Nil || grant.Owner.UserId == uuid.Nil || grant.Owner.TenantId == uuid.Nil || len(grant.SourceKey) != 32 || len(grant.Manifest) != 64 || r.SourceScope == uuid.Nil {
		return r, ErrInvalid
	}
	err := pgx.BeginFunc(ctx, r.Destination.DB, func(tx pgx.Tx) error {
		var public bool
		if e := tx.QueryRow(ctx, "SELECT current_database()=$1 AND current_schema()='public'", DatabaseName).Scan(&public); e != nil || !public {
			return ErrDenied
		}
		if len(workflows) > 0 {
			_, e := tx.Exec(ctx, `INSERT INTO personal_daily_cutovers(run,source_scope,source_key,user_id,tenant_id,manifest,stage,original_workflows)
         VALUES($1,$2,$3,$4,$5,$6,'staged',$7::jsonb) ON CONFLICT DO NOTHING`, grant.Run, r.SourceScope, grant.SourceKey, grant.Owner.UserId, grant.Owner.TenantId, grant.Manifest, workflows)
			if e != nil {
				return e
			}
		}
		return grant.check(ctx, tx, r.SourceScope)
	})
	if err != nil {
		return r, err
	}
	r.operator = &grant
	return r, nil
}
func (g OperatorCutover) check(ctx context.Context, tx pgx.Tx, scope uuid.UUID) error {
	var key []byte
	var user, tenant uuid.UUID
	var digest string
	e := tx.QueryRow(ctx, `SELECT source_key,user_id,tenant_id,manifest FROM personal_daily_cutovers WHERE run=$1 AND source_scope=$2 FOR UPDATE`, g.Run, scope).Scan(&key, &user, &tenant, &digest)
	if errors.Is(e, pgx.ErrNoRows) {
		return ErrMissing
	}
	if e != nil {
		return e
	}
	if !bytes.Equal(key, g.SourceKey) || user != g.Owner.UserId || tenant != g.Owner.TenantId || digest != g.Manifest {
		return ErrConflict
	}
	return nil
}
func (r LedgerRehearsal) destinationScope(ctx context.Context, tx pgx.Tx) error {
	if r.operator == nil {
		return requireRehearsal(ctx, tx)
	}
	var public bool
	if e := tx.QueryRow(ctx, "SELECT current_database()=$1 AND current_schema()='public'", DatabaseName).Scan(&public); e != nil || !public {
		return ErrDenied
	}
	return r.operator.check(ctx, tx, r.SourceScope)
}
