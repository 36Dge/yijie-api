//go:build personalintegration

package personal_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	worker "github.com/36Dge/yijie-api/internal/contracts/personalexecution"
	credits "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
	"sync"
	"testing"
)

func digest(s string) string { v := sha256.Sum256([]byte(s)); return hex.EncodeToString(v[:]) }

func TestPersonalReopenHonorsSuspendedMemberships(t *testing.T) {
	ctx := context.Background()
	store := personal.Store{DB: personaltest.Pool(t)}
	for _, update := range []string{
		"UPDATE users SET status='suspended' WHERE id=$1",
		"UPDATE tenant_memberships SET status='suspended' WHERE user_id=$1",
		"UPDATE tenants SET status='suspended' WHERE id=(SELECT tenant_id FROM personal_workspaces WHERE user_id=$1)",
	} {
		id := authn.Identity{Issuer: "urn:yijie:component-test", Subject: uuid.NewString()}
		ws, created, err := store.Open(ctx, id)
		if err != nil || !created {
			t.Fatal("initial opening failed", err)
		}
		if _, err = store.DB.Exec(ctx, update, ws.UserId); err != nil {
			t.Fatal(err)
		}
		if _, again, err := store.Open(ctx, id); !errors.Is(err, personal.ErrDenied) || again {
			t.Fatal("a suspended account scope was reopened", err)
		}
		var awards, workspaces int
		err = store.DB.QueryRow(ctx, `SELECT count(*),count(p.posting_key) FROM personal_workspaces w
		    JOIN demo_credit_postings p ON p.scope=w.credit_scope AND p.posting_key='signup_award' WHERE w.user_id=$1`, ws.UserId).Scan(&workspaces, &awards)
		if err != nil || workspaces != 1 || awards != 1 {
			t.Fatal("suspension changed opening records", err)
		}
	}
}

