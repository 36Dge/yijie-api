package personalsms

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	wire "github.com/36Dge/yijie-api/internal/contracts/personalsms"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"time"
)

var (
	ErrInvalid = errors.New("invalid verification request")
	ErrExpired = errors.New("verification unavailable")
	ErrBudget  = fmt.Errorf("operator SMS budget: %w", ErrRate)
	ErrRate    = errors.New("verification limited")
	ErrUnknown = errors.New("verification result unknown")
)

type Service struct {
	DB               *pgxpool.Pool
	Config           Config
	Provider         Provider
	OpenRegistration bool
	RehearsalBudget  *RehearsalBudget
}

func (s Service) Send(ctx context.Context, in wire.SmsIntent) (out wire.SmsChallenge, err error) {
	if in.AttemptId == uuid.Nil || in.SendIntentId == uuid.Nil || !phonePattern.MatchString(in.Phone) {
		return out, ErrInvalid
	}
	key := s.Config.key(in.Phone)
	if !s.OpenRegistration && !s.Config.allowed(key) {
		return out, ErrExpired
	}
	cipher, e := s.Config.aead()
	if e != nil {
		return out, e
	}
	dispatch := false
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// Serialize only retries of the same intent. Independent send decisions
		// belong to the provider, including concurrent requests for one number.
		if _, e := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1::text, 179))", in.SendIntentId.String()); e != nil {
			return e
		}
		var now time.Time
		if e := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); e != nil {
			return e
		}
		if !in.AttemptExpiresAt.After(now) || in.AttemptExpiresAt.After(now.Add(6*time.Minute)) {
			return ErrExpired
		}
		if _, e := tx.Exec(ctx, "INSERT INTO personal_sms_ledger(phone_key) VALUES($1) ON CONFLICT DO NOTHING", key); e != nil {
			return e
		}
		var previousAttempt uuid.UUID
		var previousKey []byte
		var phase string
		var issue *string
		e := tx.QueryRow(ctx, "SELECT id,attempt_id,phone_key,phase,send_issue,expires_at,resend_at FROM personal_sms_challenges WHERE intent_id=$1", in.SendIntentId).Scan(&out.ChallengeId, &previousAttempt, &previousKey, &phase, &issue, &out.ExpiresAt, &out.ResendAt)
		if e == nil {
			if previousAttempt != in.AttemptId || !bytes.Equal(previousKey, key) {
				return ErrExpired
			}
			if phase == "sent" && out.ExpiresAt.After(now) {
				return nil
			}
			if phase == "unknown" && issue != nil {
				return &providerFailure{reason: *issue, ambiguous: true}
			}
			if phase == "sending" || phase == "unknown" {
				return ErrUnknown
			}
			if phase == "rejected" && issue != nil {
				return &providerFailure{reason: *issue}
			}
			return ErrExpired
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if s.RehearsalBudget != nil {
			if e = s.RehearsalBudget.reserve(in.SendIntentId); e != nil {
				return e
			}
		}
		out = wire.SmsChallenge{ChallengeId: uuid.New(), ExpiresAt: in.AttemptExpiresAt, ResendAt: now}
		if max := now.Add(5 * time.Minute); out.ExpiresAt.After(max) {
			out.ExpiresAt = max
		}
		box := cipher.Seal(nil, nil, []byte(in.Phone), out.ChallengeId[:])
		if _, e = tx.Exec(ctx, `INSERT INTO personal_sms_challenges(id,attempt_id,intent_id,phone_key,phase,expires_at,resend_at,phone_box) VALUES($1,$2,$3,$4,'sending',$5,$6,$7)`, out.ChallengeId, in.AttemptId, in.SendIntentId, key, out.ExpiresAt, out.ResendAt, box); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, `INSERT INTO personal_sms_budgets(campaign,used) VALUES($1,1)
            ON CONFLICT(campaign) DO UPDATE SET used=personal_sms_budgets.used+1`, s.Config.Campaign); e != nil {
			return e
		}
		dispatch = true
		return nil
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
			verdict = failure
			if !errors.Is(verdict, ErrUnknown) {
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
		e := tx.QueryRow(ctx, `UPDATE personal_sms_challenges SET phase='verifying'
			WHERE id=$1 AND attempt_id=$2 AND phase='sent' AND expires_at>now()
			RETURNING phone_key,phone_box`, id, in.AttemptId).Scan(&key, &box)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrExpired
		}
		if e != nil {
			return e
		}
		if !s.OpenRegistration && !s.Config.allowed(key) {
			return ErrExpired
		}
		return nil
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
		phase := "consumed"
		if providerErr != nil {
			phase, verdict = "unknown", ErrUnknown
			var failure *providerFailure
			if errors.As(providerErr, &failure) {
				verdict = failure
				if !errors.Is(verdict, ErrUnknown) {
					phase = "sent"
				}
			}
		} else if !ok {
			phase, verdict = "sent", &providerFailure{reason: "verification_failed"}
		}
		tag, e := tx.Exec(finish, `UPDATE personal_sms_challenges SET phase=$2,phone_box=CASE WHEN $2='sent' THEN phone_box END WHERE id=$1 AND phase='verifying' AND expires_at>now()`, id, phase)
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
