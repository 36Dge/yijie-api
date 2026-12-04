package main

import (
	"context"
	"log"
	"net/http"
	"path/filepath"
	"time"

	"github.com/36Dge/yijie-api/internal/app"
	"github.com/36Dge/yijie-api/internal/interfaces/publicapi"
	authapp "github.com/36Dge/yijie-api/internal/modules/authorization/application"
	authpg "github.com/36Dge/yijie-api/internal/modules/authorization/infrastructure/postgres"
	identities "github.com/36Dge/yijie-api/internal/modules/identity/application"
	idpg "github.com/36Dge/yijie-api/internal/modules/identity/infrastructure/postgres"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	tenants "github.com/36Dge/yijie-api/internal/modules/tenancy/application"
	tenantpg "github.com/36Dge/yijie-api/internal/modules/tenancy/infrastructure/postgres"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/jackc/pgx/v5/pgxpool"
)

func mountPersonalWeb(mux *http.ServeMux, pool *pgxpool.Pool, verifier personal.Verifier, home string) (pl.Endpoint, error) {
	tenancy := tenants.New(tenantpg.New(pool))
	permissions := authapp.New(authpg.New(pool))
	access := publicapi.NewAccessHandler(verifier, identities.New(idpg.New(pool)), tenancy, permissions, nil)
	root := filepath.Join(home, "web")
	c := app.WebConfig{Enabled: true, DailyTenantCalls: 100, ExecutorOrigin: "https://127.0.0.1:19449", InternalAddress: "127.0.0.1:19450",
		CertificatePath: filepath.Join(root, "api.pem"), KeyPath: filepath.Join(root, "api.key"), CAPath: filepath.Join(root, "ca.pem")}
	public, private, err := app.NewBuiltinWeb(c, pool, access.WebIdentity(tenancy, permissions), access.WebRevocationIdentity(tenancy))
	if err != nil {
		return pl.Endpoint{}, err
	}
	public.Register(mux)
	return pl.Endpoint{Port: "19450", TLS: private.TLSConfig, Handler: private.Handler}, nil
}

func startWebCreditReconciliation(parent context.Context, store personal.Store) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			if err := store.ReconcileWebCredits(ctx); err != nil && ctx.Err() == nil {
				log.Print("personal-local: web credit reconciliation will retry")
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
