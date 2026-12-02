//go:build personalintegration

package personalsms

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	wire "github.com/36Dge/yijie-api/internal/contracts/personalsms"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
	"testing"
	"time"
)

type localProvider struct{ sends, checks int }

type sendDecisionProvider struct {
	localProvider
	decision error
}

func (p *sendDecisionProvider) Send(string, string) error {
	p.sends++
	return p.decision
}

func (p *localProvider) Send(string, string) error { p.sends++; return nil }
func (p *localProvider) Verify(_, _, code string) (bool, error) {
	p.checks++
	return code == "001234", nil
}
func TestChallengeLifecycle(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	if _, e := rand.Read(key); e != nil {
		t.Fatal(e)
	}
	// This provider records local calls only. No external endpoint or credential is used.
	c := Config{IndexKey: key, Campaign: uuid.New(), Limit: 1}
	phone := "+8610000000000"
	c.Allowed = []string{hex.EncodeToString(c.key(phone))}
	p := &localProvider{}
	s := Service{DB: personaltest.Pool(t), Config: c, Provider: p}
	in := wire.SmsIntent{AttemptId: uuid.New(), SendIntentId: uuid.New(), AttemptExpiresAt: time.Now().Add(3 * time.Minute), Phone: phone}
	challenge, e := s.Send(ctx, in)
	if e != nil {
		t.Fatal(e)
	}
	repeat, e := s.Send(ctx, in)
	if e != nil || repeat.ChallengeId != challenge.ChallengeId || p.sends != 1 {
		t.Fatal("duplicate created a new SMS", e)
	}
	proof := wire.SmsProof{AttemptId: in.AttemptId, Code: "001234"}
	sub, e := s.Verify(ctx, challenge.ChallengeId, proof)
	if e != nil || sub == uuid.Nil {
		t.Fatal("verification failed", e)
	}
	if _, e = s.Verify(ctx, challenge.ChallengeId, proof); !errors.Is(e, ErrExpired) || p.checks != 1 {
		t.Fatal("consumed code was reused", e)
	}
	in.SendIntentId = uuid.New()
	if _, e = s.Send(ctx, in); e != nil || p.sends != 2 {
		t.Fatal("independent intent did not reach provider", e)
	}
	var n int
	if e = s.DB.QueryRow(ctx, "SELECT count(*) FROM personal_sms_challenges WHERE phase='consumed' AND phone_box IS NOT NULL").Scan(&n); e != nil || n != 0 {
		t.Fatal("expired phone material retained")
	}
}

func TestSendBusinessDecisionAndReplay(t *testing.T) {
	ctx := context.Background()
	db := personaltest.Pool(t)
	for _, tc := range []struct {
		reason, phase string
		verdict       error
	}{
		{"sms_template", "rejected", ErrProvider},
		{"frequency_limit", "rejected", ErrRate},
		{"provider_response", "unknown", ErrUnknown},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			key := make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				t.Fatal(err)
			}
			config := Config{IndexKey: key, Campaign: uuid.New(), Limit: 1}
			const phone = "+8610000000000" // isolated, never sent over the network
			config.Allowed = []string{hex.EncodeToString(config.key(phone))}
			provider := &sendDecisionProvider{decision: &providerFailure{reason: tc.reason}}
			s := Service{DB: db, Config: config, Provider: provider}
			in := wire.SmsIntent{AttemptId: uuid.New(), SendIntentId: uuid.New(), AttemptExpiresAt: time.Now().Add(time.Minute), Phone: phone}
			challenge, err := s.Send(ctx, in)
			if !errors.Is(err, tc.verdict) {
				t.Fatalf("send decision: %v", err)
			}
			replay, err := s.Send(ctx, in)
			if !errors.Is(err, tc.verdict) || replay.ChallengeId != challenge.ChallengeId || provider.sends != 1 {
				t.Fatal("replay changed the decision or dispatched again")
			}
			var phase, issue string
			var erased bool
			var used int
			if err := db.QueryRow(ctx, `SELECT phase,send_issue,phone_box IS NULL FROM personal_sms_challenges WHERE id=$1`, challenge.ChallengeId).Scan(&phase, &issue, &erased); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRow(ctx, "SELECT used FROM personal_sms_budgets WHERE campaign=$1", config.Campaign).Scan(&used); err != nil {
				t.Fatal(err)
			}
			if phase != tc.phase || issue != tc.reason || !erased || used != 1 {
				t.Fatal("incorrect final state, retained phone, or changed budget")
			}
		})
	}
}

// Use ordinary form retries and actual clock deadlines in an isolated schema.
// The provider is in-process, so none of these actions sends a mobile message.
func TestPersonalSmsCorrectionAndResend(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	const first, second = "+8610000000000", "+8610000000001"
	config := Config{IndexKey: key, Campaign: uuid.New(), Limit: 4}
	for _, number := range []string{first, second} {
		config.Allowed = append(config.Allowed, hex.EncodeToString(config.key(number)))
	}
	provider := &sendDecisionProvider{}
	service := Service{DB: personaltest.Pool(t), Config: config, Provider: provider}
	request := wire.SmsIntent{AttemptId: uuid.New(), SendIntentId: uuid.New(), Phone: first, AttemptExpiresAt: time.Now().Add(3 * time.Minute)}
	initial, err := service.Send(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	proof := wire.SmsProof{AttemptId: request.AttemptId, Code: "001235"}
	if _, err = service.Verify(ctx, initial.ChallengeId, proof); !errors.Is(err, ErrExpired) {
		t.Fatal("an ordinary mistyped code was accepted", err)
	}
	provider.decision = &providerFailure{reason: "frequency_limit"}
	request.SendIntentId = uuid.New()
	if _, err = service.Send(ctx, request); !errors.Is(err, ErrRate) || provider.sends != 2 {
		t.Fatal("supplier frequency refusal was lost", err)
	}
	proof.Code = "001234"
	if _, err = service.Verify(ctx, initial.ChallengeId, proof); err != nil {
		t.Fatal("a rejected resend replaced the previous proof", err)
	}
	provider.decision = nil
	short := wire.SmsIntent{AttemptId: uuid.New(), SendIntentId: uuid.New(), Phone: second, AttemptExpiresAt: time.Now().Add(2 * time.Second)}
	expiring, err := service.Send(ctx, short)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(expiring.ExpiresAt) + 30*time.Millisecond)
	otherProof := wire.SmsProof{AttemptId: short.AttemptId, Code: "001234"}
	if _, err = service.Verify(ctx, expiring.ChallengeId, otherProof); !errors.Is(err, ErrExpired) {
		t.Fatal("an expired form allowed verification", err)
	}
	request.SendIntentId = uuid.New()
	replacement, err := service.Send(ctx, request)
	if err != nil || replacement.ChallengeId == initial.ChallengeId {
		t.Fatal("resend did not create a fresh challenge", err)
	}
	proof.Code = "001234"
	if _, err = service.Verify(ctx, initial.ChallengeId, proof); !errors.Is(err, ErrExpired) {
		t.Fatal("the consumed challenge was reused", err)
	}
	if subject, err := service.Verify(ctx, replacement.ChallengeId, proof); err != nil || subject == uuid.Nil {
		t.Fatal("corrected code did not complete the current challenge", err)
	}
	var users int
	if err := service.DB.QueryRow(ctx, "SELECT count(*) FROM personal_workspaces").Scan(&users); err != nil || users != 0 {
		t.Fatal("the SMS service created a business workspace", err)
	}
}
