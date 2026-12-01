package personal

import (
	"context"
	"errors"
	"fmt"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	authz "github.com/36Dge/yijie-api/internal/modules/authorization/domain"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const SignupAwardHundredths int64 = 3000

var ErrDenied = errors.New("personal access denied")
var ErrConflict = errors.New("personal send conflicts")
var ErrMissing = errors.New("personal resource missing")

type Store struct{ DB *pgxpool.Pool }

func (s Store) Open(ctx context.Context, principal authn.Identity) (ws wire.PersonalWorkspace, created bool, err error) {
	if principal.Issuer == "" || principal.Subject == "" {
		return ws, false, ErrDenied
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// A lock exists even before the first identity row does. A hash collision
		// serializes two independent users; the full pair remains the unique key.
		if _, e := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", fmt.Sprintf("%d:%s%s", len(principal.Issuer), principal.Issuer, principal.Subject)); e != nil {
			return e
		}
		var status string
		e := tx.QueryRow(ctx, `SELECT u.id,u.status FROM user_identities i JOIN users u ON u.id=i.user_id
    WHERE i.issuer=$1 AND i.subject=$2 FOR SHARE OF u`, principal.Issuer, principal.Subject).Scan(&ws.UserId, &status)
		if e == nil {
			if status != "active" {
				return ErrDenied
			}
			e = tx.QueryRow(ctx, `SELECT p.tenant_id FROM personal_workspaces p JOIN tenants t ON t.id=p.tenant_id
     JOIN tenant_memberships m ON (m.tenant_id,m.user_id)=(p.tenant_id,p.user_id)
     JOIN demo_credit_accounts a ON (a.scope,a.owner_id,a.tenant_id)=(p.credit_scope,p.user_id,p.tenant_id)
     JOIN demo_credit_postings g ON g.scope=a.scope AND g.posting_key='signup_award' AND g.delta=3000 AND g.revision=1
     WHERE p.user_id=$1 AND t.status='active' AND m.status='active' FOR SHARE OF t,m`, ws.UserId).Scan(&ws.TenantId)
			if errors.Is(e, pgx.ErrNoRows) {
				return ErrDenied
			}
			return e
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		ws.UserId = uuid.New()
		ws.TenantId = uuid.New()
		role, scope := uuid.New(), uuid.New()
		for _, step := range []struct {
			sql  string
			args []any
		}{
			{"INSERT INTO users(id) VALUES($1)", []any{ws.UserId}},
			{"INSERT INTO user_identities(user_id,issuer,subject) VALUES($1,$2,$3)", []any{ws.UserId, principal.Issuer, principal.Subject}},
			{"INSERT INTO tenants(id,name) VALUES($1,'个人工作空间')", []any{ws.TenantId}},
			{"INSERT INTO tenant_memberships(tenant_id,user_id) VALUES($1,$2)", []any{ws.TenantId, ws.UserId}},
			{"INSERT INTO roles(id,tenant_id,role_key,name,is_system) VALUES($1,$2,'tenant_owner','个人空间所有者',true)", []any{role, ws.TenantId}},
			{"INSERT INTO membership_roles(tenant_id,user_id,role_id) VALUES($1,$2,$3)", []any{ws.TenantId, ws.UserId, role}},
			{"INSERT INTO demo_credit_accounts(scope,owner_id,tenant_id,balance,revision) VALUES($1,$2,$3,$4,1)", []any{scope, ws.UserId, ws.TenantId, SignupAwardHundredths}},
			{"INSERT INTO personal_workspaces(user_id,tenant_id,credit_scope) VALUES($1,$2,$3)", []any{ws.UserId, ws.TenantId, scope}},
			{"INSERT INTO demo_credit_postings(scope,posting_key,delta,revision) VALUES($1,'signup_award',$2,1)", []any{scope, SignupAwardHundredths}},
			{`INSERT INTO audit_logs(tenant_id,actor_type,actor_id,action,resource_type,resource_key,request_id,outcome)
     VALUES($1,'user',$2,'personal_workspace.open','personal_workspace',$3,$4,'success')`, []any{ws.TenantId, ws.UserId.String(), ws.TenantId.String(), uuid.NewString()}},
		} {
			if _, e = tx.Exec(ctx, step.sql, step.args...); e != nil {
				return e
			}
		}
		for _, perm := range authz.PersonalOwnerPermissions() {
			if _, e = tx.Exec(ctx, "INSERT INTO role_permissions(tenant_id,role_id,permission_key) VALUES($1,$2,$3)", ws.TenantId, role, string(perm)); e != nil {
				return e
			}
		}
		created = true
		return nil
	})
	return
}
