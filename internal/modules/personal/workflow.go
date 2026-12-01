package personal

import (
	"context"
	"errors"
	"net/http"

	authz "github.com/36Dge/yijie-api/internal/modules/authorization/domain"
	"github.com/36Dge/yijie-api/internal/modules/workflows/application"
	"github.com/36Dge/yijie-api/internal/modules/workflows/domain"
	workflowdb "github.com/36Dge/yijie-api/internal/modules/workflows/infrastructure/postgres"
	workflowhttp "github.com/36Dge/yijie-api/internal/modules/workflows/interfaces/http"
	"github.com/jackc/pgx/v5"
)

// WorkflowRoutes assembles the existing workflow service with personal OAuth
// authentication and the actual Coze user/space belonging to each workspace.
func (a API) WorkflowRoutes(engine domain.Engine, epoch string) http.Handler {
	repo := workflowdb.New(a.Store.DB)
	service := application.New(repo, engine, epoch)
	handler := workflowhttp.New(service, "", epoch, nil)
	return handler.PersonalRoutes(func(r *http.Request) (context.Context, error) {
		user, tenant, err := a.requestWorkspace(r)
		if err != nil {
			return nil, domain.Fail("unauthorized")
		}
		err = pgx.BeginFunc(r.Context(), a.Store.DB, func(tx pgx.Tx) error {
			_, _, _, e := lockAccount(r.Context(), tx, user, tenant, authz.WorkspaceUse)
			return e
		})
		if err != nil {
			if errors.Is(err, ErrDenied) || errors.Is(err, ErrMissing) {
				return nil, domain.Fail("unauthorized")
			}
			return nil, domain.Fail("service_unavailable")
		}
		ctx, err := domain.PersonalContext(r.Context(), user, tenant)
		if err != nil {
			return nil, err
		}
		if _, err = repo.Principal(ctx); err != nil {
			var f *domain.Failure
			if !errors.As(err, &f) || f.Code != "resource_not_found" {
				return nil, err
			}
			if _, err = service.Execute(ctx, domain.Request{Action: "principal"}); err != nil {
				return nil, err
			}
		}
		return ctx, nil
	})
}
