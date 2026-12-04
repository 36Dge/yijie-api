//go:build personalintegration

package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"
	"time"

	accounts "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	execution "github.com/36Dge/yijie-api/internal/contracts/personalexecution"
	credits "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	web "github.com/36Dge/yijie-api/internal/modules/webretrieval/domain"
	webpg "github.com/36Dge/yijie-api/internal/modules/webretrieval/infrastructure/postgres"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
)

func TestPersonalWebCreditReconciliation(t *testing.T) {
	ctx := t.Context()
	db := personaltest.Pool(t)
	store := personal.Store{DB: db}
	token, request := componentAccounts(t, db)
	account := token()
	var ws accounts.PersonalWorkspace
	request(account, http.MethodPost, "/v1/me/personal-workspace", uuid.Nil, uuid.Nil, nil, &ws, 201)
	repo, err := webpg.New(db, 100)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := repo.Mint(ctx, web.Scope{User: ws.UserId, Tenant: ws.TenantId, Revision: 1}, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	finish := func(receipt web.Receipt) {
		t.Helper()
		billed := true
		receipt.Operation.Facts = web.SearchFacts{Transport: "responded", Outcome: "results", ProviderBillable: &billed}
		if err := repo.Finish(ctx, receipt, "completed", "completed"); err != nil {
			t.Fatal(err)
		}
	}
	// Keep the last web call in flight so its durable receipt can arrive on
	// either side of service startup and turn close.
	closedTurn := func(tokens int64, tools []string) (uuid.UUID, web.Receipt) {
		t.Helper()
		host := uuid.New()
		var send accounts.SendAdmission
		request(account, http.MethodPost, "/v1/me/conversation-sends", ws.TenantId, uuid.New(),
			accounts.SendIntent{HostInstanceId: host, IntentRevision: uuid.New(), ConversationRef: uuid.New()}, &send, 201)
		worker := componentHost(t, store, host, send.SendId)
		worker("claim", nil, nil, 200)
		thread, turn := uuid.New(), uuid.New()
		worker("outcome", execution.DispatchObservation{Outcome: "confirmed", ThreadId: &thread, TurnId: &turn}, nil, 204)
		root := uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-credit-turn-v1/"+thread.String()+"/"+turn.String()))
		post := func(event credits.CreditEvent) {
			t.Helper()
			event.Turn, event.Version = root.String(), turncredits.TariffVersion
			worker("events", event, nil, 204)
		}
		model := fmt.Sprintf("%x", sha256.Sum256(turn[:]))
		post(credits.CreditEvent{Kind: credits.Start})
		post(credits.CreditEvent{Kind: credits.Open, Operation: model})
		post(credits.CreditEvent{Kind: credits.Confirm, Operation: model, Receipt: model,
			Lines: []credits.CreditLine{{Meter: "minimax.m3.standard.small.input", Quantity: tokens}}})
		var last web.Receipt
		for i, tool := range tools {
			call := uuid.Must(uuid.NewV7())
			post(credits.CreditEvent{Kind: credits.Open, Operation: "web:" + call.String()})
			op, created, err := repo.Admit(ctx, grant.Binding, web.Request{ID: call, Tool: tool, Digest: fmt.Sprintf("%x", sha256.Sum256(call[:]))})
			if err != nil || !created {
				t.Fatal("admit web operation", err)
			}
			last, err = repo.Claim(ctx, call, op.Digest, host)
			if err != nil {
				t.Fatal(err)
			}
			if i < len(tools)-1 {
				finish(last)
			}
		}
		post(credits.CreditEvent{Kind: credits.Close})
		return send.SendId, last
	}
	const fetch, basic, pro = "kimi_web_fetch", "kimi_web_search", "kimi_web_search_pro"
	weather, beforeStartup := closedTurn(57_143, []string{fetch})
	finish(beforeStartup)
	comparison, afterStartup := closedTurn(217_778, []string{pro, pro, pro, pro, pro, pro, basic, basic, fetch, fetch, fetch, fetch})
	// An archive can have the same owner and operation ID. Its receipts are
	// handled by the separate import process, even when the live owner matches.
	archiveScope, archiveTurn := uuid.New(), uuid.NewString()
	_, err = db.Exec(ctx, "INSERT INTO demo_credit_accounts(scope,owner_id,tenant_id,balance,revision) VALUES($1,$2,$3,0,1)",
		archiveScope, ws.UserId, ws.TenantId)
	if err != nil {
		t.Fatal(err)
	}
	archive := turncredits.ForExistingAccount(db, archiveScope)
	for _, event := range []credits.CreditEvent{{Kind: credits.Start}, {Kind: credits.Open, Operation: "web:" + beforeStartup.Operation.ID.String()}, {Kind: credits.Close}} {
		event.Turn, event.Version = archiveTurn, turncredits.TariffVersion
		if err := archive.Apply(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(send uuid.UUID) accounts.CreditSnapshot {
		t.Helper()
		var view accounts.CreditSnapshot
		request(account, http.MethodGet, "/v1/me/credits?send_id="+send.String(), ws.TenantId, uuid.Nil, nil, &view, 200)
		return view
	}
	for _, send := range []uuid.UUID{weather, comparison} {
		if got := snapshot(send); got.State != "pending" || got.PointsHundredths != nil || got.BalanceHundredths != 3000 {
			t.Fatal("expected a closed turn still awaiting its web receipts", got)
		}
	}
	stop := startWebCreditReconciliation(ctx, store)
	t.Cleanup(stop)
	awaitSettlement := func(send uuid.UUID, points, balance int64) {
		t.Helper()
		until := time.Now().Add(10 * time.Second)
		for {
			got := snapshot(send)
			if got.State == "settled" {
				if got.PointsHundredths == nil || *got.PointsHundredths != points || got.BalanceHundredths != balance {
					t.Fatalf("unexpected settlement: %+v, want %d and balance %d", got, points, balance)
				}
				return
			}
			if time.Now().After(until) {
				t.Fatal("web receipt did not settle", got)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	awaitSettlement(weather, 195, 2805)
	if got := snapshot(comparison); got.State != "pending" || got.PointsHundredths != nil || got.BalanceHundredths != 2805 {
		t.Fatal("a missing final receipt must hold the entire charge", got)
	}
	finish(afterStartup)
	awaitSettlement(comparison, 911, 1894)
	stop()
	if err := store.ReconcileWebCredits(ctx); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(weather); got.Revision != 3 || got.BalanceHundredths != 1894 || got.PointsHundredths == nil || *got.PointsHundredths != 195 {
		t.Fatal("reconciliation charged a turn twice", got)
	}
	if got, err := archive.View(ctx, archiveTurn); err != nil || got.State != credits.Pending || got.Revision != 1 {
		t.Fatal("personal reconciliation modified the archive", got, err)
	}
}
