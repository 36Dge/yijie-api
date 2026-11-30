package personalsms

import (
	"bytes"
	"context"
	"errors"
	wire "github.com/36Dge/yijie-api/internal/contracts/personalsms"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"time"
)

var (
	ErrInvalid = errors.New("invalid verification request")
	ErrExpired = errors.New("verification unavailable")
	ErrRate    = errors.New("verification limited")
	ErrUnknown = errors.New("verification result unknown")
)

type Service struct {
	DB       *pgxpool.Pool
	Config   Config
	Provider Provider
}

func (s Service) Send(ctx context.Context, in wire.SmsIntent) (out wire.SmsChallenge, err error) {
	if in.AttemptId == uuid.Nil || in.SendIntentId == uuid.Nil || !phonePattern.MatchString(in.Phone) {
		return out, ErrInvalid
	}
	key := s.Config.key(in.Phone)
	if !s.Config.allowed(key) {
		return out, ErrExpired
	}
	cipher, e := s.Config.aead()
	if e != nil {
		return out, e
	}
	dispatch := false
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, "INSERT INTO personal_sms_budgets(campaign) VALUES($1) ON CONFLICT DO NOTHING", s.Config.Campaign); e != nil {
			return e
		}
		var used int
		var now time.Time
		if e := tx.QueryRow(ctx, "SELECT used,clock_timestamp() FROM personal_sms_budgets WHERE campaign=$1 FOR UPDATE", s.Config.Campaign).Scan(&used, &now); e != nil {
			return e
		}
		if !in.AttemptExpiresAt.After(now) || in.AttemptExpiresAt.After(now.Add(6*time.Minute)) {
			return ErrExpired
		}
		if _, e := tx.Exec(ctx, "INSERT INTO personal_sms_ledger(phone_key) VALUES($1) ON CONFLICT DO NOTHING", key); e != nil {
			return e
		}
		var active *uuid.UUID
		var next *time.Time
		if e := tx.QueryRow(ctx, "SELECT active_challenge,next_send FROM personal_sms_ledger WHERE phone_key=$1 FOR UPDATE", key).Scan(&active, &next); e != nil {
			return e
		}
		var previousAttempt uuid.UUID
		var previousKey []byte
		var phase string
		var issue *string
		e := tx.QueryRow(ctx, "SELECT id,attempt_id,phone_key,phase,send_issue,expires_at,resend_at FROM personal_sms_challenges WHERE intent_id=$1", in.SendIntentId).Scan(&out.ChallengeId, &previousAttempt, &previousKey, &phase, &issue, &out.ExpiresAt, &out.ResendAt)
		if e == nil {
			if previousAttempt != in.AttemptId || !bytes.Equal(previousKey, key) || active == nil || *active != out.ChallengeId {
				return ErrExpired
			}
			if phase == "sent" && out.ExpiresAt.After(now) {
				return nil
			}
			if phase == "sending" || phase == "unknown" {
				return ErrUnknown
			}
			if phase == "rejected" && issue != nil {
				return (&providerFailure{reason: *issue}).sendResult()
			}
			return ErrExpired
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if used >= s.Config.Limit || next != nil && next.After(now) {
			return ErrRate
		}
		var count int
		if e = tx.QueryRow(ctx, "SELECT count(*) FROM personal_sms_challenges WHERE phone_key=$1 AND issued_at>now()-interval '24 hours'", key).Scan(&count); e != nil {
			return e
		}
		if count >= 10 {
			return ErrRate
		}
		out = wire.SmsChallenge{ChallengeId: uuid.New(), ExpiresAt: in.AttemptExpiresAt, ResendAt: now.Add(time.Minute)}
		if max := now.Add(5 * time.Minute); out.ExpiresAt.After(max) {
			out.ExpiresAt = max
		}
		if active != nil {
			if _, e = tx.Exec(ctx, "UPDATE personal_sms_challenges SET phase='expired',phone_box=NULL WHERE id=$1 AND phase <> 'consumed'", *active); e != nil {
				return e
			}
		}
		box := cipher.Seal(nil, nil, []byte(in.Phone), out.ChallengeId[:])
		if _, e = tx.Exec(ctx, `INSERT INTO personal_sms_challenges(id,attempt_id,intent_id,phone_key,phase,expires_at,resend_at,phone_box) VALUES($1,$2,$3,$4,'sending',$5,$6,$7)`, out.ChallengeId, in.AttemptId, in.SendIntentId, key, out.ExpiresAt, out.ResendAt, box); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, "UPDATE personal_sms_ledger SET active_challenge=$2,next_send=$3 WHERE phone_key=$1", key, out.ChallengeId, out.ResendAt); e != nil {
			return e
		}
		_, e = tx.Exec(ctx, "UPDATE personal_sms_budgets SET used=used+1 WHERE campaign=$1", s.Config.Campaign)
		dispatch = e == nil
		return e
	})
	if err != nil || !dispatch {
		return out, err
	}
	e = s.Provider.Send(in.Phone, out.ChallengeId.String())
	phase := "sent"
	var issue *string
	var requestID *uuid.UUID
	var verdict error
	if e != nil {
		phase = "unknown"
		verdict = ErrUnknown
		var failure *providerFailure
		if errors.As(e, &failure) {
			issue = &failure.reason
			requestID = failure.requestID
			verdict = failure.sendResult()
			if verdict != ErrUnknown {
				phase = "rejected"
			}
		}
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tag, err := s.DB.Exec(finish, "UPDATE personal_sms_challenges SET phase=$2,send_issue=$3,send_request_id=$4,phone_box=CASE WHEN $2='sent' THEN phone_box END WHERE id=$1 AND phase='sending' AND expires_at>now()", out.ChallengeId, phase, issue, requestID)
	if err != nil || tag.RowsAffected() != 1 {
		return out, ErrUnknown
	}
	return out, verdict
}

