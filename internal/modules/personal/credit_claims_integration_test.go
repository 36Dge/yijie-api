//go:build personalintegration

package personal_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	credits "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
)

func accountOverview(t *testing.T, store personal.Store, ws wire.PersonalWorkspace) wire.PersonalCreditOverview {
	t.Helper()
	res := statementRequest(t, store, ws, http.MethodGet, "/v1/me/credits/overview", nil)
	var overview wire.PersonalCreditOverview
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &overview) != nil {
		t.Fatalf("read credit overview: HTTP %d", res.Code)
	}
	return overview
}

func requestGrant(t *testing.T, store personal.Store, ws wire.PersonalWorkspace, key uuid.UUID, revision int64) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(wire.CreditClaimRequest{ExpectedRevision: revision})
	if err != nil {
		t.Fatal(err)
	}
	return statementRequest(t, store, ws, http.MethodPost, "/v1/me/credits/claims", body, key)
}

func expectGrantConflict(t *testing.T, res *httptest.ResponseRecorder, code wire.CreditClaimConflictCode) {
	t.Helper()
	var conflict wire.CreditClaimConflict
	if res.Code != http.StatusConflict || json.Unmarshal(res.Body.Bytes(), &conflict) != nil || conflict.Code != code {
		t.Fatalf("expected grant conflict %s, got %d %s", code, res.Code, res.Body)
	}
}

