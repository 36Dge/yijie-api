//go:build personalintegration

package personal_test

import (
	"context"
	"errors"
	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	worker "github.com/36Dge/yijie-api/internal/contracts/personalexecution"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
	"testing"
)

func TestPersonalDispatchRecovery(t *testing.T) {
	ctx := context.Background()
	s := personal.Store{DB: personaltest.Pool(t)}
	w, _, e := s.Open(ctx, authn.Identity{Issuer: "urn:yijie:component-test", Subject: uuid.NewString()})
	if e != nil {
		t.Fatal(e)
	}
	key, host := uuid.New(), uuid.New()
	intent := wire.SendIntent{ConversationRef: uuid.New(), HostInstanceId: host, IntentRevision: uuid.New()}
	send, created, e := s.Admit(ctx, w.UserId, w.TenantId, key, intent)
	if e != nil || !created {
		t.Fatal("first admission", e)
	}
	other := intent
	other.IntentRevision = uuid.New()
	if _, _, e = s.Admit(ctx, w.UserId, w.TenantId, key, other); !errors.Is(e, personal.ErrConflict) {
		t.Fatal("changed intent was accepted")
	}
	q, e := s.Claim(ctx, send.SendId, host)
	if e != nil || !q.AllowDispatch {
		t.Fatal("initial claim", e)
	}
	if e = s.Observe(ctx, send.SendId, host, worker.DispatchObservation{Outcome: "unknown"}); e != nil {
		t.Fatal(e)
	}
	q, e = s.Claim(ctx, send.SendId, host)
	if e != nil || q.AllowDispatch || q.State != "unknown" {
		t.Fatal("an ambiguous dispatch was reclaimed", e)
	}
	sendAgain, n, e := s.Admit(ctx, w.UserId, w.TenantId, key, intent)
	if e != nil || n || sendAgain.SendId != send.SendId || sendAgain.State != "unknown" {
		t.Fatal("durable admission not recovered", e)
	}
	thread, turn := uuid.New(), uuid.New()
	observed := worker.DispatchObservation{Outcome: "confirmed", ThreadId: &thread, TurnId: &turn}
	for range 2 {
		if e = s.Observe(ctx, send.SendId, host, observed); e != nil {
			t.Fatal(e)
		}
	}
	q, e = s.Claim(ctx, send.SendId, host)
	if e != nil || q.AllowDispatch || q.State != "confirmed" {
		t.Fatal("execution was duplicated", e)
	}
	var temporary int
	if e = s.DB.QueryRow(ctx, "SELECT count(*) FROM task_create_idempotency").Scan(&temporary); e != nil || temporary != 0 {
		t.Fatal("recovery unexpectedly relied on expiring v2 entries")
	}
	// A real qualifier can finish before calling the runtime; this is a zero-cost observation.
	intent.ConversationRef = uuid.New()
	intent.IntentRevision = uuid.New()
	v, _, e := s.Admit(ctx, w.UserId, w.TenantId, uuid.New(), intent)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Claim(ctx, v.SendId, host); e != nil {
		t.Fatal(e)
	}
	if e = s.Observe(ctx, v.SendId, host, worker.DispatchObservation{Outcome: "closed"}); e != nil {
		t.Fatal(e)
	}
	view, e := s.Credits(ctx, w.UserId, w.TenantId, &v.SendId)
	if e != nil || view.BalanceHundredths != 3000 || view.State != "settled" || view.PointsHundredths == nil || *view.PointsHundredths != 0 {
		t.Fatal("unstarted qualification was charged", e)
	}
}
