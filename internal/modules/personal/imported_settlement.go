package personal

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	execwire "github.com/36Dge/yijie-api/internal/contracts/personalexecution"
	credits "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const SettlementIdentityPrefix = "spiffe://yijie.local/feat-179/settlement/"

func settlementSource(t *tls.ConnectionState) ([]byte, error) {
	if t == nil || len(t.VerifiedChains) == 0 || len(t.PeerCertificates) == 0 || len(t.PeerCertificates[0].URIs) != 1 {
		return nil, ErrDenied
	}
	uri := t.PeerCertificates[0].URIs[0].String()
	raw, ok := strings.CutPrefix(uri, SettlementIdentityPrefix)
	if !ok || len(raw) != 64 || raw != strings.ToLower(raw) {
		return nil, ErrDenied
	}
	key, e := hex.DecodeString(raw)
	if e != nil {
		return nil, ErrDenied
	}
	return key, nil
}

// ObserveReceipt reads the original operator's evidence, independently of the
// request that will settle it. Callers cannot supply prices or quantities.
func (r LedgerRehearsal) ObserveReceipt(ctx context.Context, claim uuid.UUID, operation, receipt string) (binding uuid.UUID, err error) {
	src, e := r.Source.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return uuid.Nil, e
	}
	defer src.Rollback(context.WithoutCancel(ctx))
	check, e := turncredits.ObserveArchive(ctx, src, r.SourceScope)
	if e != nil {
		return uuid.Nil, e
	}
	var original []byte
	var root uuid.UUID
	var tariff string
	e = src.QueryRow(ctx, `SELECT r.quantities,o.turn_id,o.tariff FROM demo_credit_receipts r JOIN demo_credit_operations o
		ON (o.scope,o.id,o.receipt)=(r.scope,r.operation,r.id)
		WHERE r.scope=$1 AND r.operation=$2 AND r.id=$3 AND NOT o.waived`, r.SourceScope, operation, receipt).Scan(&original, &root, &tariff)
	if e != nil {
		return uuid.Nil, missing(e)
	}
	err = pgx.BeginFunc(ctx, r.Destination.DB, func(tx pgx.Tx) error {
		if e := r.destinationScope(ctx, tx); e != nil {
			return e
		}
		e := tx.QueryRow(ctx, `SELECT b.binding_id FROM personal_credit_imports i JOIN personal_imported_operations b ON b.import_id=i.id
			JOIN demo_credit_operations o ON o.scope=i.archive_scope AND o.id=b.operation
			WHERE i.id=$1 AND i.source_key=$2 AND b.operation=$3 AND o.turn_id=$4 AND o.tariff=$5
			  AND i.published_revision IS NOT NULL`, claim, check.SourceKey, operation, root, tariff).Scan(&binding)
		if e != nil {
			return missing(e)
		}
		_, e = tx.Exec(ctx, `INSERT INTO personal_imported_receipts(binding_id,receipt,quantities) VALUES($1,$2,$3::jsonb)
			ON CONFLICT(binding_id,receipt) DO NOTHING`, binding, receipt, original)
		if e != nil {
			return e
		}
		var same bool
		e = tx.QueryRow(ctx, "SELECT quantities=$3::jsonb FROM personal_imported_receipts WHERE binding_id=$1 AND receipt=$2", binding, receipt, original).Scan(&same)
		if e == nil && !same {
			return ErrConflict
		}
		return e
	})
	if err != nil {
		return uuid.Nil, err
	}
	return binding, nil
}

