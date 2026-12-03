package personal

import (
	"context"
	"errors"
	"net/http"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	perms "github.com/36Dge/yijie-api/internal/modules/authorization/domain"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	claimBalanceThreshold = 1000 // integer hundredths of a point
	claimAward            = 5000
	claimLifetimeLimit    = 4
)

func claimAllowance(ctx context.Context, tx pgx.Tx, user uuid.UUID) (wire.CreditClaimAllowance, error) {
	out := wire.CreditClaimAllowance{ThresholdHundredths: claimBalanceThreshold, AmountHundredths: claimAward, LifetimeLimit: claimLifetimeLimit}
	err := tx.QueryRow(ctx, "SELECT count(*) FROM personal_credit_claims WHERE user_id=$1", user).Scan(&out.ClaimedCount)
	return out, err
}

type claimConflict wire.CreditClaimConflictCode

func (e claimConflict) Error() string { return string(e) }

func (a API) claimCredits(w http.ResponseWriter, r *http.Request, user, tenant uuid.UUID) error {
	key, err := oneUUID(r.Header.Values("Idempotency-Key"))
	var in wire.CreditClaimRequest
	if err != nil || r.URL.RawQuery != "" || readJSON(w, r, &in) != nil || in.ExpectedRevision < 1 || in.ExpectedRevision > turncredits.MaxSafeHundredths {
		return ErrInvalid
	}
	receipt, created, err := a.Store.claimCredits(r.Context(), user, tenant, key, in.ExpectedRevision)
	var conflict claimConflict
	if errors.As(err, &conflict) {
		respond(w, http.StatusConflict, wire.CreditClaimConflict{Code: wire.CreditClaimConflictCode(conflict)})
		return nil
	}
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	respond(w, status, receipt)
	return nil
}

func (s Store) claimCredits(ctx context.Context, user, tenant, key uuid.UUID, expected int64) (receipt wire.PersonalCreditClaim, created bool, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// personal_workspaces has one account per user. All grants and charges lock that account.
		scope, balance, revision, err := lockAccount(ctx, tx, user, tenant, perms.TaskCreate)
		if err != nil {
			return err
		}
		receipt.OperationId = key
		err = tx.QueryRow(ctx, `SELECT c.claim_number,c.revision,c.balance_after,p.delta
			FROM personal_credit_claims c JOIN demo_credit_postings p USING (scope,revision)
			WHERE c.user_id=$1 AND c.operation_id=$2`, user, key).
			Scan(&receipt.ClaimNumber, &receipt.Revision, &receipt.BalanceHundredths, &receipt.AmountHundredths)
		if err == nil {
			if receipt.Revision-1 != expected {
				return claimConflict(wire.CreditClaimConflictCodeIdempotencyConflict)
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		allowance, err := claimAllowance(ctx, tx, user)
		if err != nil {
			return err
		}
		switch {
		case allowance.ClaimedCount >= allowance.LifetimeLimit:
			return claimConflict(wire.CreditClaimConflictCodeClaimLimitReached)
		case balance >= allowance.ThresholdHundredths:
			return claimConflict(wire.CreditClaimConflictCodeBalanceNotEligible)
		case revision != expected:
			return claimConflict(wire.CreditClaimConflictCodeClaimSnapshotChanged)
		}
		var staged bool
		err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM personal_daily_cutovers WHERE user_id=$1 AND tenant_id=$2 AND stage='staged')", user, tenant).Scan(&staged)
		if err != nil {
			return err
		}
		if staged {
			return errors.New("personal ledger cutover in progress")
		}
		receipt.AmountHundredths = allowance.AmountHundredths
		receipt.BalanceHundredths = balance + allowance.AmountHundredths
		receipt.ClaimNumber = allowance.ClaimedCount + 1
		receipt.Revision, err = appendTransfer(ctx, tx, scope, balance, revision, allowance.AmountHundredths, "credit_claim/"+key.String())
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO personal_credit_claims(user_id,tenant_id,scope,operation_id,claim_number,revision,balance_after)
			VALUES($1,$2,$3,$4,$5,$6,$7)`, user, tenant, scope, key, receipt.ClaimNumber, receipt.Revision, receipt.BalanceHundredths)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO audit_logs(tenant_id,actor_type,actor_id,action,resource_type,resource_key,request_id,outcome)
			VALUES($1,'user',$2,'personal_credit_claim.granted','credit_claim',$3,$3,'success')`, tenant, user.String(), key.String())
		created = err == nil
		return err
	})
	return
}
