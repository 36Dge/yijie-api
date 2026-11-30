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
	if _, e = s.Send(ctx, in); !errors.Is(e, ErrRate) || p.sends != 1 {
		t.Fatal("durable budget was not enforced", e)
	}
	var n int
	if e = s.DB.QueryRow(ctx, "SELECT count(*) FROM personal_sms_challenges WHERE phone_box IS NOT NULL").Scan(&n); e != nil || n != 0 {
		t.Fatal("expired phone material retained")
	}
}
