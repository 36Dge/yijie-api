//go:build personalintegration

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
)

func TestCutoverResumeCommittedAccount(t *testing.T) {
	ctx := context.Background()
	src, dst := personaltest.Pool(t), personaltest.Pool(t)
	store := personal.Store{DB: dst}
	open := func() wire.PersonalWorkspace {
		t.Helper()
		ws, _, err := store.Open(ctx, authn.Identity{Issuer: "urn:yijie:local-review", Subject: uuid.NewString()})
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	receiver, other := open(), open()
	source := uuid.New()
	if _, err := turncredits.New(ctx, src, source); err != nil {
		t.Fatal(err)
	}
	transfer := personal.LedgerRehearsal{Source: src, SourceScope: source, Destination: store}
	stamp := cutoverStamp{Run: uuid.New(), User: receiver.UserId, Tenant: receiver.TenantId, Manifest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	claim, err := transfer.Stage(ctx, receiver, stamp.Run)
	if err != nil {
		t.Fatal(err)
	}
	var key []byte
	if err = dst.QueryRow(ctx, "SELECT source_key FROM personal_credit_imports WHERE id=$1", claim.ID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	binding := cutoverBinding{Run: stamp.Run, User: stamp.User, Tenant: stamp.Tenant, Source: hex.EncodeToString(key)}
	if _, err = dst.Exec(ctx, `INSERT INTO personal_daily_cutovers(run,source_scope,source_key,user_id,tenant_id,manifest,stage,original_workflows)
       VALUES($1,$2,$3,$4,$5,$6,'staged','{}')`, stamp.Run, source, key, stamp.User, stamp.Tenant, stamp.Manifest); err != nil {
		t.Fatal(err)
	}
	admit := func(ws wire.PersonalWorkspace) error {
		_, _, e := store.Admit(ctx, ws.UserId, ws.TenantId, uuid.New(), wire.SendIntent{HostInstanceId: uuid.New(), ConversationRef: uuid.New(), IntentRevision: uuid.New()})
		return e
	}
	if err = admit(receiver); !errors.Is(err, personal.ErrConflict) {
		t.Fatal("receiver should be in maintenance")
	}
	if err = admit(other); err != nil {
		t.Fatal("unrelated workspace blocked", err)
	}
	dir := t.TempDir()
	if found, err := restorePublishedReceipt(ctx, dst, dir, stamp, binding); found || err != nil {
		t.Fatal("unpublished receipt", err)
	}
	published, err := transfer.Publish(ctx, receiver, stamp.Run)
	if err != nil {
		t.Fatal(err)
	}
	// Fixture of the signed native acknowledgement in the isolated account schema.
	native := map[string]any{"run": stamp.Run, "user": stamp.User, "tenant": stamp.Tenant, "manifest": stamp.Manifest}
	if err = recordOnce(dir, "native-ready.json", native); err != nil {
		t.Fatal(err)
	}
	content, err := json.Marshal(native)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = dst.Exec(ctx, "UPDATE personal_daily_cutovers SET stage='published',component_receipt=$2,published_at=now() WHERE run=$1", stamp.Run, content); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		found, e := restorePublishedReceipt(ctx, dst, dir, stamp, binding)
		if !found || e != nil {
			t.Fatal("could not recover original commit", e)
		}
	}
	expected := map[string]any{"run": stamp.Run, "manifest": stamp.Manifest, "before": *published.TargetBefore, "after": *published.TargetBefore + published.Net, "delta": published.Net, "revision": *published.PublishedRevision}
	if err = existingStamp(dir, "published.json", expected); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = dst.QueryRow(ctx, "SELECT count(*) FROM demo_credit_postings WHERE posting_key LIKE 'demo_import/%'").Scan(&count); err != nil || count != 1 {
		t.Fatal("transfer count", count, err)
	}
	if err = admit(receiver); err != nil {
		t.Fatal("receiver should resume after publication", err)
	}
}
