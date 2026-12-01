//go:build personalintegration

package personalsms

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalsms"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func smsIntent(phone string) wire.SmsIntent {
	return wire.SmsIntent{Phone: phone, AttemptId: uuid.New(), SendIntentId: uuid.New(), AttemptExpiresAt: time.Now().Add(4 * time.Minute)}
}

func TestOpenRegistrationBudgetContinuity(t *testing.T) {
	ctx := context.Background()
	db := personaltest.Pool(t)
	config := Config{IndexKey: make([]byte, 32), Campaign: uuid.New(), Limit: 2}
	if _, err := rand.Read(config.IndexKey); err != nil {
		t.Fatal(err)
	}
	// Local-only provider and disposable test schema. These numbers are never dispatched.
	const original = "+8610000000000"
	config.Allowed = []string{hex.EncodeToString(config.key(original)), hex.EncodeToString(config.key("+8610000000001"))}
	if err := config.CheckIdentity(ctx, db); err != nil {
		t.Fatal(err)
	}
	provider := &localProvider{}
	service := Service{DB: db, Config: config, Provider: provider}
	login := func(in wire.SmsIntent, challenge wire.SmsChallenge) uuid.UUID {
		t.Helper()
		subject, err := service.Verify(ctx, challenge.ChallengeId, wire.SmsProof{AttemptId: in.AttemptId, Code: "001234"})
		if err != nil {
			t.Fatal(err)
		}
		return subject
	}
	prior := smsIntent(original)
	first, err := service.Send(ctx, prior)
	if err != nil {
		t.Fatal(err)
	}
	subject := login(prior, first)
	store := personal.Store{DB: db}
	identity := authn.Identity{Issuer: "test-local-sms", Subject: subject.String()}
	before, created, err := store.Open(ctx, identity)
	if err != nil || !created {
		t.Fatal("original workspace", err)
	}
	service.OpenRegistration = true
	service.Config.Sign = "updated routing"
	if err = service.Config.CheckIdentity(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err = PrepareBudget(ctx, db, service.Config, ""); err != nil {
		t.Fatal(err)
	}

	type result struct {
		request   wire.SmsIntent
		challenge wire.SmsChallenge
		err       error
	}
	results := make(chan result, 2)
	for _, phone := range []string{"+8610000000002", "+8610000000003"} {
		go func(in wire.SmsIntent) {
			challenge, err := service.Send(ctx, in)
			results <- result{in, challenge, err}
		}(smsIntent(phone))
	}
	var winner result
	accepted, limited := 0, 0
	for range 2 {
		r := <-results
		switch {
		case r.err == nil:
			winner = r
			accepted++
		case errors.Is(r.err, ErrRate):
			limited++
		default:
			t.Fatal(r.err)
		}
	}
	if accepted != 1 || limited != 1 || provider.sends != 2 {
		t.Fatal("expected only the remaining reservation to be spent")
	}
	repeat, err := service.Send(ctx, winner.request)
	if err != nil || repeat.ChallengeId != winner.challenge.ChallengeId || provider.sends != 2 {
		t.Fatal("repeated intent at budget capacity", err)
	}
	if got := login(winner.request, winner.challenge); got == subject {
		t.Fatal("independent phone resolved to the old subject")
	}
	var month string
	if err = db.QueryRow(ctx, "SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC','YYYY-MM')").Scan(&month); err != nil {
		t.Fatal(err)
	}
	if err = PrepareBudget(ctx, db, service.Config, month); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Send(ctx, smsIntent("+8610000000004")); !errors.Is(err, ErrRate) {
		t.Fatal("renewing the same budget reset its usage", err)
	}
	service.Config.Limit = 3
	if err = PrepareBudget(ctx, db, service.Config, month); err != nil {
		t.Fatal(err)
	}
	revisit := smsIntent(original)
	next, err := service.Send(ctx, revisit)
	if err != nil {
		t.Fatal(err)
	}
	if got := login(revisit, next); got != subject {
		t.Fatal("verified legacy number changed its subject")
	}
	after, created, err := store.Open(ctx, identity)
	if err != nil || created || before != after {
		t.Fatal("returning owner did not recover the original workspace", err)
	}
	var awards, used int
	if err = db.QueryRow(ctx, "SELECT count(*) FROM demo_credit_postings WHERE posting_key='signup_award' AND delta=3000").Scan(&awards); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(ctx, "SELECT used FROM personal_sms_budgets WHERE campaign=$1", config.Campaign).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if awards != 1 || used != 3 {
		t.Fatal("unexpected award or lifetime usage")
	}
}

func TestOpenRegistrationPeriodRenewal(t *testing.T) {
	ctx := context.Background()
	db := personaltest.Pool(t)
	config := Config{IndexKey: make([]byte, 32), Campaign: uuid.New(), Limit: 1}
	var month string
	// Build the prior period with the same allocation function used by the operator.
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		used, now, err := lockBudget(ctx, tx, config)
		if err != nil {
			return err
		}
		now = now.UTC()
		month = now.Format("2006-01")
		previous := time.Date(now.Year(), now.Month(), 0, 0, 0, 0, 0, time.UTC).Format("2006-01")
		if _, err = remainingInPeriod(ctx, tx, config, used, previous, true); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE personal_sms_budgets SET used=used+1 WHERE campaign=$1", config.Campaign)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	provider := &localProvider{}
	service := Service{DB: db, Config: config, Provider: provider, OpenRegistration: true}
	in := smsIntent("+8610000000000")
	if err = PrepareBudget(ctx, db, config, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Send(ctx, in); !errors.Is(err, ErrRate) {
		t.Fatal("restart allocated a new period", err)
	}
	if err = PrepareBudget(ctx, db, config, month); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Send(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err = PrepareBudget(ctx, db, config, month); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Send(ctx, smsIntent("+8610000000001")); !errors.Is(err, ErrRate) || provider.sends != 1 {
		t.Fatal("new period was funded twice", err)
	}
}

func TestProviderOwnsRecipientPolicy(t *testing.T) {
	ctx := context.Background()
	db := personaltest.Pool(t)
	config := Config{IndexKey: make([]byte, 32), Campaign: uuid.New(), Limit: 20}
	in := smsIntent("+8610000000000")
	provider := &sendDecisionProvider{}
	service := Service{DB: db, Config: config, Provider: provider, OpenRegistration: true}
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
	s := Service{DB: personaltest.Pool(t), Config: Config{IndexKey: make([]byte, 32), Campaign: uuid.New(), Limit: 2}, Provider: p, OpenRegistration: true}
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
