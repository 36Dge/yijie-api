//go:build personalintegration

package personalsms

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalsms"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
)

func TestRehearsalDispatchAuthorization(t *testing.T) {
	ctx := context.Background()
	db := personaltest.Pool(t)
	cfg := Config{Campaign: uuid.New(), Limit: 10, IndexKey: make([]byte, 32)}
	if err := PrepareBudget(ctx, db, cfg, ""); err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := uuid.New()
	if err := os.MkdirAll(filepath.Join(dir, "qualification", run.String()), 0700); err != nil {
		t.Fatal(err)
	}
	budget := func(one bool) *RehearsalBudget {
		b, e := NewRehearsalBudget(dir, run, one)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	provider := &localProvider{}
	s := Service{DB: db, Provider: provider, Config: cfg, OpenRegistration: true, RehearsalBudget: budget(false)}
	first, second := smsIntent("+8610000000000"), smsIntent("+8610000000001")
	if _, err := s.Send(ctx, first); !errors.Is(err, ErrBudget) || provider.sends != 0 {
		t.Fatal("zero budget permitted dispatch")
	}
	s.RehearsalBudget = budget(true)
	type call struct {
		request   wire.SmsIntent
		challenge wire.SmsChallenge
		err       error
	}
	results := make(chan call, 2)
	for _, in := range []wire.SmsIntent{first, second} {
		go func() { c, e := s.Send(ctx, in); results <- call{in, c, e} }()
	}
	var win call
	denied := 0
	for range 2 {
		v := <-results
		switch {
		case v.err == nil:
			win = v
		case errors.Is(v.err, ErrBudget):
			denied++
		default:
			t.Fatal(v.err)
		}
	}
	if denied != 1 || provider.sends != 1 {
		t.Fatal("concurrent tabs exceeded the authorization")
	}
	s.RehearsalBudget = budget(true)
	if got, e := s.Send(ctx, win.request); e != nil || got.ChallengeId != win.challenge.ChallengeId {
		t.Fatal("retry lost original challenge", e)
	}
	if _, e := s.Send(ctx, smsIntent(win.request.Phone)); !errors.Is(e, ErrBudget) {
		t.Fatal("restart renewed the allowance", e)
	}
	if _, e := s.Verify(ctx, win.challenge.ChallengeId, wire.SmsProof{AttemptId: win.request.AttemptId, Code: "001234"}); e != nil {
		t.Fatal("approved verification failed", e)
	}
	var used int
	if err := db.QueryRow(ctx, "SELECT used FROM personal_sms_budgets WHERE campaign=$1", cfg.Campaign).Scan(&used); err != nil || used != 1 || provider.sends != 1 {
		t.Fatal("unexpected billed attempts", err)
	}
}
