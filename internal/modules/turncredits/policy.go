package turncredits

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	wire "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const modelStreamDisconnected = "model_stream_disconnected"

// A disconnect is evidence about one physical request. It may arrive before
// or after the turn closes. A supplier receipt already held is never reversed.
func (l *Ledger) observeModelDisconnect(ctx context.Context, tx pgx.Tx, turn uuid.UUID, op string) error {
	var basis string
	var receipt *string
	if err := tx.QueryRow(ctx, `SELECT basis,receipt FROM demo_credit_operations
		WHERE scope=$1 AND turn_id=$2 AND id=$3`, l.scope, turn, op).Scan(&basis, &receipt); err != nil {
		return err
	}
	if receipt != nil {
		return nil
	}
	if basis == modelStreamDisconnected {
		return nil
	}
	if provider, ok := strings.CutPrefix(basis, "model."); !ok || provider == "" {
		return errConflict
	}
	_, err := tx.Exec(ctx, `UPDATE demo_credit_operations SET basis=$4
		WHERE scope=$1 AND turn_id=$2 AND id=$3 AND receipt IS NULL`, l.scope, turn, op, modelStreamDisconnected)
	return err
}

func (l *Ledger) closeDisconnectedModels(ctx context.Context, tx pgx.Tx, turn uuid.UUID) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT o.id FROM demo_credit_operations o
		JOIN demo_credit_turns t ON t.scope=o.scope AND t.id=o.turn_id
		WHERE o.scope=$1 AND o.turn_id=$2 AND t.started AND t.closed
		  AND o.basis=$3 AND o.receipt IS NULL ORDER BY o.id`, l.scope, turn, modelStreamDisconnected)
	if err != nil {
		return false, err
	}
	ops, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	for _, op := range ops {
		if err := l.waive(ctx, tx, turn, op, modelStreamDisconnected); err != nil {
			return false, err
		}
	}
	return len(ops) > 0, nil
}

// A native start is sufficient for the opaque-item tariff when its turn
// closes without item/completed. A later local/declined fact can release it.
func (l *Ledger) closeOpaqueCommands(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	rows, err := tx.Query(ctx, `SELECT o.id FROM demo_credit_operations o JOIN demo_credit_turns t ON t.scope=o.scope AND t.id=o.turn_id
		WHERE o.scope=$1 AND o.turn_id=$2 AND t.closed AND o.basis='commandExecution' AND o.receipt IS NULL ORDER BY o.id`, l.scope, id)
	if err != nil {
		return err
	}
	ops, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	basis := "fixed_command"
	for _, op := range ops {
		receipt := fmt.Sprintf("%x", sha256.Sum256([]byte("unknown-command\x00"+op+"\x00")))
		if err = l.confirm(ctx, tx, id, wire.CreditEvent{Kind: wire.Confirm, Operation: op, Receipt: receipt, Basis: &basis, Lines: []wire.CreditLine{{Meter: commandMeter, Quantity: 1}}}); err != nil {
			return err
		}
	}
	return nil
}

// An estimate is armed at the physical HTTP write, never on UI admission.
func (l *Ledger) armMedia(ctx context.Context, tx pgx.Tx, turn uuid.UUID, e wire.CreditEvent) error {
	if len(e.Lines) != 1 || e.AtMs == nil || *e.AtMs <= 0 {
		return errConflict
	}
	line := e.Lines[0]
	image := strings.HasPrefix(line.Meter, "ark.seedream5.output.") && line.Quantity == 1
	video := strings.HasPrefix(line.Meter, "ark.seedance25.") && strings.HasSuffix(line.Meter, ".text") && line.Quantity > 0
	if !image && !video {
		return errConflict
	}
	if _, err := unitPrice(e.Version, line.Meter); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE demo_credit_operations SET fallback_meter=$4,fallback_quantity=$5,
		fallback_after_ms=COALESCE(fallback_after_ms,$6) WHERE scope=$1 AND id=$2 AND turn_id=$3
		AND (fallback_meter IS NULL OR (fallback_meter=$4 AND fallback_quantity=$5))`,
		l.scope, e.Operation, turn, line.Meter, line.Quantity, *e.AtMs)
	if err == nil && tag.RowsAffected() != 1 {
		return errConflict
	}
	return err
}
func (l *Ledger) estimate(ctx context.Context, tx pgx.Tx, turn uuid.UUID, e wire.CreditEvent) error {
	op := e.Operation
	var receipt, meter *string
	var quantity *int64
	var waived bool
	if err := tx.QueryRow(ctx, "SELECT receipt,fallback_meter,fallback_quantity,waived FROM demo_credit_operations WHERE scope=$1 AND id=$2 AND turn_id=$3", l.scope, op, turn).Scan(&receipt, &meter, &quantity, &waived); err != nil {
		return err
	}
	if waived || receipt != nil {
		return nil
	}
	if meter == nil || quantity == nil {
		return errConflict
	}
	if len(e.Lines) > 0 {
		if len(e.Lines) != 1 || !strings.HasPrefix(*meter, "ark.seedance25.") || !strings.HasPrefix(e.Lines[0].Meter, "ark.seedance25.") || !strings.HasSuffix(e.Lines[0].Meter, ".text") {
			return errConflict
		}
		meter, quantity = &e.Lines[0].Meter, &e.Lines[0].Quantity
	}
	basis := "media_request_estimate"
	return l.confirm(ctx, tx, turn, wire.CreditEvent{Kind: wire.Confirm, Turn: turn.String(), Operation: op,
		Receipt: fmt.Sprintf("%x", sha256.Sum256([]byte("media-estimate/"+op))), Basis: &basis, Lines: []wire.CreditLine{{Meter: *meter, Quantity: *quantity}}})
}

