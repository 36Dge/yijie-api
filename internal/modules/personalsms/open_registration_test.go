//go:build personalintegration

package personalsms

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	accounts "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	wire "github.com/36Dge/yijie-api/internal/contracts/personalsms"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
)

func smsIntent(phone string) wire.SmsIntent {
	return wire.SmsIntent{Phone: phone, AttemptId: uuid.New(), SendIntentId: uuid.New(), AttemptExpiresAt: time.Now().Add(4 * time.Minute)}
}

func TestOpenRegistrationAcrossHistoricalBudget(t *testing.T) {
	ctx := context.Background()
	db := personaltest.Pool(t)
	config, err := decodeConfig([]byte(legacyConfigJSON))
	if err != nil {
		t.Fatal(err)
	}
	if err := config.CheckIdentity(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := personal.Store{DB: db}
	openWorkspace := func(subject uuid.UUID) (accounts.PersonalWorkspace, bool, error) {
		return store.Open(ctx, authn.Identity{Issuer: "test-local-sms", Subject: subject.String()})
	}
	legacyAccounts := []struct {
		phone, storedKey string
		subject          uuid.UUID
		workspace        accounts.PersonalWorkspace
	}{
		{phone: "+8610000000000", storedKey: legacyPhoneKeyA},
		{phone: "+8610000000001", storedKey: legacyPhoneKeyB},
	}
	for i := range legacyAccounts {
		account := &legacyAccounts[i]
		err := db.QueryRow(ctx, `INSERT INTO personal_phone_subjects(phone_key)
			VALUES(decode($1, 'hex')) RETURNING subject`, account.storedKey).Scan(&account.subject)
		if err != nil {
			t.Fatal(err)
		}
		var created bool
		account.workspace, created, err = openWorkspace(account.subject)
		if err != nil || !created {
			t.Fatal("prepare existing workspace", err)
		}
	}
	// An installation with its old allocation entirely consumed.
	if _, err := db.Exec(ctx, "INSERT INTO personal_sms_budgets(campaign,used) VALUES($1,2)", config.Campaign); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO personal_sms_budget_periods(campaign,period_start,used_before,capacity)
        VALUES($1,date_trunc('month',now())::date,0,2)`, config.Campaign); err != nil {
		t.Fatal(err)
	}
	provider := &localProvider{}
	service := Service{DB: db, Config: config, Provider: provider}
	login := func(in wire.SmsIntent) uuid.UUID {
		t.Helper()
		challenge, err := service.Send(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := service.Send(ctx, in)
		if err != nil || replay.ChallengeId != challenge.ChallengeId {
			t.Fatal("intent replay", err)
		}
		subject, err := service.Verify(ctx, challenge.ChallengeId, wire.SmsProof{AttemptId: in.AttemptId, Code: "001234"})
		if err != nil {
			t.Fatal(err)
		}
		return subject
	}
	newWorkspace, created, err := openWorkspace(login(smsIntent("+8610000000002")))
	if err != nil || !created {
		t.Fatal("new number did not open a new workspace", err)
	}
	if _, err := db.Exec(ctx, "UPDATE personal_sms_budget_periods SET period_start=(period_start-interval '1 month')::date WHERE campaign=$1", config.Campaign); err != nil {
		t.Fatal(err)
	}
	for _, account := range legacyAccounts {
		subject := login(smsIntent(account.phone))
		if subject != account.subject {
			t.Fatal("returning number lost its original identity")
		}
		workspace, created, err := openWorkspace(subject)
		if err != nil || created || workspace != account.workspace {
			t.Fatal("returning account did not reopen its original workspace", err)
		}
		if workspace.UserId == newWorkspace.UserId || workspace.TenantId == newWorkspace.TenantId {
			t.Fatal("new number shares an existing account or workspace")
		}
	}
	var used int
	if err := db.QueryRow(ctx, "SELECT used FROM personal_sms_budgets WHERE campaign=$1", config.Campaign).Scan(&used); err != nil || used != 5 || provider.sends != 3 {
		t.Fatal("lifetime counter differs", used, err)
	}
}

func TestProviderOwnsRecipientPolicy(t *testing.T) {
	ctx := context.Background()
	db := personaltest.Pool(t)
	config := Config{IndexKey: make([]byte, 32), Campaign: uuid.New(), Limit: 20}
	in := smsIntent("+8610000000000")
	provider := &sendDecisionProvider{}
	service := Service{DB: db, Config: config, Provider: provider}
	// Several independent tabs and deliberate resend intents for the same phone.
	// This provider records local calls only. It decides when to reject a send.
	var last wire.SmsChallenge
	for range 12 {
		in.SendIntentId = uuid.New()
		var err error
		last, err = service.Send(ctx, in)
		if err != nil {
			t.Fatal("bridge imposed its own recipient limit", err)
		}
	}
	provider.decision = &providerFailure{reason: "daily_limit"}
	in.SendIntentId = uuid.New()
	for range 2 {
		_, err := service.Send(ctx, in)
		w := httptest.NewRecorder()
		reply(w, nil, err)
		var body wire.Error
		if decodeErr := json.Unmarshal(w.Body.Bytes(), &body); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if w.Code != 429 || body.Reason == nil || *body.Reason != wire.DailyLimit || body.RetryAfterSeconds != nil || w.Header().Get("Retry-After") != "" {
			t.Fatal("supplier daily limit did not reach the client intact")
		}
	}
	if provider.sends != 13 {
		t.Fatal("duplicate request reached the provider")
	}
	proof := wire.SmsProof{AttemptId: in.AttemptId, Code: "001235"}
	for range 12 {
		_, err := service.Verify(ctx, last.ChallengeId, proof)
		var failure *providerFailure
		if !errors.As(err, &failure) || failure.reason != "verification_failed" {
			t.Fatal("provider must decide proof validity", err)
		}
	}
	proof.Code = "001234"
	if uid, err := service.Verify(ctx, last.ChallengeId, proof); err != nil || uid == uuid.Nil || provider.checks != 13 {
		t.Fatal("a refused resend or local verify cap invalidated a provider-accepted proof", err)
	}
}

type concurrentProvider struct {
	localProvider
	arrived chan string
	release chan struct{}
}

func (p *concurrentProvider) Send(_ string, outID string) error {
	p.arrived <- outID
	<-p.release
	return nil
}

func TestIndependentIntentsReachProviderConcurrently(t *testing.T) {
	p := &concurrentProvider{arrived: make(chan string, 2), release: make(chan struct{})}
	s := Service{DB: personaltest.Pool(t), Config: Config{IndexKey: make([]byte, 32), Campaign: uuid.New(), Limit: 2}, Provider: p}
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := s.Send(context.Background(), smsIntent("+8610000000000"))
			done <- err
		}()
	}
	ids := map[string]bool{}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for len(ids) < 2 {
		select {
		case id := <-p.arrived:
			ids[id] = true
		case <-timer.C:
			close(p.release)
			<-done
			<-done
			t.Fatal("distinct same-number intents did not both reach the provider")
		}
	}
	close(p.release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