func TestPersonalWorkspaceAndAdmission(t *testing.T) {
	ctx := context.Background()
	store := personal.Store{DB: personaltest.Pool(t)}
	aID := authn.Identity{Issuer: "urn:yijie:component-test", Subject: uuid.NewString()}
	var wg sync.WaitGroup
	type opening struct {
		ws      wire.PersonalWorkspace
		created bool
		err     error
	}
	results := make(chan opening, 4)
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); ws, created, e := store.Open(ctx, aID); results <- opening{ws, created, e} }()
	}
	wg.Wait()
	close(results)
	var a wire.PersonalWorkspace
	created := 0
	for res := range results {
		if res.err != nil {
			t.Fatal(res.err)
		}
		if a.UserId != uuid.Nil && res.ws != a {
			t.Fatal("identity changed across concurrent openings")
		}
		a = res.ws
		if res.created {
			created++
		}
	}
	if created != 1 {
		t.Fatal("expected exactly one account creation")
	}
	b, _, e := store.Open(ctx, authn.Identity{Issuer: aID.Issuer, Subject: uuid.NewString()})
	if e != nil {
		t.Fatal(e)
	}
	mustBalance := func(w wire.PersonalWorkspace, want int64) {
		t.Helper()
		v, e := store.Credits(ctx, w.UserId, w.TenantId, nil)
		if e != nil || v.BalanceHundredths != want {
			t.Fatalf("balance %d, expected %d, err %v", v.BalanceHundredths, want, e)
		}
	}
	mustBalance(a, 3000)
	mustBalance(b, 3000)
	if _, e = store.Credits(ctx, b.UserId, a.TenantId, nil); !errors.Is(e, personal.ErrDenied) {
		t.Fatal("personal account scopes were not separated")
	}
	host := uuid.New()
	intent := func() wire.SendIntent {
		return wire.SendIntent{ConversationRef: uuid.New(), IntentRevision: uuid.New(), HostInstanceId: host}
	}
	charge := func(w wire.PersonalWorkspace, quantity int) (wire.SendIntent, uuid.UUID, wire.SendAdmission) {
		t.Helper()
		in, key := intent(), uuid.New()
		v, newSend, e := store.Admit(ctx, w.UserId, w.TenantId, key, in)
		if e != nil || !newSend {
			t.Fatal("admit", e)
		}
		grant, e := store.Claim(ctx, v.SendId, host)
		if e != nil || !grant.AllowDispatch {
			t.Fatal("claim", e)
		}
		grant, e = store.Claim(ctx, v.SendId, host)
		if e != nil || grant.AllowDispatch {
			t.Fatal("duplicate dispatch", e)
		}
		thread, turn := uuid.New(), uuid.New()
		if e = store.Observe(ctx, v.SendId, host, worker.DispatchObservation{Outcome: "confirmed", ThreadId: &thread, TurnId: &turn}); e != nil {
			t.Fatal("bind", e)
		}
		root := uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-credit-turn-v1/"+thread.String()+"/"+turn.String())).String()
		op, receipt := digest(turn.String()), digest("receipt/"+turn.String())
		confirm := credits.CreditEvent{Kind: credits.Confirm, Operation: op, Receipt: receipt, Lines: []credits.CreditLine{{Meter: "minimax.flash.standard.input", Quantity: int64(quantity)}}}
		for _, event := range []credits.CreditEvent{{Kind: credits.Start}, {Kind: credits.Open, Operation: op}, confirm, {Kind: credits.Close}, confirm} {
			event.Version = turncredits.TariffVersion
			event.Turn = root
			if e = store.PostEvent(ctx, v.SendId, host, event); e != nil {
				t.Fatal("normal settlement", event.Kind, e)
			}
		}
		return in, key, v
	}
	_, _, first := charge(a, 1993334)
	mustBalance(a, 10)
	before, key, last := charge(a, 23333)
	mustBalance(a, -25)
	mustBalance(b, 3000)
	if _, e = store.ReadSend(ctx, b.UserId, b.TenantId, first.SendId); !errors.Is(e, personal.ErrMissing) {
		t.Fatal("foreign task visible")
	}
	if _, e = store.Credits(ctx, b.UserId, b.TenantId, &last.SendId); !errors.Is(e, personal.ErrMissing) {
		t.Fatal("foreign turn visible")
	}
	again, newSend, e := store.Admit(ctx, a.UserId, a.TenantId, key, before)
	if e != nil || newSend || again.SendId != last.SendId {
		t.Fatal("lost response caused new admission", e)
	}
	bIntent, _, bSend := charge(b, 2000000)
	mustBalance(b, 0)
	for _, w := range []wire.PersonalWorkspace{a, b} {
		for _, in := range []wire.SendIntent{intent(), func() wire.SendIntent {
			if w == a {
				v := before
				v.TaskId = &last.TaskId
				return v
			}
			v := bIntent
			v.TaskId = &bSend.TaskId
			return v
		}()} {
			_, _, e = store.Admit(ctx, w.UserId, w.TenantId, uuid.New(), in)
			var insufficient personal.Insufficient
			if !errors.As(e, &insufficient) {
				t.Fatal("nonpositive account admitted or wrong rejection", e)
			}
		}
	}
	var tasks, awards int
	if e = store.DB.QueryRow(ctx, "SELECT (SELECT count(*) FROM tasks),(SELECT count(*) FROM demo_credit_postings WHERE posting_key='signup_award')").Scan(&tasks, &awards); e != nil || tasks != 3 || awards != 2 {
		t.Fatal("rejected or replayed request mutated records", tasks, awards, e)
	}
	x, createdAgain, e := store.Open(ctx, aID)
	if e != nil || createdAgain || x != a {
		t.Fatal("returning account changed")
	}
	mustBalance(a, -25)
	t.Log("synthetic principals in isolated PostgreSQL: one award each; 30.00 -> 0.10 -> -0.25; 30.00 -> 0.00; ownership and replay verified")
}
