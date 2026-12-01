package personal

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"regexp"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	perms "github.com/36Dge/yijie-api/internal/modules/authorization/domain"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// No network endpoint accepts a source scope, destination owner or transfer
// amount. This operator initially permits posting only in disposable schemas.
type LedgerRehearsal struct {
	Source      *pgxpool.Pool
	SourceScope uuid.UUID
	Destination Store
	operator    *OperatorCutover
}

type ImportCheckpoint struct {
	ID                uuid.UUID
	Net               int64
	OriginalRevision  int64
	TargetBefore      *int64
	PublishedRevision *int64
}

var rehearsalSchema = regexp.MustCompile(`^feat179_rehearsal_[a-f0-9]{32}$`)

func requireRehearsal(ctx context.Context, tx pgx.Tx) error {
	var database, schema string
	if err := tx.QueryRow(ctx, "SELECT current_database(),current_schema()").Scan(&database, &schema); err != nil {
		return err
	}
	if database != DatabaseName || !rehearsalSchema.MatchString(schema) {
		return ErrDenied
	}
	_, err := tx.Exec(ctx, "SET LOCAL search_path TO "+pgx.Identifier{schema}.Sanitize())
	return err
}

func (r LedgerRehearsal) Stage(ctx context.Context, owner wire.PersonalWorkspace, batch uuid.UUID) (ImportCheckpoint, error) {
	return r.checkpoint(ctx, owner, batch, false)
}

func (r LedgerRehearsal) Publish(ctx context.Context, owner wire.PersonalWorkspace, batch uuid.UUID) (ImportCheckpoint, error) {
	return r.checkpoint(ctx, owner, batch, true)
}

func (r LedgerRehearsal) checkpoint(ctx context.Context, owner wire.PersonalWorkspace, batch uuid.UUID, publish bool) (out ImportCheckpoint, err error) {
	if batch == uuid.Nil || owner.UserId == uuid.Nil || owner.TenantId == uuid.Nil || r.SourceScope == uuid.Nil {
		return out, ErrInvalid
	}
	if r.operator != nil && (r.operator.Owner != owner || r.operator.Run != batch || (publish && len(r.operator.Receipt) == 0)) {
		return out, ErrDenied
	}
	src, err := r.Source.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer src.Rollback(context.WithoutCancel(ctx))
	check, err := turncredits.ObserveArchive(ctx, src, r.SourceScope)
	if err != nil {
		return out, err
	}
	if r.operator != nil && !bytes.Equal(r.operator.SourceKey, check.SourceKey) {
		return out, ErrConflict
	}
	err = pgx.BeginFunc(ctx, r.Destination.DB, func(tx pgx.Tx) error {
		if e := r.destinationScope(ctx, tx); e != nil {
			return e
		}
		if _, e := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,179))", hex.EncodeToString(check.SourceKey)); e != nil {
			return e
		}
		target, balance, revision, e := lockAccount(ctx, tx, owner.UserId, owner.TenantId, perms.TaskRead)
		if e != nil {
			return e
		}
		var oldKey, oldDigest []byte
		var oldTarget uuid.UUID
		e = tx.QueryRow(ctx, `SELECT id,source_key,target_scope,facts_digest,source_net,source_revision,target_before,published_revision
			FROM personal_credit_imports WHERE source_scope=$1 OR target_scope=$2 LIMIT 1 FOR UPDATE`, r.SourceScope, target).
			Scan(&out.ID, &oldKey, &oldTarget, &oldDigest, &out.Net, &out.OriginalRevision, &out.TargetBefore, &out.PublishedRevision)
		switch {
		case errors.Is(e, pgx.ErrNoRows):
			if publish {
				return ErrMissing
			}
			archive := uuid.New()
			if e = turncredits.CopyArchive(ctx, src, tx, r.SourceScope, archive, check); e != nil {
				return e
			}
			if e = freezeArchivePrices(ctx, tx, archive); e != nil {
				return e
			}
			e = tx.QueryRow(ctx, `INSERT INTO personal_credit_imports(source_key,source_scope,first_batch,user_id,tenant_id,target_scope,archive_scope,source_revision,source_net,facts_digest)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`, check.SourceKey, r.SourceScope, batch, owner.UserId, owner.TenantId, target, archive, check.Revision, check.Balance, check.Digest).Scan(&out.ID)
			if e != nil {
				return e
			}
			out.Net, out.OriginalRevision = check.Balance, check.Revision
			if _, e = tx.Exec(ctx, `INSERT INTO personal_imported_operations(import_id,operation)
				SELECT $1,id FROM demo_credit_operations WHERE scope=$2`, out.ID, archive); e != nil {
				return e
			}
			return auditImport(ctx, tx, owner.TenantId, out.ID, batch, "staged")
		case e != nil:
			return e
		case oldTarget != target || !bytes.Equal(oldKey, check.SourceKey):
			return ErrConflict
		case out.PublishedRevision != nil:
			return nil
		case out.Net != check.Balance || out.OriginalRevision != check.Revision || !bytes.Equal(oldDigest, check.Digest):
			return ErrConflict
		case !publish:
			return nil
		}
		next, e := appendTransfer(ctx, tx, target, balance, revision, out.Net, "demo_import/"+out.ID.String())
		if e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, `UPDATE personal_credit_imports SET target_before=$2,published_revision=$3 WHERE id=$1`, out.ID, balance, next); e != nil {
			return e
		}
		if r.operator != nil {
			tag, err := tx.Exec(ctx, `UPDATE personal_daily_cutovers SET stage='published',component_receipt=$2::jsonb,published_at=clock_timestamp() WHERE run=$1 AND stage='staged'`, batch, r.operator.Receipt)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrConflict
			}
		}
		out.TargetBefore, out.PublishedRevision = &balance, &next
		return auditImport(ctx, tx, owner.TenantId, out.ID, batch, "published")
	})
	if err != nil {
		return ImportCheckpoint{}, err
	}
	return out, nil
}

// The caller holds the account row lock. The posting, claim and resulting
// revision are committed together, including zero or negative source balances.
func appendTransfer(ctx context.Context, tx pgx.Tx, scope uuid.UUID, balance, revision, delta int64, key string) (int64, error) {
	const limit = turncredits.MaxSafeHundredths
	if balance < -limit || balance > limit || delta < -limit || delta > limit || balance+delta < -limit || balance+delta > limit || revision >= limit {
		return 0, ErrConflict
	}
	var next int64
	err := tx.QueryRow(ctx, `UPDATE demo_credit_accounts SET balance=balance+$2,revision=revision+1
		WHERE scope=$1 AND balance=$3 AND revision=$4 RETURNING revision`, scope, delta, balance, revision).Scan(&next)
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, "INSERT INTO demo_credit_postings(scope,posting_key,delta,revision) VALUES($1,$2,$3,$4)", scope, key, delta, next)
	return next, err
}

func auditImport(ctx context.Context, tx pgx.Tx, tenant, source, batch uuid.UUID, phase string) error {
	_, err := tx.Exec(ctx, `INSERT INTO audit_logs(tenant_id,actor_type,actor_id,action,resource_type,resource_key,request_id,outcome)
		VALUES($1,'service','local-credit-operator',$2,'credit_import',$3,$4,'success')`, tenant, "personal_credit_import."+phase, source.String(), batch.String())
	return err
}