func (l *Ledger) waive(ctx context.Context, tx pgx.Tx, turn uuid.UUID, op, basis string) error {
	var receipt *string
	var waived bool
	if err := tx.QueryRow(ctx, "SELECT receipt,waived FROM demo_credit_operations WHERE scope=$1 AND turn_id=$2 AND id=$3", l.scope, turn, op).Scan(&receipt, &waived); err != nil {
		return err
	}
	if waived {
		return nil
	}
	if receipt == nil {
		h := fmt.Sprintf("%x", sha256.Sum256([]byte(basis+"/"+op)))
		if err := l.confirm(ctx, tx, turn, wire.CreditEvent{Kind: wire.Confirm, Operation: op, Receipt: h, Basis: &basis}); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, "UPDATE demo_credit_operations SET waived=true,basis=$3 WHERE scope=$1 AND id=$2", l.scope, op, basis)
	return err
}

// Read only the currently accepted receipt, retaining prior evidence and postings.
func (l *Ledger) amount(ctx context.Context, tx pgx.Tx, id uuid.UUID) (int64, error) {
	var amount int64
	err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN meter=$3 THEN qty*10 ELSE ROUND(cost*1.5/1000000) END),0)::bigint FROM
		(SELECT x.meter,SUM(x.quantity::numeric) qty,SUM(x.quantity::numeric*x.unit_nano_cny) cost
		 FROM demo_credit_operations o JOIN demo_credit_receipts r ON r.scope=o.scope AND r.id=o.receipt AND r.operation=o.id
		 JOIN demo_credit_lines x ON x.scope=r.scope AND x.receipt=r.id
		 WHERE o.scope=$1 AND o.turn_id=$2 AND NOT o.waived AND (x.meter<>$3 OR NOT EXISTS(
		  SELECT 1 FROM demo_credit_command_links k JOIN demo_credit_operations physical ON physical.scope=k.scope AND (physical.id=k.physical_id OR physical.receipt=k.physical_id) AND physical.turn_id=k.turn_id
		  JOIN demo_credit_lines billed ON billed.scope=physical.scope AND billed.receipt=physical.receipt
		  WHERE k.scope=o.scope AND k.turn_id=o.turn_id AND k.command_id=o.id AND NOT physical.waived AND billed.quantity>0 AND billed.unit_nano_cny>0))
		 GROUP BY o.tariff,x.meter,x.unit_nano_cny) costs`, l.scope, id, commandMeter).Scan(&amount)
	return amount, err
}

func (l *Ledger) settle(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	var eligible, child bool
	var old *int64
	err := tx.QueryRow(ctx, `SELECT started AND closed AND EXISTS(SELECT 1 FROM demo_credit_operations WHERE scope=$1 AND turn_id=$2)
		AND NOT EXISTS(SELECT 1 FROM demo_credit_operations WHERE scope=$1 AND turn_id=$2 AND receipt IS NULL),orphan_child,points
		FROM demo_credit_turns WHERE scope=$1 AND id=$2`, l.scope, id).Scan(&eligible, &child, &old)
	if err != nil || !eligible {
		return err
	}
	amount, err := l.amount(ctx, tx, id)
	if err != nil {
		return err
	}
	if child {
		return l.allocateChild(ctx, tx, id, amount, old)
	}
	var shares int64
	if err = tx.QueryRow(ctx, "SELECT COALESCE(sum(points),0) FROM demo_credit_child_allocations WHERE scope=$1 AND root_id=$2", l.scope, id).Scan(&shares); err != nil {
		return err
	}
	return l.postRoot(ctx, tx, id, amount+shares, old)
}
func (l *Ledger) postRoot(ctx context.Context, tx pgx.Tx, id uuid.UUID, points int64, old *int64) error {
	delta := points
	key := id.String()
	if old != nil {
		delta -= *old
		if delta == 0 {
			return nil
		}
	}
	var revision int64
	if err := tx.QueryRow(ctx, "UPDATE demo_credit_accounts SET balance=balance-$2,revision=revision+1 WHERE scope=$1 RETURNING revision", l.scope, delta).Scan(&revision); err != nil {
		return err
	}
	if old != nil {
		key = fmt.Sprintf("adjust/%s/%d", id, revision)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO demo_credit_postings VALUES($1,$2,$3,$4)", l.scope, key, -delta, revision); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "UPDATE demo_credit_turns SET points=$3 WHERE scope=$1 AND id=$2", l.scope, id, points)
	return err
}

func (l *Ledger) historicalInterval(ctx context.Context, tx pgx.Tx, id uuid.UUID, e wire.CreditEvent) error {
	if e.AtMs == nil || e.UntilMs == nil || *e.AtMs <= 0 || *e.UntilMs < *e.AtMs {
		return errConflict
	}
	var old *int64
	var wasChild bool
	err := tx.QueryRow(ctx, "SELECT points,orphan_child FROM demo_credit_turns WHERE scope=$1 AND id=$2", l.scope, id).Scan(&old, &wasChild)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	child := e.Kind == wire.HistoricalChild
	// An older client could post a child as a standalone root. Transfer its
	// existing debit in this transaction. Preserve the original journal row.
	if child && !wasChild && old != nil {
		if err = l.postRoot(ctx, tx, id, 0, old); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "UPDATE demo_credit_turns SET points=NULL WHERE scope=$1 AND id=$2", l.scope, id); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE demo_credit_turns SET began_at_ms=$3,ended_at_ms=$4,
		started=true,closed=true,orphan_child=orphan_child OR $5 WHERE scope=$1 AND id=$2`, l.scope, id, *e.AtMs, *e.UntilMs, child)
	if err != nil {
		return err
	}
	waived, err := l.closeDisconnectedModels(ctx, tx, id)
	if err != nil {
		return err
	}
	if child || waived {
		return l.settle(ctx, tx, id)
	}
	return nil
}

