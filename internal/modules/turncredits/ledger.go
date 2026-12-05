package turncredits

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"

	identity "github.com/36Dge/yijie-api/internal/contracts/builtinweb"
	wire "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const initialGrant int64 = 1_000_000_000

var hashed = regexp.MustCompile("^[0-9a-f]{64}$")
var errConflict = errors.New("conflicting credit facts")

func NeedsReview(err error) bool {
	return errors.Is(err, errConflict) || errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errUnpriced)
}

type Ledger struct {
	db    *pgxpool.Pool
	scope uuid.UUID
}

// ForExistingAccount does not provision an account or grant Demo credit.
func ForExistingAccount(db *pgxpool.Pool, scope uuid.UUID) *Ledger {
	return &Ledger{db: db, scope: scope}
}

func New(ctx context.Context, db *pgxpool.Pool, scope uuid.UUID) (*Ledger, error) {
	if scope == uuid.Nil {
		return nil, errors.New("missing local credit scope")
	}
	l := &Ledger{db, scope}
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		tag, e := tx.Exec(ctx, "INSERT INTO demo_credit_accounts VALUES($1,$2,$3,$4,1) ON CONFLICT DO NOTHING", scope, identity.LocalOwnerID, identity.LocalTenantID, initialGrant)
		if e != nil || tag.RowsAffected() == 0 {
			return e
		}
		_, e = tx.Exec(ctx, "INSERT INTO demo_credit_postings VALUES($1,'initial_grant',$2,1)", scope, initialGrant)
		return e
	})
	return l, err
}

func (l *Ledger) View(ctx context.Context, turn string) (wire.CreditView, error) {
	var view wire.CreditView
	if turn != "" {
		if _, err := uuid.Parse(turn); err != nil {
			return view, err
		}
	}
	var exists bool
	err := l.db.QueryRow(ctx, `SELECT a.balance,a.revision,t.id IS NOT NULL,CASE WHEN NOT EXISTS(SELECT 1 FROM demo_credit_operations o WHERE o.scope=t.scope AND o.turn_id=t.id AND o.receipt IS NULL) THEN t.points END FROM demo_credit_accounts a
        LEFT JOIN demo_credit_turns t ON t.scope=a.scope AND t.id=NULLIF($2,'')::uuid AND NOT t.orphan_child WHERE a.scope=$1`, l.scope, turn).Scan(&view.BalanceHundredths, &view.Revision, &exists, &view.PointsHundredths)
	view.State = wire.Unmetered
	if exists {
		view.State = wire.Pending
	}
	if view.PointsHundredths != nil {
		view.State = wire.Settled
	}
	return view, err
}

