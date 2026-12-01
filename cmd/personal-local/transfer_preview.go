package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"

	accounts "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/personal/rehearsal"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/ownedcredential"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The operator opts in for one protected plan. The normal account service
// authenticates the subject again; request data cannot select a source,
// balance, owner, destination, or schema. No planner credential goes to the UI.
func mountTransferPreview(ctx context.Context, mux *http.ServeMux, live *pgxpool.Pool, verifier personal.Verifier, env pl.Environment, run uuid.UUID) error {
	dir := filepath.Join(env.Home, "migrations", run.String())
	raw, e := ownedcredential.ReadFile(filepath.Join(dir, "binding.json"), 4096)
	if e != nil {
		return e
	}
	var binding cutoverBinding
	if json.Unmarshal(raw, &binding) != nil || binding.Run != run || run == uuid.Nil {
		return personal.ErrInvalid
	}
	receiver, e := verifiedReceiver(ctx, live, env, binding.Login, binding.Decision)
	if e != nil {
		return e
	}
	src, scope, e := dailyCreditSource(ctx)
	if e != nil {
		return e
	}
	src.Close()
	mux.HandleFunc("POST /v1/me/migration-preview", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		if r.ContentLength != 0 || len(r.URL.Query()) != 0 || len(r.Header.Values("Authorization")) != 1 || len(r.Header.Values("X-Yijie-Tenant-ID")) != 1 || r.Header.Get("X-Yijie-Tenant-ID") != binding.Tenant.String() {
			w.WriteHeader(403)
			return
		}
		token, e := authn.BearerToken(r.Header.Get("Authorization"))
		if e != nil {
			w.WriteHeader(401)
			return
		}
		id, e := verifier.Verify(r.Context(), token)
		if e != nil || id != receiver {
			w.WriteHeader(403)
			return
		}
		normal, err := (personal.Store{DB: live}).Credits(r.Context(), binding.User, binding.Tenant, nil)
		if err != nil {
			w.WriteHeader(403)
			return
		}
		report, err := previewForReceiver(r.Context(), env, receiver, scope, live)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		report["run"] = run
		report["actual_balance"] = normal.BalanceHundredths
		report["actual_revision"] = normal.Revision
		if err = recordOnce(dir, "signed-preview-api.json", report); err != nil {
			w.WriteHeader(409)
			return
		}
		_ = json.NewEncoder(w).Encode(report)
	})
	return nil
}
func previewForReceiver(ctx context.Context, env pl.Environment, id authn.Identity, scope uuid.UUID, observer *pgxpool.Pool) (_ map[string]any, err error) {
	src, actual, err := dailyCreditSource(ctx)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	if actual != scope {
		return nil, personal.ErrConflict
	}
	temp, err := rehearsal.Create(ctx, env.DSN)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, temp.Close()) }()
	store := personal.Store{DB: temp.Pool}
	owner, _, err := store.Open(ctx, id)
	if err != nil {
		return nil, err
	}
	other, _, err := store.Open(ctx, authn.Identity{Issuer: "urn:yijie:rehearsal", Subject: uuid.NewString()})
	if err != nil {
		return nil, err
	}
	migration := personal.LedgerRehearsal{Source: src, SourceScope: scope, Destination: store}
	stage, err := migration.Stage(ctx, owner, uuid.New())
	if err != nil {
		return nil, err
	}
	before, err := store.Credits(ctx, owner.UserId, owner.TenantId, nil)
	if err != nil {
		return nil, err
	}
	hidden, err := store.Postings(ctx, owner.UserId, owner.TenantId, "imported", 20, "")
	if err != nil || len(hidden.Items) != 0 {
		return nil, personal.ErrConflict
	}
	applied, err := migration.Publish(ctx, owner, uuid.New())
	if err != nil {
		return nil, err
	}
	repeat, err := migration.Publish(ctx, owner, uuid.New())
	if err != nil {
		return nil, err
	}
	after, err := store.Credits(ctx, owner.UserId, owner.TenantId, nil)
	if err != nil {
		return nil, err
	}
	book, err := store.Postings(ctx, owner.UserId, owner.TenantId, "account", 20, "")
	if err != nil {
		return nil, err
	}
	original, err := store.Postings(ctx, owner.UserId, owner.TenantId, "imported", 20, "")
	if err != nil {
		return nil, err
	}
	separate, err := store.Postings(ctx, other.UserId, other.TenantId, "imported", 20, "")
	if err != nil {
		return nil, err
	}
	otherBalance, err := store.Credits(ctx, other.UserId, other.TenantId, nil)
	if err != nil {
		return nil, err
	}
	var transfers, sends int
	err = temp.Pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM demo_credit_postings WHERE posting_key LIKE 'demo_import/%'),(SELECT count(*) FROM personal_conversation_sends)").Scan(&transfers, &sends)
	if err != nil {
		return nil, err
	}
	if len(separate.Items) != 0 || otherBalance.BalanceHundredths != 3000 || applied.PublishedRevision == nil || repeat.PublishedRevision == nil || applied.ID != stage.ID || repeat.ID != applied.ID || *repeat.PublishedRevision != *applied.PublishedRevision || before.BalanceHundredths+stage.Net != after.BalanceHundredths || len(book.Items) == 0 || book.Items[0].Kind != accounts.MigrationTransfer || book.Items[0].DeltaHundredths != stage.Net || len(original.Items) != int(min(stage.OriginalRevision, 20)) || transfers != 1 || sends != 0 {
		return nil, personal.ErrConflict
	}
	if err = temp.Close(); err != nil {
		return nil, err
	}
	ok, err := temp.HasBeenReleased(ctx, observer)
	if err != nil || !ok {
		return nil, personal.ErrConflict
	}
	return map[string]any{"source_net": stage.Net, "source_revision": stage.OriginalRevision, "opening": before.BalanceHundredths, "staged_rows": len(hidden.Items), "published": after.BalanceHundredths, "published_revision": after.Revision, "replay_revision": *repeat.PublishedRevision, "head": book.Items[0].Kind, "imported_first_page": len(original.Items), "transfers": transfers, "sends": sends, "other_rows": len(separate.Items), "released": ok}, nil
}
