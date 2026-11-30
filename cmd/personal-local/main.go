package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/36Dge/yijie-api/internal/interfaces/publicapi"
	authapp "github.com/36Dge/yijie-api/internal/modules/authorization/application"
	authpg "github.com/36Dge/yijie-api/internal/modules/authorization/infrastructure/postgres"
	identities "github.com/36Dge/yijie-api/internal/modules/identity/application"
	idpg "github.com/36Dge/yijie-api/internal/modules/identity/infrastructure/postgres"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	taskapp "github.com/36Dge/yijie-api/internal/modules/tasks/application"
	taskpg "github.com/36Dge/yijie-api/internal/modules/tasks/infrastructure/postgres"
	tenants "github.com/36Dge/yijie-api/internal/modules/tenancy/application"
	tenantpg "github.com/36Dge/yijie-api/internal/modules/tenancy/infrastructure/postgres"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http"
	"os"
)

func accountRoutes(pool *pgxpool.Pool, verifier *authn.Verifier) *http.ServeMux {
	users := identities.New(idpg.New(pool))
	tenancy := tenants.New(tenantpg.New(pool))
	permissions := authapp.New(authpg.New(pool))
	access := publicapi.NewAccessHandler(verifier, users, tenancy, permissions, nil)
	taskReader := publicapi.NewSecureTaskHandler(access, tenancy, permissions, taskapp.NewSecure(taskpg.New(pool)))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/me/tenants", access.ListMyTenants)
	mux.HandleFunc("GET /v1/me/capabilities", access.GetMyCapabilities)
	mux.HandleFunc("GET /v2/tasks/{task_id}", taskReader.GetTask)
	personal.API{Store: personal.Store{DB: pool}, Tokens: verifier, Users: users}.Register(mux)
	return mux
}

func run() error {
	if len(os.Args) != 2 || (os.Args[1] != "migrate" && os.Args[1] != "serve") {
		return errors.New("expected migrate or serve")
	}
	env, e := pl.Load()
	if e != nil {
		return e
	}
	ctx := context.Background()
	if os.Args[1] == "migrate" {
		return personal.Migrate(ctx, env.DSN)
	}
	pool, e := personal.DedicatedPool(ctx, env.DSN)
	if e != nil {
		return e
	}
	defer pool.Close()
	var ready bool
	if e = pool.QueryRow(ctx, "SELECT to_regclass('personal_conversation_sends') IS NOT NULL").Scan(&ready); e != nil || !ready {
		return errors.New("personal schema is not ready")
	}
	client, e := authn.NewLocalLabPinnedCAHTTPClient(env.CA, env.Pin)
	if e != nil {
		return e
	}
	defer client.CloseIdleConnections()
	keys, e := authn.NewRemoteKeySet(ctx, pl.Issuer+"/protocol/openid-connect/certs", client)
	if e != nil {
		return errors.New("personal realm signing keys unavailable")
	}
	defer keys.Close(ctx)
	verifier, e := authn.NewPersonalVerifier(pl.Issuer, pl.ClientID, keys)
	if e != nil {
		return e
	}
	mux := accountRoutes(pool, verifier)
	store := personal.Store{DB: pool}
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if pool.Ping(r.Context()) != nil {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	})
	external, e := env.TLS(false)
	if e != nil {
		return e
	}
	internal, e := env.TLS(true)
	if e != nil {
		return e
	}
	return pl.Serve(ctx, pl.Endpoint{Port: "19443", TLS: external, Handler: mux}, pl.Endpoint{Port: "19444", TLS: internal, Handler: store.PrivateHandler()})
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, "personal-local: initialization or service failed")
		os.Exit(1)
	}
}
