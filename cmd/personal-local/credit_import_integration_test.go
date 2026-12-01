//go:build personalintegration

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"

	accounts "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	execwire "github.com/36Dge/yijie-api/internal/contracts/personalexecution"
	credits "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
)

func TestImportedLedgerCutover(t *testing.T) {
	ctx := context.Background()
	src, dst := personaltest.Pool(t), personaltest.Pool(t)
	store := personal.Store{DB: dst}
	scope, root := uuid.New(), uuid.New()
	ledger, err := turncredits.New(ctx, src, scope)
	if err != nil {
		t.Fatal(err)
	}
	hash := func(label string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(label))) }
	one, two := hash("initial usage"), hash("pending usage")
	apply := func(event credits.CreditEvent) {
		t.Helper()
		event.Turn = root.String()
		event.Version = turncredits.TariffVersion
		if err := ledger.Apply(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	apply(credits.CreditEvent{Kind: credits.Start})
	apply(credits.CreditEvent{Kind: credits.Open, Operation: one})
	apply(credits.CreditEvent{Kind: credits.Confirm, Operation: one, Receipt: hash("first receipt"), Lines: []credits.CreditLine{{Meter: "kimi.k31.input", Quantity: 1000}}})
	apply(credits.CreditEvent{Kind: credits.Close})
	apply(credits.CreditEvent{Kind: credits.Open, Operation: two})
	token, request := componentAccounts(t, dst)
	a, b := token(), token()
	var owner, other accounts.PersonalWorkspace
	request(a, "POST", "/v1/me/personal-workspace", uuid.Nil, uuid.Nil, nil, &owner, 201)
	request(b, "POST", "/v1/me/personal-workspace", uuid.Nil, uuid.Nil, nil, &other, 201)
	book := func(tok string, ws accounts.PersonalWorkspace, query string) accounts.CreditPostingPage {
		t.Helper()
		var page accounts.CreditPostingPage
		request(tok, "GET", "/v1/me/credits/postings?"+query, ws.TenantId, uuid.Nil, nil, &page, 200)
		return page
	}
	balance := func(tok string, ws accounts.PersonalWorkspace) accounts.CreditSnapshot {
		t.Helper()
		var v accounts.CreditSnapshot
		request(tok, "GET", "/v1/me/credits", ws.TenantId, uuid.Nil, nil, &v, 200)
		return v
	}
	op := personal.LedgerRehearsal{Source: src, SourceScope: scope, Destination: store}
	type staged struct {
		item personal.ImportCheckpoint
		err  error
	}
	results := make(chan staged, 2)
	for range 2 {
		go func() { item, e := op.Stage(ctx, owner, uuid.New()); results <- staged{item, e} }()
	}
	f1, f2 := <-results, <-results
	if f1.err != nil || f2.err != nil {
		t.Fatal("stage", f1.err, f2.err)
	}
	claim := f1.item
	if claim.ID == uuid.Nil || f2.item.ID != claim.ID || claim.Net != 999999980 || claim.PublishedRevision != nil {
		t.Fatal("source or replay")
	}
	if len(book(a, owner, "book=imported").Items) != 0 || balance(a, owner).BalanceHundredths != 3000 {
		t.Fatal("staging became visible")
	}
	if _, e := op.Stage(ctx, other, uuid.New()); !errors.Is(e, personal.ErrConflict) {
		t.Fatal("second receiver claimed source", e)
	}
	// A normal, separately settled target expense between staging and publication.
	host := uuid.New()
	intent := accounts.SendIntent{ConversationRef: uuid.New(), IntentRevision: uuid.New(), HostInstanceId: host}
	var admission accounts.SendAdmission
	request(a, "POST", "/v1/me/conversation-sends", owner.TenantId, uuid.New(), intent, &admission, 201)
	worker := componentHost(t, store, host, admission.SendId)
	var grant execwire.ClaimResult
	worker("claim", nil, &grant, 200)
	thread, turn := uuid.New(), uuid.New()
	worker("outcome", execwire.DispatchObservation{Outcome: "confirmed", ThreadId: &thread, TurnId: &turn}, nil, 204)
	ownRoot := uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-credit-turn-v1/"+thread.String()+"/"+turn.String()))
	ownOp := hash("target usage")
	for _, e := range []credits.CreditEvent{{Kind: credits.Start}, {Kind: credits.Open, Operation: ownOp}, {Kind: credits.Confirm, Operation: ownOp, Receipt: ownOp, Lines: []credits.CreditLine{{Meter: "kimi.web.basic", Quantity: 1}}}, {Kind: credits.Close}} {
		e.Turn = ownRoot.String()
		e.Version = turncredits.TariffVersion
		worker("events", e, nil, 204)
	}
	first, e := op.Publish(ctx, owner, uuid.New())
	if e != nil {
		t.Fatal("publish", e)
	}
	replay, e := op.Publish(ctx, owner, uuid.New())
	if e != nil || first.TargetBefore == nil || *first.TargetBefore != 2985 || replay.PublishedRevision == nil || *replay.PublishedRevision != 3 {
		t.Fatal("target increment/replay", e)
	}
	merged := int64(2985) + claim.Net
	if balance(a, owner).BalanceHundredths != merged || balance(b, other).BalanceHundredths != 3000 || len(book(b, other, "book=imported").Items) != 0 {
		t.Fatal("published balances or ownership")
	}
	page := book(a, owner, "book=imported&limit=1")
	if len(page.Items) != 1 || page.Items[0].DeltaHundredths != -20 || page.NextCursor == nil || page.Items[0].RecordedAt != nil {
		t.Fatal("source journal first page")
	}
	pricesPath := "/v1/me/credits/postings/" + page.Items[0].PostingId.String() + "/lines"
	var prices accounts.CreditPostingLinePage
	request(a, "GET", pricesPath, owner.TenantId, uuid.Nil, nil, &prices, 200)
	if len(prices.Items) != 1 || prices.Items[0].Quantity != 1000 || prices.Items[0].UnitNanoCny != 13000 || prices.Coverage != accounts.Partial {
		t.Fatal("original pricing evidence", prices)
	}
	request(b, "GET", pricesPath, other.TenantId, uuid.Nil, nil, nil, 404)
	next := "book=imported&cursor=" + url.QueryEscape(*page.NextCursor)
	previous := book(a, owner, next)
	if len(previous.Items) != 1 || previous.Items[0].Kind != accounts.InitialGrant || previous.NextCursor != nil {
		t.Fatal("source journal boundary")
	}
	request(b, "GET", "/v1/me/credits/postings?"+next, other.TenantId, uuid.Nil, nil, nil, 400)
	targetPage := book(a, owner, "book=account&limit=1")
	if len(targetPage.Items) != 1 || targetPage.Items[0].Kind != accounts.MigrationTransfer || targetPage.NextCursor == nil {
		t.Fatal("target posting order")
	}

	// Genuine, local source receipt for an operation which already existed at the cut.
	lastReceipt := hash("late final source receipt")
	apply(credits.CreditEvent{Kind: credits.Confirm, Operation: two, Receipt: lastReceipt, Lines: []credits.CreditLine{{Meter: "kimi.web.basic", Quantity: 1}}})
	binding, e := op.ObserveReceipt(ctx, claim.ID, two, lastReceipt)
	if e != nil {
		t.Fatal("observe original receipt", e)
	}
	var sourceKey []byte
	if e = dst.QueryRow(ctx, "SELECT source_key FROM personal_credit_imports WHERE id=$1", claim.ID).Scan(&sourceKey); e != nil {
		t.Fatal(e)
	}
	client, base := componentPeer(t, store, personal.SettlementIdentityPrefix+hex.EncodeToString(sourceKey))
	payload := execwire.ImportedReceipt{Lines: []execwire.CreditLine{{Meter: "kimi.web.basic", Quantity: 1}}}
	body, e := json.Marshal(payload)
	if e != nil {
		t.Fatal(e)
	}
	for range 2 {
		req, e := http.NewRequest(http.MethodPut, base+"/internal/v1/imported-credit-operations/"+binding.String()+"/receipts/"+lastReceipt, bytes.NewReader(body))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, e := client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		resp.Body.Close()
		if resp.StatusCode != 204 {
			t.Fatalf("settlement returned %d", resp.StatusCode)
		}
	}
	if got := balance(a, owner); got.BalanceHundredths != merged-15 || got.Revision != 4 {
		t.Fatal("expected exactly 0.15 additional charge", got)
	}
	current := book(a, owner, "book=account&cursor="+url.QueryEscape(*targetPage.NextCursor))
	if len(current.Items) != 2 || current.Items[0].Revision != 2 || current.Items[1].Kind != accounts.SignupAward {
		t.Fatal("cursor lost its original watermark")
	}
	request(a, "GET", pricesPath, owner.TenantId, uuid.Nil, nil, &prices, 200)
	if len(prices.Items) != 1 || prices.Items[0].Quantity != 1000 {
		t.Fatal("later receipt rewrote original evidence")
	}
	if repeat, e := op.Publish(ctx, owner, uuid.New()); e != nil || repeat.ID != claim.ID || *repeat.PublishedRevision != 3 {
		t.Fatal("source was paid twice", e)
	}
	var sends int
	if e = dst.QueryRow(ctx, "SELECT count(*) FROM personal_conversation_sends").Scan(&sends); e != nil || sends != 1 {
		t.Fatal("import created an executable send", e)
	}
	if os.Getenv("YIJIE_COMPATIBLE_ACCOUNT_READER") == "true" {
		var afterCutover accounts.SendAdmission
		newIntent := accounts.SendIntent{ConversationRef: uuid.New(), IntentRevision: uuid.New(), HostInstanceId: host}
		request(a, "POST", "/v1/me/conversation-sends", owner.TenantId, uuid.New(), newIntent, &afterCutover, 201)
		verifyCompatibleAccountReader(t, dst, owner, afterCutover.SendId, balance(a, owner))
	}

}