func (s Service) Verify(ctx context.Context, id uuid.UUID, in wire.SmsProof) (subject uuid.UUID, err error) {
	if id == uuid.Nil || in.AttemptId == uuid.Nil || !codePattern.MatchString(in.Code) {
		return uuid.Nil, ErrInvalid
	}
	var key, box []byte
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "SELECT phone_key FROM personal_sms_challenges WHERE id=$1 AND attempt_id=$2", id, in.AttemptId).Scan(&key); e != nil {
			if errors.Is(e, pgx.ErrNoRows) {
				return ErrExpired
			}
			return e
		}
		if !s.Config.allowed(key) {
			return ErrExpired
		}
		var active *uuid.UUID
		var failures int
		var reset bool
		if e := tx.QueryRow(ctx, "SELECT active_challenge,failures,failure_window<=now()-interval '1 hour' FROM personal_sms_ledger WHERE phone_key=$1 FOR UPDATE", key).Scan(&active, &failures, &reset); e != nil {
			return e
		}
		if active == nil || *active != id {
			return ErrExpired
		}
		if !reset && failures >= 10 {
			return ErrRate
		}
		e := tx.QueryRow(ctx, `UPDATE personal_sms_challenges SET phase='verifying',failures=failures+1 WHERE id=$1 AND phase='sent' AND expires_at>now() AND failures<5 RETURNING phone_box`, id).Scan(&box)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrExpired
		}
		if e != nil {
			return e
		}
		_, e = tx.Exec(ctx, `UPDATE personal_sms_ledger SET failures=CASE WHEN $2 THEN 1 ELSE failures+1 END,
   failure_window=CASE WHEN $2 THEN now() ELSE failure_window END WHERE phone_key=$1`, key, reset)
		return e
	})
	if err != nil {
		return uuid.Nil, err
	}
	aead, e := s.Config.aead()
	if e != nil {
		return uuid.Nil, e
	}
	raw, e := aead.Open(nil, nil, box, id[:])
	if e != nil {
		return uuid.Nil, ErrUnknown
	}
	defer clear(raw)
	if !phonePattern.Match(raw) || !bytes.Equal(s.Config.key(string(raw)), key) {
		return uuid.Nil, ErrUnknown
	}
	ok, providerErr := s.Provider.Verify(string(raw), id.String(), in.Code)
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var verdict error
	err = pgx.BeginFunc(finish, s.DB, func(tx pgx.Tx) error {
		var active *uuid.UUID
		if e := tx.QueryRow(finish, "SELECT active_challenge FROM personal_sms_ledger WHERE phone_key=$1 FOR UPDATE", key).Scan(&active); e != nil {
			return e
		}
		if active == nil || *active != id {
			return ErrExpired
		}
		phase := "consumed"
		if providerErr != nil {
			phase = "unknown"
			verdict = ErrUnknown
		} else if !ok {
			phase = "sent"
			verdict = ErrExpired
		}
		tag, e := tx.Exec(finish, `UPDATE personal_sms_challenges SET phase=$2,phone_box=CASE WHEN $2='sent' AND failures<5 THEN phone_box END WHERE id=$1 AND phase='verifying' AND expires_at>now()`, id, phase)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return ErrExpired
		}
		if verdict != nil {
			return nil
		}
		e = tx.QueryRow(finish, "INSERT INTO personal_phone_subjects(phone_key) VALUES($1) ON CONFLICT(phone_key) DO UPDATE SET phone_key=EXCLUDED.phone_key RETURNING subject", key).Scan(&subject)
		if e != nil {
			return e
		}
		_, e = tx.Exec(finish, "UPDATE personal_sms_ledger SET failures=0,failure_window=now() WHERE phone_key=$1", key)
		return e
	})
	if err != nil {
		return uuid.Nil, err
	}
	return subject, verdict
}

func (s Service) Cleanup(ctx context.Context) error {
	_, e := s.DB.Exec(ctx, "UPDATE personal_sms_challenges SET phone_box=NULL,phase='expired' WHERE expires_at<=now() AND phone_box IS NOT NULL")
	if e != nil {
		return e
	}
	_, e = s.DB.Exec(ctx, "DELETE FROM personal_sms_challenges WHERE issued_at<now()-interval '25 hours'")
	return e
}
