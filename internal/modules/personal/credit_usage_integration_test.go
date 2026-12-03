//go:build personalintegration

package personal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	worker "github.com/36Dge/yijie-api/internal/contracts/personalexecution"
	credits "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	identity "github.com/36Dge/yijie-api/internal/modules/identity/domain"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
)

type statementIdentity struct{ user uuid.UUID }

func (s statementIdentity) Verify(context.Context, string) (authn.Identity, error) {
	return authn.Identity{Issuer: "urn:yijie:usage-test", Subject: s.user.String()}, nil
}
func (s statementIdentity) ResolvePrincipal(context.Context, string, string) (identity.Principal, error) {
	return identity.Principal{UserID: s.user}, nil
}

func statementRequest(t *testing.T, store personal.Store, ws wire.PersonalWorkspace, method, path string, body []byte, operation ...uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	principal := statementIdentity{ws.UserId}
	mux := http.NewServeMux()
	personal.API{Store: store, Tokens: principal, Users: principal}.Register(mux)
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer statement-test")
	req.Header.Set("X-Yijie-Tenant-ID", ws.TenantId.String())
	if len(operation) > 0 {
		req.Header.Set("Idempotency-Key", operation[0].String())
	}
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing private response header")
	}
	return res
}

func usagePage(t *testing.T, store personal.Store, ws wire.PersonalWorkspace, query string) wire.CreditUsagePage {
	t.Helper()
	res := statementRequest(t, store, ws, http.MethodGet, "/v1/me/credits/usage?"+query, nil)
	var page wire.CreditUsagePage
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &page) != nil {
		t.Fatalf("usage read returned %d", res.Code)
	}
	return page
}

func TestAccountUsagePersistsAcrossReadersAndPages(t *testing.T) {
	ctx := context.Background()
	store := personal.Store{DB: personaltest.Pool(t)}
	open := func() wire.PersonalWorkspace {
		ws, _, err := store.Open(ctx, authn.Identity{Issuer: "urn:yijie:usage-test", Subject: uuid.NewString()})
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	ws := open()
	host := uuid.New()
	charge := func(display *wire.UsageDisplay) uuid.UUID {
		t.Helper()
		send, _, err := store.Admit(ctx, ws.UserId, ws.TenantId, uuid.New(), wire.SendIntent{
			HostInstanceId: host, IntentRevision: uuid.New(), ConversationRef: uuid.New(), Display: display,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = store.Claim(ctx, send.SendId, host); err != nil {
			t.Fatal(err)
		}
		thread, turn := uuid.New(), uuid.New()
		if display == nil {
			// The previous producer persisted the confirmed send without a credit_root.
			_, err = store.DB.Exec(ctx, "UPDATE personal_conversation_sends SET state='confirmed',thread_id=$2,turn_id=$3 WHERE id=$1",
				send.SendId, thread, turn)
		} else {
			err = store.Observe(ctx, send.SendId, host, worker.DispatchObservation{Outcome: "confirmed", ThreadId: &thread, TurnId: &turn})
		}
		if err != nil {
			t.Fatal(err)
		}
		root := uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-credit-turn-v1/"+thread.String()+"/"+turn.String())).String()
		op := digest(turn.String())
		for _, event := range []credits.CreditEvent{{Kind: credits.Start}, {Kind: credits.Open, Operation: op},
			{Kind: credits.Confirm, Operation: op, Receipt: op, Lines: []credits.CreditLine{{Meter: "kimi.k31.input", Quantity: 1000}}}, {Kind: credits.Close}} {
			event.Version, event.Turn = turncredits.TariffVersion, root
			if err = store.PostEvent(ctx, send.SendId, host, event); err != nil {
				t.Fatal(err)
			}
		}
		return send.SendId
	}
	legacy := charge(nil)
	if err := personal.Migrate(ctx, store.DB.Config().ConnString()); err != nil {
		t.Fatal("upgrade the isolated account schema", err)
	}
	for range 10 {
		charge(&wire.UsageDisplay{TaskTitle: "库存复核"})
	}
	first := usagePage(t, store, ws, "page_size=10")
	if first.Total != 11 || len(first.Items) != 10 || first.Items[0].TaskTitle == nil || *first.Items[0].TaskTitle != "库存复核" {
		t.Fatal("missing debit snapshots", first.Total)
	}
	charge(&wire.UsageDisplay{TaskTitle: "新任务"})
	second := usagePage(t, personal.Store{DB: store.DB}, ws, "page=2&revision="+strconv.FormatInt(first.Revision, 10))
	if second.Total != 11 || len(second.Items) != 1 {
		t.Fatal("snapshot paging changed")
	}
	old := second.Items[0]
	if old.TaskTitle != nil || old.Model == nil || *old.Model != "kimi-k3.1-pro" || old.OccurredAt == nil || old.PointsHundredths != 20 {
		t.Fatal("legacy source or measured model mismatch")
	}
	fill := func(title string) {
		batch, err := json.Marshal([]wire.SendUsageLabels{{SendId: legacy, Display: wire.UsageDisplay{TaskTitle: title}}})
		if err != nil {
			t.Fatal(err)
		}
		if res := statementRequest(t, store, ws, http.MethodPut, "/v1/me/credits/usage-labels", batch); res.Code != 204 {
			t.Fatalf("label repair: %d", res.Code)
		}
	}
	fill("历史任务")
	fill("重复提交")
	query := url.Values{"from": {old.OccurredAt.Format(time.RFC3339Nano)}, "until": {old.OccurredAt.Add(time.Microsecond).Format(time.RFC3339Nano)}}
	reopened := usagePage(t, personal.Store{DB: store.DB}, ws, query.Encode())
	if reopened.Total != 1 || reopened.Items[0].PostingId != old.PostingId || *reopened.Items[0].TaskTitle != "历史任务" {
		t.Fatal("display snapshot lost on a fresh reader")
	}
	query.Set("from", old.OccurredAt.Add(-time.Hour).Format(time.RFC3339Nano))
	query.Set("until", old.OccurredAt.Format(time.RFC3339Nano))
	if page := usagePage(t, store, ws, query.Encode()); page.Total != 0 {
		t.Fatal("until must be exclusive")
	}
	if page := usagePage(t, store, open(), ""); page.Total != 0 || len(page.Items) != 0 {
		t.Fatal("new account must have no debits")
	}
}
