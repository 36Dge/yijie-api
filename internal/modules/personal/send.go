package personal

import (
	"context"
	"encoding/json"
	"errors"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	perms "github.com/36Dge/yijie-api/internal/modules/authorization/domain"
	authpg "github.com/36Dge/yijie-api/internal/modules/authorization/infrastructure/postgres"
	tasks "github.com/36Dge/yijie-api/internal/modules/tasks/domain"
	taskpg "github.com/36Dge/yijie-api/internal/modules/tasks/infrastructure/postgres"
	tenancy "github.com/36Dge/yijie-api/internal/modules/tenancy/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Insufficient struct{ Balance, Revision int64 }

func (Insufficient) Error() string { return "insufficient_credits" }

// The tenant permission lock is shared with the existing authorization service.
// The credit account row is the same one settlement updates.
func lockAccount(ctx context.Context, tx pgx.Tx, user, tenant uuid.UUID, permission perms.Permission) (scope uuid.UUID, balance, revision int64, err error) {
	var membership tenancy.Scope
	membership.UserID = user
	membership.TenantID = tenant
	err = tx.QueryRow(ctx, `SELECT p.credit_scope,t.authorization_revision FROM personal_workspaces p
    JOIN users u ON u.id=p.user_id JOIN tenants t ON t.id=p.tenant_id
    JOIN tenant_memberships m ON (m.tenant_id,m.user_id)=(p.tenant_id,p.user_id)
    WHERE p.user_id=$1 AND p.tenant_id=$2 AND u.status='active' AND t.status='active' AND m.status='active'
    FOR SHARE OF u,m`, user, tenant).Scan(&scope, &membership.AuthorizationRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrDenied
	}
	if err != nil {
		return
	}
	err = authpg.LockPermission(ctx, tx, membership, permission)
	if errors.Is(err, perms.ErrDenied) {
		err = ErrDenied
	}
	if err != nil {
		return
	}
	err = tx.QueryRow(ctx, "SELECT balance,revision FROM demo_credit_accounts WHERE scope=$1 AND owner_id=$2 AND tenant_id=$3 FOR UPDATE", scope, user, tenant).Scan(&balance, &revision)
	return
}

func (s Store) Admit(ctx context.Context, user, tenant, key uuid.UUID, in wire.SendIntent) (out wire.SendAdmission, created bool, err error) {
	var title, model *string
	if in.Display != nil {
		if !validUsageDisplay(*in.Display) {
			return out, false, ErrInvalid
		}
		title, model = &in.Display.TaskTitle, in.Display.Model
	}
	if key == uuid.Nil || in.ConversationRef == uuid.Nil || in.IntentRevision == uuid.Nil || in.HostInstanceId == uuid.Nil || in.TaskId != nil && *in.TaskId == uuid.Nil {
		return out, false, ErrInvalid
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		_, balance, revision, e := lockAccount(ctx, tx, user, tenant, perms.TaskCreate)
		if e != nil {
			return e
		}
		var maintenance bool
		if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM personal_daily_cutovers WHERE user_id=$1 AND tenant_id=$2 AND stage='staged')", user, tenant).Scan(&maintenance); e != nil {
			return e
		}
		if maintenance {
			return ErrConflict
		}
		if in.TaskId != nil {
			var exists bool
			e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM personal_conversation_sends p JOIN tasks t ON t.id=p.task_id
   WHERE p.user_id=$1 AND p.tenant_id=$2 AND p.conversation_ref=$3 AND p.task_id=$4 AND p.existing_task_id IS NULL
   AND t.created_by_user_id=p.user_id AND t.tenant_id=p.tenant_id)`, user, tenant, in.ConversationRef, *in.TaskId).Scan(&exists)
			if e != nil {
				return e
			}
			if !exists {
				return ErrMissing
			}
		}
		var identical bool
		e = tx.QueryRow(ctx, `SELECT id,task_id,state,deadline,conversation_ref=$4 AND intent_revision=$5 AND host_instance_id=$6
    AND existing_task_id IS NOT DISTINCT FROM $7::uuid FROM personal_conversation_sends WHERE user_id=$1 AND tenant_id=$2 AND operation_id=$3`,
			user, tenant, key, in.ConversationRef, in.IntentRevision, in.HostInstanceId, in.TaskId).Scan(&out.SendId, &out.TaskId, &out.State, &out.ClaimDeadline, &identical)
		if e == nil {
			if !identical {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if balance <= 0 {
			return Insufficient{balance, revision}
		}
		if in.TaskId == nil {
			var exists bool
			if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM personal_conversation_sends WHERE tenant_id=$1 AND user_id=$2 AND conversation_ref=$3 AND existing_task_id IS NULL)", tenant, user, in.ConversationRef).Scan(&exists); e != nil {
				return e
			}
			if exists {
				return ErrConflict
			}
			input, e := json.Marshal(map[string]any{"schema_version": 1, "content_mode": "local_only", "client_reference_id": in.ConversationRef})
			if e != nil {
				return e
			}
			task, e := taskpg.InsertCreatorPrivateTask(ctx, tx, tasks.CreateSecureTask{SecureScope: tasks.SecureScope{TenantID: tenant.String(), UserID: user.String()}, TaskType: "conversation", Input: input, RequestID: key.String()})
			if e != nil {
				return e
			}
			out.TaskId, e = uuid.Parse(task.ID)
			if e != nil {
				return e
			}
		} else {
			out.TaskId = *in.TaskId
		}
		e = tx.QueryRow(ctx, `INSERT INTO personal_conversation_sends
   (user_id,tenant_id,operation_id,conversation_ref,intent_revision,host_instance_id,existing_task_id,task_id,state,deadline,usage_title,usage_model)
   VALUES($1,$2,$3,$4,$5,$6,$7,$8,'accepted',now()+interval '2 minutes',$9,$10) RETURNING id,state,deadline`,
			user, tenant, key, in.ConversationRef, in.IntentRevision, in.HostInstanceId, in.TaskId, out.TaskId, title, model).Scan(&out.SendId, &out.State, &out.ClaimDeadline)
		created = e == nil
		return e
	})
	return
}

var ErrInvalid = errors.New("invalid personal request")
var ErrClaimExpired = errors.New("personal claim expired")

func (s Store) ReadSend(ctx context.Context, user, tenant, id uuid.UUID) (out wire.SendAdmission, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, _, _, e := lockAccount(ctx, tx, user, tenant, perms.TaskRead); e != nil {
			return e
		}
		e := tx.QueryRow(ctx, `SELECT id,task_id,state,deadline FROM personal_conversation_sends WHERE id=$1 AND user_id=$2 AND tenant_id=$3`, id, user, tenant).Scan(&out.SendId, &out.TaskId, &out.State, &out.ClaimDeadline)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrMissing
		}
		return e
	})
	return
}

func (s Store) Credits(ctx context.Context, user, tenant uuid.UUID, send *uuid.UUID) (out wire.CreditSnapshot, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		scope, balance, revision, e := lockAccount(ctx, tx, user, tenant, perms.TaskRead)
		if e != nil {
			return e
		}
		out.BalanceHundredths = balance
		out.Revision = revision
		out.State = "unmetered"
		if send == nil {
			return nil
		}
		var thread, turn *uuid.UUID
		var state string
		e = tx.QueryRow(ctx, "SELECT thread_id,turn_id,state FROM personal_conversation_sends WHERE id=$1 AND user_id=$2 AND tenant_id=$3", *send, user, tenant).Scan(&thread, &turn, &state)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrMissing
		}
		if e != nil {
			return e
		}
		out.State = "pending"
		if thread == nil || turn == nil {
			if state == "closed" {
				zero := int64(0)
				out.State = "settled"
				out.PointsHundredths = &zero
			}
			return nil
		}
		root := creditRoot(*thread, *turn)
		e = tx.QueryRow(ctx, `SELECT CASE WHEN NOT EXISTS(SELECT 1 FROM demo_credit_operations o WHERE o.scope=t.scope AND o.turn_id=t.id AND o.receipt IS NULL)
    THEN t.points END FROM demo_credit_turns t WHERE scope=$1 AND id=$2 AND NOT orphan_child`, scope, root).Scan(&out.PointsHundredths)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		if out.PointsHundredths != nil {
			out.State = "settled"
		}
		return nil
	})
	return
}

func creditRoot(thread, turn uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-credit-turn-v1/"+thread.String()+"/"+turn.String()))
}