func (l *Ledger) allocateChild(ctx context.Context, tx pgx.Tx, id uuid.UUID, amount int64, old *int64) error {
	if old != nil && *old == amount {
		return nil
	}
	// Freeze the recipient set after the first allocation so a replay or a
	// later price correction cannot redistribute costs to unrelated new turns.
	rows, err := tx.Query(ctx, `SELECT root_id FROM demo_credit_child_allocations WHERE scope=$1 AND child_id=$2 ORDER BY ordinal`, l.scope, id)
	if err != nil {
		return err
	}
	roots, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	if len(roots) == 0 {
		rows, err = tx.Query(ctx, `WITH distances AS (
		  SELECT r.id,r.began_at_ms, GREATEST(0::bigint,
		     r.began_at_ms-COALESCE(c.ended_at_ms,c.began_at_ms), c.began_at_ms-COALESCE(r.ended_at_ms,9223372036854775807)) distance
		  FROM demo_credit_turns r JOIN demo_credit_turns c ON c.scope=r.scope AND c.id=$2
		  WHERE r.scope=$1 AND r.started AND NOT r.orphan_child AND r.id<>c.id AND r.began_at_ms IS NOT NULL AND c.began_at_ms IS NOT NULL),
		  ranked AS (SELECT *,row_number() OVER(ORDER BY distance,began_at_ms,id) n FROM distances)
		  SELECT id FROM ranked WHERE distance=0 OR n=1 ORDER BY began_at_ms,id`, l.scope, id)
		if err != nil {
			return err
		}
		roots, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return err
		}
	}
	if len(roots) == 0 {
		return nil
	}
	n := int64(len(roots))
	for i, root := range roots {
		share := amount / n
		if int64(i) < amount%n {
			share++
		}
		if _, err = tx.Exec(ctx, `INSERT INTO demo_credit_child_allocations VALUES($1,$2,$3,$4,$5)
			ON CONFLICT(scope,child_id,root_id) DO UPDATE SET points=EXCLUDED.points`, l.scope, id, root, i, share); err != nil {
			return err
		}
		if err = l.settle(ctx, tx, root); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, "UPDATE demo_credit_turns SET points=$3 WHERE scope=$1 AND id=$2", l.scope, id, amount)
	return err
}

