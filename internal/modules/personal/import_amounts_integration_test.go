//go:build personalintegration

package personal_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	credits "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestImportedLedgerSignedBalances(t *testing.T) {
	ctx := context.Background()
	src, dst := personaltest.Pool(t), personaltest.Pool(t)
	store := personal.Store{DB: dst}
	charge := func(l *turncredits.Ledger, quantity int64) {
		t.Helper()
		root := uuid.New()
		op := fmt.Sprintf("%x", sha256.Sum256(root[:]))
		events := []credits.CreditEvent{{Kind: credits.Start}, {Kind: credits.Open, Operation: op}, {Kind: credits.Confirm, Operation: op, Receipt: op, Lines: []credits.CreditLine{{Meter: "policy.native.unknown", Quantity: quantity}}}, {Kind: credits.Close}}
		for _, event := range events {
			event.Turn = root.String()
			event.Version = turncredits.TariffVersion
			if err := l.Apply(ctx, event); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name                                string
		sourceUsage, targetUsage, net, want int64
	}{
		{"zero into zero", 100000000, 300, 0, 0}, {"negative into negative", 100000001, 301, -10, -20}, {"positive into negative", 99999998, 301, 20, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, _, e := store.Open(ctx, authn.Identity{Issuer: "urn:yijie:credit-rehearsal", Subject: uuid.NewString()})
			if e != nil {
				t.Fatal(e)
			}
			var target uuid.UUID
			if e = dst.QueryRow(ctx, "SELECT credit_scope FROM personal_workspaces WHERE user_id=$1", owner.UserId).Scan(&target); e != nil {
				t.Fatal(e)
			}
			charge(turncredits.ForExistingAccount(dst, target), tc.targetUsage)
			scope := uuid.New()
			op := personal.LedgerRehearsal{Source: src, SourceScope: scope, Destination: store}
			if _, e = op.Stage(ctx, owner, uuid.New()); !errors.Is(e, pgx.ErrNoRows) {
				t.Fatal("missing source was initialized", e)
			}
			l, e := turncredits.New(ctx, src, scope)
			if e != nil {
				t.Fatal(e)
			}
			charge(l, tc.sourceUsage)
			if s, e := op.Stage(ctx, owner, uuid.New()); e != nil || s.Net != tc.net {
				t.Fatal("stage signed source", s.Net, e)
			}
			for range 2 {
				if _, e = op.Publish(ctx, owner, uuid.New()); e != nil {
					t.Fatal(e)
				}
			}
			got, e := store.Credits(ctx, owner.UserId, owner.TenantId, nil)
			if e != nil || got.BalanceHundredths != tc.want || got.Revision != 3 {
				t.Fatal("signed journal outcome", got, e)
			}
			page := usagePage(t, store, owner, "")
			if page.Total != 2 || len(page.Items) != 2 {
				t.Fatal("expected the account and sealed source debits exactly once", page.Total)
			}
			overview := accountOverview(t, store, owner)
			if overview.BalanceHundredths != got.BalanceHundredths || overview.Revision != got.Revision || overview.DebitCount != page.Total ||
				overview.LatestDatedDebit == nil || overview.LatestDatedDebit.PointsHundredths != page.Items[0].PointsHundredths {
				t.Fatal("overview disagrees with the published account and imported debits", overview)
			}
			if prior := usagePage(t, store, owner, "revision=2"); prior.Total != 1 {
				t.Fatal("a pre-publication snapshot included the imported book")
			}
			_, _, e = store.Admit(ctx, owner.UserId, owner.TenantId, uuid.New(), wire.SendIntent{ConversationRef: uuid.New(), IntentRevision: uuid.New(), HostInstanceId: uuid.New()})
			var low personal.Insufficient
			if tc.want <= 0 && !errors.As(e, &low) || tc.want > 0 && e != nil {
				t.Fatal("normal balance gate after transfer", e)
			}
		})
	}
}
