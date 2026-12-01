package personalsms

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrIdentityRecovery = errors.New("the original protected SMS identity configuration must be restored")

func bindIdentity(ctx context.Context, db *pgxpool.Pool, c *Config) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, "LOCK TABLE personal_sms_identity_binding IN EXCLUSIVE MODE"); e != nil {
			return e
		}
		var prior []byte
		var campaign uuid.UUID
		e := tx.QueryRow(ctx, "SELECT fingerprint,campaign FROM personal_sms_identity_binding WHERE singleton").Scan(&prior, &campaign)
		if errors.Is(e, pgx.ErrNoRows) {
			var issued bool
			if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM personal_phone_subjects) OR EXISTS(SELECT 1 FROM personal_sms_budgets) OR EXISTS(SELECT 1 FROM personal_workspaces)").Scan(&issued); e != nil {
				return e
			}
			if issued {
				return ErrIdentityRecovery
			}
			if c == nil {
				return nil
			}
			digest := sha256.Sum256(c.IndexKey)
			_, e = tx.Exec(ctx, "INSERT INTO personal_sms_identity_binding VALUES(true,$1,$2)", digest[:], c.Campaign)
			return e
		}
		if e != nil {
			return e
		}
		if c == nil {
			return ErrIdentityRecovery
		}
		digest := sha256.Sum256(c.IndexKey)
		if campaign != c.Campaign || !hmac.Equal(prior, digest[:]) {
			return ErrIdentityRecovery
		}
		return nil
	})
}
func (c Config) CheckIdentity(ctx context.Context, db *pgxpool.Pool) error {
	return bindIdentity(ctx, db, &c)
}

func CheckProtectedIdentity(ctx context.Context, db *pgxpool.Pool) error {
	c, e := Load()
	if errors.Is(e, ErrUnconfigured) {
		return bindIdentity(ctx, db, nil)
	}
	if e != nil {
		return e
	}
	return bindIdentity(ctx, db, &c)
}