// Resume crash-interrupted media and completed unbound children from existing
// local facts. No supplier business request or bill lookup is made here.
func (l *Ledger) ReconcilePolicy(ctx context.Context) error {
	rows, err := l.db.Query(ctx, `SELECT turn_id::text,id FROM demo_credit_operations WHERE scope=$1 AND receipt IS NULL AND fallback_after_ms<=$2 ORDER BY fallback_after_ms,id LIMIT 128`, l.scope, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	type due struct{ Turn, Op string }
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[due])
	if err != nil {
		return err
	}
	for _, op := range items {
		if err = l.Apply(ctx, wire.CreditEvent{Kind: wire.Estimate, Turn: op.Turn, Operation: op.Op}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	rows, err = l.db.Query(ctx, `SELECT id FROM demo_credit_turns c WHERE scope=$1 AND orphan_child AND closed AND points IS NULL
		AND EXISTS(SELECT 1 FROM demo_credit_turns r WHERE r.scope=c.scope AND NOT r.orphan_child AND r.began_at_ms IS NOT NULL)
		AND NOT EXISTS(SELECT 1 FROM demo_credit_operations o WHERE o.scope=c.scope AND o.turn_id=c.id AND o.receipt IS NULL)
		ORDER BY began_at_ms,id LIMIT 128`, l.scope)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	for _, id := range ids {
		err = pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
			if _, e := tx.Exec(ctx, "SELECT 1 FROM demo_credit_accounts WHERE scope=$1 FOR UPDATE", l.scope); e != nil {
				return e
			}
			return l.settle(ctx, tx, id)
		})
		if err != nil {
			return err
		}
	}
	return nil
}