func chargeAccount(t *testing.T, store personal.Store, ws wire.PersonalWorkspace, hundredths int64) {
	t.Helper()
	ctx := context.Background()
	var scope uuid.UUID
	if err := store.DB.QueryRow(ctx, "SELECT credit_scope FROM personal_workspaces WHERE user_id=$1", ws.UserId).Scan(&scope); err != nil {
		t.Fatal(err)
	}
	ledger := turncredits.ForExistingAccount(store.DB, scope)
	root := uuid.NewString()
	op := digest(root)
	// At the pinned tariff, 20 Kimi K3 output tokens cost three hundredths of a point.
	tokens := (hundredths*20 + 1) / 3
	for _, event := range []credits.CreditEvent{{Kind: credits.Start}, {Kind: credits.Open, Operation: op},
		{Kind: credits.Confirm, Operation: op, Receipt: op, Lines: []credits.CreditLine{{Meter: "kimi.k3.output", Quantity: tokens}}},
		{Kind: credits.Close}} {
		event.Turn, event.Version = root, turncredits.TariffVersion
		if err := ledger.Apply(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPersonalCreditGrantAndLifetimeLimit(t *testing.T) {
	ctx := context.Background()
	store := personal.Store{DB: personaltest.Pool(t)}
	open := func() wire.PersonalWorkspace {
		ws, _, err := store.Open(ctx, authn.Identity{Issuer: "urn:yijie:credit-grant-test", Subject: uuid.NewString()})
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	ws := open()
	fresh := accountOverview(t, store, ws)
	if fresh.BalanceHundredths != 3000 || fresh.DebitCount != 0 || fresh.LatestDatedDebit != nil ||
		fresh.ClaimAllowance != (wire.CreditClaimAllowance{ThresholdHundredths: 1000, AmountHundredths: 5000, LifetimeLimit: 4}) {
		t.Fatal("unexpected initial account", fresh)
	}
	expectGrantConflict(t, requestGrant(t, store, ws, uuid.New(), fresh.Revision), wire.CreditClaimConflictCodeBalanceNotEligible)
	chargeAccount(t, store, ws, 2000)
	exact := accountOverview(t, store, ws)
	if exact.BalanceHundredths != 1000 {
		t.Fatal("expected 10.00 after the first charge", exact.BalanceHundredths)
	}
	expectGrantConflict(t, requestGrant(t, store, ws, uuid.New(), exact.Revision), wire.CreditClaimConflictCodeBalanceNotEligible)
	chargeAccount(t, store, ws, 1)
	before := accountOverview(t, store, ws)
	if before.BalanceHundredths != 999 || before.DebitCount != 2 || before.LatestDatedDebit == nil || before.LatestDatedDebit.PointsHundredths != 1 {
		t.Fatal("expected 9.99 with two actual debits", before)
	}
	firstKey := uuid.New()
	replies := make(chan *httptest.ResponseRecorder, 3)
	for range 3 {
		go func() { replies <- requestGrant(t, store, ws, firstKey, before.Revision) }()
	}
	created := 0
	var original wire.PersonalCreditClaim
	for range 3 {
		res := <-replies
		if res.Code == http.StatusCreated {
			created++
		} else if res.Code != http.StatusOK {
			t.Fatalf("grant or replay failed: %d %s", res.Code, res.Body)
		}
		if json.Unmarshal(res.Body.Bytes(), &original) != nil || original.OperationId != firstKey ||
			original.BalanceHundredths != 5999 || original.AmountHundredths != 5000 || original.ClaimNumber != 1 || original.Revision != before.Revision+1 {
			t.Fatal("invalid grant receipt", original)
		}
	}
	after := accountOverview(t, personal.Store{DB: store.DB}, ws)
	if created != 1 || after.ClaimAllowance.ClaimedCount != 1 || after.BalanceHundredths != 5999 || after.Revision != original.Revision ||
		after.DebitCount != before.DebitCount || after.LatestDatedDebit == nil || *after.LatestDatedDebit != *before.LatestDatedDebit {
		t.Fatal("grant duplication or debit statistics changed", after)
	}
	// A normal metered turn can settle below zero. The balance stays eligible through the fourth grant.
	chargeAccount(t, store, ws, 30000)
	low := accountOverview(t, store, ws)
	for range 2 {
		go func() { replies <- requestGrant(t, store, ws, uuid.New(), low.Revision) }()
	}
	created = 0
	for range 2 {
		res := <-replies
		if res.Code == http.StatusCreated {
			created++
		} else {
			expectGrantConflict(t, res, wire.CreditClaimConflictCodeClaimSnapshotChanged)
		}
	}
	if created != 1 {
		t.Fatal("distinct confirmations of one snapshot granted more than once")
	}
	for number := 3; number <= 4; number++ {
		snapshot := accountOverview(t, store, ws)
		if snapshot.ClaimAllowance.ClaimedCount != number-1 || requestGrant(t, store, ws, uuid.New(), snapshot.Revision).Code != http.StatusCreated {
			t.Fatal("missing eligible grant", number)
		}
	}
	full := accountOverview(t, store, ws)
	if full.BalanceHundredths >= 1000 || full.ClaimAllowance.ClaimedCount != 4 || full.DebitCount != 3 {
		t.Fatal("unexpected lifetime snapshot", full)
	}
	expectGrantConflict(t, requestGrant(t, store, ws, uuid.New(), full.Revision), wire.CreditClaimConflictCodeClaimLimitReached)
	replay := requestGrant(t, store, ws, firstKey, before.Revision)
	var replayed wire.PersonalCreditClaim
	if replay.Code != http.StatusOK || json.Unmarshal(replay.Body.Bytes(), &replayed) != nil || replayed != original {
		t.Fatal("old accepted grant receipt lost")
	}
	expectGrantConflict(t, requestGrant(t, store, ws, firstKey, full.Revision), wire.CreditClaimConflictCodeIdempotencyConflict)
	if now := accountOverview(t, store, ws); now.Revision != full.Revision || now.BalanceHundredths != full.BalanceHundredths || now.ClaimAllowance.ClaimedCount != 4 {
		t.Fatal("rejected fifth grant or replay mutated the ledger")
	}
	var audits int
	if err := store.DB.QueryRow(ctx, "SELECT count(*) FROM audit_logs WHERE tenant_id=$1 AND actor_id=$2 AND action='personal_credit_claim.granted'", ws.TenantId, ws.UserId.String()).Scan(&audits); err != nil || audits != 4 {
		t.Fatal("wrong number of committed grant audits", audits, err)
	}
	other := open()
	chargeAccount(t, store, other, 2001)
	otherBefore := accountOverview(t, store, other)
	if otherBefore.ClaimAllowance.ClaimedCount != 0 || requestGrant(t, store, other, firstKey, otherBefore.Revision).Code != http.StatusCreated {
		t.Fatal("two different users shared claim history")
	}
}
