package turncredits

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	identity "github.com/36Dge/yijie-api/internal/contracts/builtinweb"
	wire "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

//go:embed sql/daily-migration-inventory.sql
var dailyInventorySQL string

const MaxSafeHundredths int64 = 9_007_199_254_740_991

var ErrUnreconciled = errors.New("source credit evidence does not reconcile")

type ArchiveSnapshot struct {
	SourceKey []byte
	Digest    []byte
	Balance   int64
	Revision  int64
}

// ApplyArchivedReceipt can only confirm a known source operation. It never
// creates a turn, changes its original allocation or dispatches external work.
func (l *Ledger) ApplyArchivedReceipt(ctx context.Context, tx pgx.Tx, operation, receipt string, lines []wire.CreditLine) error {
	if !operationID(operation) || !hashed.MatchString(receipt) || len(lines) > 32 {
		return errConflict
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].Meter < lines[j].Meter })
	for i, line := range lines {
		if line.Quantity < 0 || line.Quantity > 1_000_000_000 || i > 0 && lines[i-1].Meter == line.Meter {
			return errConflict
		}
	}
	var root uuid.UUID
	var version string
	var eligible bool
	err := tx.QueryRow(ctx, `SELECT o.turn_id,o.tariff,t.started AND t.closed AND NOT o.waived
		AND (NOT t.orphan_child OR EXISTS(SELECT 1 FROM demo_credit_child_allocations c WHERE c.scope=t.scope AND c.child_id=t.id))
		FROM demo_credit_operations o JOIN demo_credit_turns t ON (t.scope,t.id)=(o.scope,o.turn_id)
		WHERE o.scope=$1 AND o.id=$2 FOR UPDATE OF o,t`, l.scope, operation).Scan(&root, &version, &eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return errConflict
	}
	event := wire.CreditEvent{Kind: wire.Confirm, Turn: root.String(), Operation: operation, Receipt: receipt, Version: version, Lines: lines}
	if err = l.confirm(ctx, tx, root, event); err != nil {
		return err
	}
	return l.settle(ctx, tx, root)
}

// ObserveArchive uses the same owner-scoped query as the read-only operator
// inventory. A missing source is never initialized.
func ObserveArchive(ctx context.Context, tx pgx.Tx, scope uuid.UUID) (ArchiveSnapshot, error) {
	var result ArchiveSnapshot
	if _, err := tx.Exec(ctx, "SET LOCAL TIME ZONE 'UTC'"); err != nil {
		return result, err
	}
	var raw []byte
	if err := tx.QueryRow(ctx, dailyInventorySQL, scope).Scan(&raw); err != nil {
		return result, err
	}
	var row struct {
		Identity string `json:"source_identity_digest"`
		Journal  string `json:"posting_digest"`
		Facts    string `json:"accounting_facts_digest"`
		Balance  int64  `json:"balance_hundredths"`
		Revision int64  `json:"revision"`
		Count    int64  `json:"posting_count"`
		Sum      int64  `json:"posting_sum_hundredths"`
		First    int64  `json:"first_revision"`
		Last     int64  `json:"last_revision"`
		Grants   int64  `json:"opening_grants"`
	}
	if json.Unmarshal(raw, &row) != nil || row.First != 1 || row.Grants != 1 || row.Revision < 1 || row.Revision > MaxSafeHundredths ||
		row.Last != row.Revision || row.Count != row.Revision || row.Sum != row.Balance || row.Balance < -MaxSafeHundredths || row.Balance > MaxSafeHundredths {
		return result, ErrUnreconciled
	}
	key, e1 := hex.DecodeString(row.Identity)
	journal, e2 := hex.DecodeString(row.Journal)
	facts, e3 := hex.DecodeString(row.Facts)
	if e1 != nil || e2 != nil || e3 != nil || len(key) != 32 || len(journal) != 32 || len(facts) != 32 {
		return result, ErrUnreconciled
	}
	digest := sha256.Sum256(append(journal, facts...))
	return ArchiveSnapshot{key, digest[:], row.Balance, row.Revision}, nil
}

// CopyArchive copies only accounting facts between two caller-owned transactions.
// Keeping the original turns and allocations in their own scope prevents pricing
// from mixing the source and receiver's timelines.
func CopyArchive(ctx context.Context, src, dst pgx.Tx, from, to uuid.UUID, source ArchiveSnapshot) error {
	if to == from || from == uuid.Nil || to == uuid.Nil {
		return ErrUnreconciled
	}
	_, err := dst.Exec(ctx, `INSERT INTO demo_credit_accounts(scope,owner_id,tenant_id,balance,revision)
		VALUES($1,$2,$3,$4,$5)`, to, identity.LocalOwnerID, identity.LocalTenantID, source.Balance, source.Revision)
	if err != nil {
		return err
	}
	for _, table := range []struct{ name, columns string }{
		{"demo_credit_postings", "posting_key,delta,revision"},
		{"demo_credit_turns", "id,started,closed,points,began_at_ms,ended_at_ms,orphan_child"},
		{"demo_credit_operations", "id,turn_id,tariff,receipt,opened_at,basis,waived,fallback_meter,fallback_quantity,fallback_after_ms"},
		{"demo_credit_receipts", "id,operation,quantities"},
		{"demo_credit_lines", "receipt,meter,quantity,unit_nano_cny"},
		{"demo_credit_command_links", "turn_id,command_id,physical_id"},
		{"demo_credit_child_allocations", "child_id,root_id,ordinal,points"},
	} {
		rows, err := src.Query(ctx, "SELECT $2::uuid,"+table.columns+" FROM "+table.name+" WHERE scope=$1", from, to)
		if err != nil {
			return err
		}
		columns := append([]string{"scope"}, strings.Split(table.columns, ",")...)
		_, err = dst.CopyFrom(ctx, pgx.Identifier{table.name}, columns, rows)
		rows.Close()
		if err != nil {
			return err
		}
	}
	copied, err := ObserveArchive(ctx, dst, to)
	if err != nil {
		return err
	}
	if copied.Balance != source.Balance || copied.Revision != source.Revision || !bytes.Equal(copied.Digest, source.Digest) {
		return ErrUnreconciled
	}
	return nil
}
