package personalsms

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// All funding decisions lock the campaign. Ordinary reservations keep the legacy counter.
func lockBudget(ctx context.Context, tx pgx.Tx, c Config) (int, time.Time, error) {
	if _, err := tx.Exec(ctx, "INSERT INTO personal_sms_budgets(campaign) VALUES($1) ON CONFLICT DO NOTHING", c.Campaign); err != nil {
		return 0, time.Time{}, err
	}
	var used int
	var now time.Time
	err := tx.QueryRow(ctx, "SELECT used,clock_timestamp() FROM personal_sms_budgets WHERE campaign=$1 FOR UPDATE", c.Campaign).Scan(&used, &now)
	return used, now, err
}

// Caller holds the campaign lock. The first open period inherits all FEAT-178
// usage. Later periods need an explicit operator allocation for the current UTC month.
func remainingInPeriod(ctx context.Context, tx pgx.Tx, c Config, used int, month string, renew bool) (int, error) {
	var period string
	var start, capacity int
	err := tx.QueryRow(ctx, `SELECT to_char(period_start,'YYYY-MM'),used_before,capacity
		FROM personal_sms_budget_periods WHERE campaign=$1 ORDER BY period_start DESC LIMIT 1`, c.Campaign).Scan(&period, &start, &capacity)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		start = 0
	case err != nil:
		return 0, err
	case start > used || period > month:
		return 0, ErrIdentityRecovery
	case period == month:
		if renew && capacity != c.Limit {
			if _, err := tx.Exec(ctx, "UPDATE personal_sms_budget_periods SET capacity=$3 WHERE campaign=$1 AND period_start=$2::date", c.Campaign, month+"-01", c.Limit); err != nil {
				return 0, err
			}
			capacity = c.Limit
		}
		return max(0, capacity-(used-start)), nil
	case !renew:
		return 0, nil
	default:
		start = used
	}
	_, err = tx.Exec(ctx, `INSERT INTO personal_sms_budget_periods(campaign,period_start,used_before,capacity)
		VALUES($1,$2::date,$3,$4)`, c.Campaign, month+"-01", start, c.Limit)
	return max(0, c.Limit-(used-start)), err
}

// Starting the service establishes the initial period. Only an explicit operator
// renewal for the named month can extend it. Repeating it never clears usage.
func PrepareBudget(ctx context.Context, db *pgxpool.Pool, c Config, renewalMonth string) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		used, now, err := lockBudget(ctx, tx, c)
		if err != nil {
			return err
		}
		month := now.UTC().Format("2006-01")
		if renewalMonth != "" && renewalMonth != month {
			return ErrInvalid
		}
		_, err = remainingInPeriod(ctx, tx, c, used, month, renewalMonth != "")
		return err
	})
}
