package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/ownedcredential"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type receiverVerifier struct {
	inner    personal.Verifier
	receiver authn.Identity
}

func (v receiverVerifier) Verify(ctx context.Context, token string) (authn.Identity, error) {
	id, e := v.inner.Verify(ctx, token)
	if e != nil {
		return authn.Identity{}, e
	}
	if id != v.receiver {
		return authn.Identity{}, authn.ErrUnauthorized
	}
	return id, nil
}

type nativeObservation struct {
	Run      uuid.UUID `json:"run"`
	User     uuid.UUID `json:"user_id"`
	Tenant   uuid.UUID `json:"tenant_id"`
	Balance  int64     `json:"balance_hundredths"`
	Revision int64     `json:"revision"`
	Imported int       `json:"imported_rows"`
	Route    string    `json:"route"`
}

func verifiedReceiver(ctx context.Context, live *pgxpool.Pool, env pl.Environment, previous, decision uuid.UUID) (id authn.Identity, err error) {
	dir := filepath.Join(env.Home, "qualification", previous.String())
	if exact, e := filepath.EvalSymlinks(dir); e != nil || exact != dir {
		return id, personal.ErrDenied
	}
	raw, e := ownedcredential.ReadFile(filepath.Join(dir, "account-login.json"), 4096)
	if e != nil {
		return id, personal.ErrDenied
	}
	var proof nativeObservation
	if json.Unmarshal(raw, &proof) != nil || proof.Run != previous || proof.Route != "/chat" {
		return id, personal.ErrDenied
	}
	e = live.QueryRow(ctx, `SELECT i.issuer,i.subject FROM personal_workspaces w
		JOIN users u ON u.id=w.user_id AND u.status='active' JOIN tenants t ON t.id=w.tenant_id AND t.status='active'
		JOIN tenant_memberships m ON (m.user_id,m.tenant_id)=(w.user_id,w.tenant_id) AND m.status='active'
		JOIN user_identities i ON i.user_id=w.user_id AND i.issuer=$3 JOIN personal_phone_subjects s ON s.subject::text=i.subject
		JOIN personal_sms_recipient_grant_history g ON g.phone_key=s.phone_key AND g.id=$4 AND g.units>0
		JOIN personal_sms_identity_binding b ON b.campaign=g.campaign
		WHERE w.user_id=$1 AND w.tenant_id=$2`, proof.User, proof.Tenant, pl.Issuer, decision).Scan(&id.Issuer, &id.Subject)
	return id, e
}

func writeReceipt(dir, name string, value any) error {
	data, e := json.Marshal(value)
	if e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(data)
	if e == nil {
		e = f.Sync()
	}
	return errors.Join(e, f.Close())
}

func waitObservation(ctx context.Context, dir, name string, run uuid.UUID) (v nativeObservation, err error) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	path := filepath.Join(dir, name)
	for {
		if st, e := os.Lstat(path); e == nil && st.Size() != 0 {
			raw, e := ownedcredential.ReadFile(path, 4096)
			if e != nil {
				return v, e
			}
			if len(raw) > 0 && json.Unmarshal(raw, &v) == nil {
				if v.Run != run || v.User == uuid.Nil || v.Tenant == uuid.Nil {
					return v, personal.ErrInvalid
				}
				return v, nil
			}
		} else if e != nil && !errors.Is(e, os.ErrNotExist) {
			return v, e
		}
		select {
		case <-ctx.Done():
			return v, ctx.Err()
		case <-tick.C:
		}
	}
}

func verifyLedgerSource(ctx context.Context, source *pgxpool.Pool, scope uuid.UUID) error {
	return pgx.BeginTxFunc(ctx, source, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		_, err := turncredits.ObserveArchive(ctx, tx, scope)
		return err
	})
}

func nativeLedgerTransition(ctx context.Context, scratch, src *pgxpool.Pool, scope uuid.UUID, receiver authn.Identity, run uuid.UUID, dir string) error {
	first, err := waitObservation(ctx, dir, "ledger-initial.json", run)
	if err != nil {
		return err
	}
	var owner wire.PersonalWorkspace
	err = scratch.QueryRow(ctx, `SELECT w.user_id,w.tenant_id FROM personal_workspaces w JOIN user_identities i ON i.user_id=w.user_id
		WHERE i.issuer=$1 AND i.subject=$2`, receiver.Issuer, receiver.Subject).Scan(&owner.UserId, &owner.TenantId)
	if err != nil {
		return err
	}
	if owner.UserId != first.User || owner.TenantId != first.Tenant || first.Balance != personal.SignupAwardHundredths || first.Revision != 1 || first.Imported != 0 {
		return personal.ErrConflict
	}
	r := personal.LedgerRehearsal{Source: src, SourceScope: scope, Destination: personal.Store{DB: scratch}}
	stage, err := r.Stage(ctx, owner, uuid.New())
	if err != nil {
		return err
	}
	if err = writeReceipt(dir, "ledger-staged.json", map[string]any{"run": run, "source_revision": stage.OriginalRevision}); err != nil {
		return err
	}
	observed, err := waitObservation(ctx, dir, "ledger-stage-read.json", run)
	if err != nil {
		return err
	}
	if observed != first {
		return personal.ErrConflict
	}
	published, err := r.Publish(ctx, owner, uuid.New())
	if err != nil {
		return err
	}
	repeat, err := r.Publish(ctx, owner, uuid.New())
	if err != nil {
		return err
	}
	if published.TargetBefore == nil || *published.TargetBefore != first.Balance || published.PublishedRevision == nil || repeat.PublishedRevision == nil || *published.PublishedRevision != *repeat.PublishedRevision || repeat.ID != stage.ID {
		return personal.ErrConflict
	}
	var postings, sends int
	err = scratch.QueryRow(ctx, `SELECT (SELECT count(*) FROM demo_credit_postings WHERE posting_key LIKE 'demo_import/%'),
		(SELECT count(*) FROM personal_conversation_sends)`).Scan(&postings, &sends)
	if err != nil {
		return err
	}
	return writeReceipt(dir, "ledger-published.json", map[string]any{"run": run, "source_net": published.Net,
		"source_revision": published.OriginalRevision, "target_before": *published.TargetBefore, "published_revision": *published.PublishedRevision,
		"replayed_revision": *repeat.PublishedRevision, "transfer_postings": postings, "conversation_sends": sends})
}
