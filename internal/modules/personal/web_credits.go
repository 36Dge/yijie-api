package personal

import (
	"context"
	"errors"
	"time"

	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ReconcileWebCredits scans spendable personal ledgers. Imported archive
// scopes have their own receipt and transfer process.
func (s Store) ReconcileWebCredits(ctx context.Context) error {
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT o.scope
		FROM demo_credit_operations o JOIN personal_workspaces w ON w.credit_scope=o.scope
		WHERE o.receipt IS NULL AND o.id LIKE 'web:%' ORDER BY o.scope`)
	if err != nil {
		return err
	}
	scopes, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}

	var failures error
	for _, scope := range scopes {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := turncredits.ForExistingAccount(s.DB, scope).ReconcileWeb(attempt)
		cancel()
		if err != nil {
			failures = errors.Join(failures, err)
		}
	}
	return failures
}