func (s Store) settleImported(ctx context.Context, source []byte, binding uuid.UUID, receipt string, in execwire.ImportedReceipt) error {
	if raw, e := hex.DecodeString(receipt); e != nil || len(raw) != 32 || hex.EncodeToString(raw) != receipt || in.Lines == nil || len(in.Lines) > 32 {
		return ErrInvalid
	}
	lines := make([]credits.CreditLine, len(in.Lines))
	for i, line := range in.Lines {
		lines[i] = credits.CreditLine{Meter: line.Meter, Quantity: line.Quantity}
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].Meter < lines[j].Meter })
	encoded, e := json.Marshal(lines)
	if e != nil {
		return e
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var target, archive, tenant, claim uuid.UUID
		var operation string
		e := tx.QueryRow(ctx, `SELECT i.id,i.target_scope,i.archive_scope,i.tenant_id,b.operation
			FROM personal_imported_operations b JOIN personal_credit_imports i ON i.id=b.import_id
			WHERE b.binding_id=$1 AND i.source_key=$2 AND i.published_revision IS NOT NULL FOR UPDATE OF i`, binding, source).Scan(&claim, &target, &archive, &tenant, &operation)
		if e != nil {
			return missing(e)
		}
		var matches, applied bool
		e = tx.QueryRow(ctx, `SELECT quantities=$3::jsonb,applied FROM personal_imported_receipts
			WHERE binding_id=$1 AND receipt=$2 FOR UPDATE`, binding, receipt, encoded).Scan(&matches, &applied)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		if !matches {
			return ErrConflict
		}
		if applied {
			return nil
		}
		var targetBalance, targetRev, before, after int64
		e = tx.QueryRow(ctx, "SELECT balance,revision FROM demo_credit_accounts WHERE scope=$1 FOR UPDATE", target).Scan(&targetBalance, &targetRev)
		if e != nil {
			return e
		}
		e = tx.QueryRow(ctx, "SELECT balance FROM demo_credit_accounts WHERE scope=$1 FOR UPDATE", archive).Scan(&before)
		if e != nil {
			return e
		}
		e = turncredits.ForExistingAccount(s.DB, archive).ApplyArchivedReceipt(ctx, tx, operation, receipt, lines)
		if turncredits.NeedsReview(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		if e = tx.QueryRow(ctx, "SELECT balance FROM demo_credit_accounts WHERE scope=$1", archive).Scan(&after); e != nil {
			return e
		}
		delta := after - before
		if delta != 0 {
			next, e := appendTransfer(ctx, tx, target, targetBalance, targetRev, delta, "demo_receipt/"+binding.String()+"/"+receipt)
			if e != nil {
				return e
			}
			var posting uuid.UUID
			if e = tx.QueryRow(ctx, "SELECT posting_id FROM demo_credit_postings WHERE scope=$1 AND revision=$2", target, next).Scan(&posting); e != nil {
				return e
			}
			// These lines document the observed receipt. Other original operations
			// or a previous estimate can also contribute to the root's delta.
			if _, e = tx.Exec(ctx, "INSERT INTO personal_credit_posting_details VALUES($1,'partial')", posting); e != nil {
				return e
			}
			if _, e = tx.Exec(ctx, `INSERT INTO personal_credit_price_lines(posting_id,ordinal,tariff,meter,quantity,unit_nano_cny,basis)
				SELECT $1,row_number() OVER(ORDER BY l.meter),o.tariff,l.meter,l.quantity,l.unit_nano_cny,o.basis
				FROM demo_credit_lines l JOIN demo_credit_operations o ON o.scope=l.scope AND o.id=$3
				WHERE l.scope=$2 AND l.receipt=$4`, posting, archive, operation, receipt); e != nil {
				return e
			}
		}
		if _, e = tx.Exec(ctx, "UPDATE personal_imported_receipts SET applied=true,applied_delta=$3 WHERE binding_id=$1 AND receipt=$2", binding, receipt, delta); e != nil {
			return e
		}
		_, e = tx.Exec(ctx, `INSERT INTO audit_logs(tenant_id,actor_type,actor_id,action,resource_type,resource_key,request_id,outcome)
			VALUES($1,'service','imported-credit-settlement','personal_credit_import.receipt','credit_import',$2,$3,'success')`, tenant, claim.String(), receipt)
		return e
	})
}

func (s Store) importedReceiptHandler(w http.ResponseWriter, r *http.Request) {
	source, e := settlementSource(r.TLS)
	if e != nil {
		failure(w, e)
		return
	}
	binding, e := oneUUID([]string{r.PathValue("binding_id")})
	if e != nil {
		failure(w, e)
		return
	}
	var in execwire.ImportedReceipt
	if e = readJSON(w, r, &in); e == nil {
		e = s.settleImported(r.Context(), source, binding, r.PathValue("receipt"), in)
	}
	if e != nil {
		failure(w, e)
		return
	}
	respond(w, http.StatusNoContent, nil)
}