// PendingOperations is only exposed on the worker's private pipe. The Host can
// still identify the source of old opaque operations in its local bindings.
func (l *Ledger) PendingOperations(ctx context.Context, after string) ([]wire.CreditPendingOperation, error) {
	if after != "" && !hashed.MatchString(after) {
		return nil, errConflict
	}
	rows, err := l.db.Query(ctx, `SELECT o.id, o.turn_id::text, o.tariff, t.closed FROM demo_credit_operations o
		JOIN demo_credit_turns t ON t.scope=o.scope AND t.id=o.turn_id
		WHERE o.scope=$1 AND o.receipt IS NULL
		AND o.fallback_meter IS NULL AND o.id > $2 AND o.id NOT LIKE 'web:%' ORDER BY o.id LIMIT 128`, l.scope, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []wire.CreditPendingOperation{}
	for rows.Next() {
		var op wire.CreditPendingOperation
		if err := rows.Scan(&op.Operation, &op.Turn, &op.Version, &op.Closed); err != nil {
			return nil, err
		}
		result = append(result, op)
	}
	return result, rows.Err()
}

func operationID(op string) bool {
	if hashed.MatchString(op) {
		return true
	}
	id, err := uuid.Parse(strings.TrimPrefix(op, "web:"))
	return err == nil && id != uuid.Nil && op == "web:"+id.String()
}
func reason(e wire.CreditEvent) string {
	if e.Basis == nil {
		return "supplier"
	}
	return *e.Basis
}

func (l *Ledger) Apply(ctx context.Context, e wire.CreditEvent) error {
	id, err := uuid.Parse(e.Turn)
	if err != nil || id == uuid.Nil || !e.Kind.Valid() {
		return errConflict
	}
	switch e.Kind {
	case wire.Start, wire.Close, wire.ChildStart, wire.ChildClose, wire.HistoricalRoot, wire.HistoricalChild:
		if e.Operation != "" {
			return errConflict
		}
	default:
		if !operationID(e.Operation) {
			return errConflict
		}
	}
	if e.Kind == wire.Open && tariffVersions[e.Version] == nil {
		return errUnpriced
	}
	if e.Kind == wire.Confirm || e.Kind == wire.Arm || e.Kind == wire.Estimate {
		if len(e.Lines) > 32 {
			return errConflict
		}
		sort.Slice(e.Lines, func(i, j int) bool { return e.Lines[i].Meter < e.Lines[j].Meter })
		for i, line := range e.Lines {
			if line.Quantity < 0 || line.Quantity > 1_000_000_000 || i > 0 && e.Lines[i-1].Meter == line.Meter {
				return errConflict
			}
		}
	} else if len(e.Lines) != 0 {
		return errConflict
	}
	if e.Kind == wire.Confirm {
		if !hashed.MatchString(e.Receipt) {
			return errConflict
		}
	} else if e.Receipt != "" {
		return errConflict
	}
	if (e.Kind == wire.CommandLink) != (e.RelatedOperation != nil) {
		return errConflict
	}
	return pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT 1 FROM demo_credit_accounts WHERE scope=$1 FOR UPDATE", l.scope); err != nil {
			return err
		}
		if e.Kind == wire.HistoricalRoot || e.Kind == wire.HistoricalChild {
			return l.historicalInterval(ctx, tx, id, e)
		}
		switch e.Kind {
		case wire.Start, wire.Close, wire.Open, wire.ChildStart, wire.ChildClose:
			if _, err := tx.Exec(ctx, "INSERT INTO demo_credit_turns(scope,id) VALUES($1,$2) ON CONFLICT DO NOTHING", l.scope, id); err != nil {
				return err
			}
		}
		switch e.Kind {
		case wire.Start, wire.Close, wire.ChildStart, wire.ChildClose:
			start := e.Kind == wire.Start || e.Kind == wire.ChildStart
			child := e.Kind == wire.ChildStart || e.Kind == wire.ChildClose
			_, err = tx.Exec(ctx, `UPDATE demo_credit_turns SET started=started OR $3,closed=closed OR NOT $3,
				orphan_child=orphan_child OR ($4 AND points IS NULL),
				began_at_ms=CASE WHEN $3 THEN LEAST(began_at_ms,COALESCE($5,(extract(epoch from clock_timestamp())*1000)::bigint)) ELSE began_at_ms END,
				ended_at_ms=CASE WHEN NOT $3 AND (ended_at_ms IS NULL OR $5 IS NOT NULL) THEN GREATEST(ended_at_ms,COALESCE($5,(extract(epoch from clock_timestamp())*1000)::bigint)) ELSE ended_at_ms END
				WHERE scope=$1 AND id=$2`, l.scope, id, start, child, e.AtMs)
		case wire.Open:
			var tagID string
			err = tx.QueryRow(ctx, `INSERT INTO demo_credit_operations(scope,id,turn_id,tariff,basis)
				VALUES($1,$2,$3,$4,$5)
				ON CONFLICT(scope,id) DO UPDATE SET id=excluded.id WHERE demo_credit_operations.turn_id=excluded.turn_id RETURNING id`, l.scope, e.Operation, id, e.Version, reason(e)).Scan(&tagID)
		case wire.Confirm:
			err = l.confirm(ctx, tx, id, e)
			if errors.Is(err, errConflict) {
				err = l.waive(ctx, tx, id, e.Operation, "conflicting_evidence")
			}
		case wire.Waive:
			switch reason(e) {
			case modelStreamDisconnected:
				err = l.observeModelDisconnect(ctx, tx, id, e.Operation)
			case "web_lost_response", "legacy_evidence_lost", "conflicting_evidence":
				if reason(e) == "web_lost_response" && !strings.HasPrefix(e.Operation, "web:") {
					return errConflict
				}
				err = l.waive(ctx, tx, id, e.Operation, reason(e))
			default:
				return errConflict
			}
		case wire.Arm:
			err = l.armMedia(ctx, tx, id, e)
		case wire.Estimate:
			err = l.estimate(ctx, tx, id, e)
		case wire.CommandLink:
			if !hashed.MatchString(e.Operation) || !operationID(*e.RelatedOperation) || e.Operation == *e.RelatedOperation {
				return errConflict
			}
			_, err = tx.Exec(ctx, `INSERT INTO demo_credit_command_links(scope,turn_id,command_id,physical_id) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, l.scope, id, e.Operation, *e.RelatedOperation)
		}
		if err != nil {
			return err
		}
		if e.Kind == wire.Start || e.Kind == wire.Close || e.Kind == wire.ChildStart || e.Kind == wire.ChildClose ||
			e.Kind == wire.Waive && reason(e) == modelStreamDisconnected {
			if _, err = l.closeDisconnectedModels(ctx, tx, id); err != nil {
				return err
			}
		}
		if e.Kind == wire.Close || e.Kind == wire.ChildClose || e.Kind == wire.Open && reason(e) == "commandExecution" {
			if err = l.closeOpaqueCommands(ctx, tx, id); err != nil {
				return err
			}
		}
		return l.settle(ctx, tx, id)
	})
}

func (l *Ledger) confirm(ctx context.Context, tx pgx.Tx, id uuid.UUID, e wire.CreditEvent) error {
	var previous *string
	var version, basis string
	var waived bool
	if err := tx.QueryRow(ctx, "SELECT receipt,tariff,basis,waived FROM demo_credit_operations WHERE scope=$1 AND id=$2 AND turn_id=$3", l.scope, e.Operation, id).Scan(&previous, &version, &basis, &waived); err != nil {
		return err
	}
	if waived {
		return nil
	}
	if previous != nil && *previous != e.Receipt && basis != "media_request_estimate" {
		return errConflict
	}
	if e.Lines == nil {
		e.Lines = []wire.CreditLine{}
	}
	quantities, err := json.Marshal(e.Lines)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, "INSERT INTO demo_credit_receipts VALUES($1,$2,$3,$4::jsonb) ON CONFLICT DO NOTHING", l.scope, e.Receipt, e.Operation, quantities)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var same bool
		var originalOp string
		var originalRoot uuid.UUID
		err = tx.QueryRow(ctx, `SELECT r.quantities=$3::jsonb,r.operation,o.turn_id FROM demo_credit_receipts r JOIN demo_credit_operations o ON o.scope=r.scope AND o.id=r.operation WHERE r.scope=$1 AND r.id=$2`, l.scope, e.Receipt, quantities).Scan(&same, &originalOp, &originalRoot)
		if err != nil {
			return err
		}
		if !same {
			if originalOp != e.Operation {
				if err = l.waive(ctx, tx, originalRoot, originalOp, "conflicting_evidence"); err != nil {
					return err
				}
				if originalRoot != id {
					if err = l.settle(ctx, tx, originalRoot); err != nil {
						return err
					}
				}
			}
			return errConflict
		}
	} else {
		for _, line := range e.Lines {
			price, err := unitPrice(version, line.Meter)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, "INSERT INTO demo_credit_lines VALUES($1,$2,$3,$4,$5)", l.scope, e.Receipt, line.Meter, line.Quantity, price); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(ctx, "UPDATE demo_credit_operations SET receipt=$3,basis=$4 WHERE scope=$1 AND id=$2", l.scope, e.Operation, e.Receipt, reason(e))
	return err
}
