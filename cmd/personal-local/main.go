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
	"github.com/36Dge/yijie-api/internal/modules/personal/rehearsal"
	taskapp "github.com/36Dge/yijie-api/internal/modules/tasks/application"
	taskpg "github.com/36Dge/yijie-api/internal/modules/tasks/infrastructure/postgres"
	tenants "github.com/36Dge/yijie-api/internal/modules/tenancy/application"
	tenantpg "github.com/36Dge/yijie-api/internal/modules/tenancy/infrastructure/postgres"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

func accountRoutes(pool *pgxpool.Pool, verifier personal.Verifier) *http.ServeMux {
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

func run() (returnErr error) {
	if len(os.Args) < 2 {
		return errors.New("account service action required")
	}
	mode := os.Args[1]
	if mode == "stage-cutover" || mode == "publish-cutover" {
		if len(os.Args) != 3 {
			return errors.New("a pre-approved local transfer run is required")
		}
	} else if mode == "serve-ledger-rehearsal" {
		if len(os.Args) != 5 {
			return errors.New("a run, previous receiver login and operator proof are required")
		}
	} else if len(os.Args) != 2 || (mode != "migrate" && mode != "serve" && mode != "rehearse-ledger") {
		return errors.New("unknown account service action")
	}
	env, e := pl.Load()
	if e != nil {
		return e
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if mode == "stage-cutover" || mode == "publish-cutover" {
		return realCutover(ctx, env, mode, os.Args[2])
	}
	if os.Args[1] == "rehearse-ledger" {
		return rehearseDailyLedger(ctx, env, os.Stdout)
	}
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
	var access personal.Verifier = verifier
	if mode == "serve-ledger-rehearsal" {
		run, er := uuid.Parse(os.Args[2])
		previous, ep := uuid.Parse(os.Args[3])
		decision, ed := uuid.Parse(os.Args[4])
		if er != nil || ep != nil || ed != nil || run == previous || run == uuid.Nil || previous == uuid.Nil || decision == uuid.Nil {
			return personal.ErrInvalid
		}
		dir := filepath.Join(env.Home, "qualification", run.String())
		if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
			return personal.ErrDenied
		}
		receiver, err := verifiedReceiver(ctx, pool, env, previous, decision)
		if err != nil {
			return err
		}
		src, scope, err := dailyCreditSource(ctx)
		if err != nil {
			return err
		}
		defer src.Close()
		if err = verifyLedgerSource(ctx, src, scope); err != nil {
			return err
		}
		access = receiverVerifier{verifier, receiver}
		live := pool
		scratch, err := rehearsal.Create(ctx, env.DSN)
		if err != nil {
			return err
		}
		pool = scratch.Pool
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := nativeLedgerTransition(runCtx, pool, src, scope, receiver, run, dir); err != nil && runCtx.Err() == nil {
				_ = writeReceipt(dir, "ledger-error.json", map[string]any{"run": run, "reason": "reconciliation_required"})
			}
		}()
		defer func() {
			cancel()
			<-done
			closeErr := scratch.Close()
			released, e := scratch.HasBeenReleased(context.Background(), live)
			if closeErr == nil && e == nil && released {
				e = writeReceipt(dir, "ledger-cleanup.json", map[string]any{"run": run, "schema_released": true})
			} else if e == nil && !released {
				e = errors.New("rehearsal cleanup pending")
			}
			returnErr = errors.Join(returnErr, closeErr, e)
		}()
	}
	mux := accountRoutes(pool, access)
	if directory := os.Getenv("YIJIE_PERSONAL_WORKFLOW_EDITOR_DIR"); mode == "serve" && directory != "" {
		if err := mountWorkflowShowcase(mux, directory, os.Getenv("YIJIE_PERSONAL_WORKFLOW_EDITOR_SHA256")); err != nil {
			fmt.Fprintln(os.Stderr, "personal-local: static workflow editor unavailable")
		}
	}
	if value := os.Getenv("YIJIE_ACCOUNT_PREVIEW_RUN"); mode == "serve" && value != "" {
		run, err := uuid.Parse(value)
		if err != nil {
			return err
		}
		if err = mountTransferPreview(ctx, mux, pool, access, env, run); err != nil {
			return err
		}
	}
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
	var publicHandler http.Handler = mux
	var privateHandler http.Handler = store.PrivateHandler()
	if mode == "serve-ledger-rehearsal" {
		publicHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && !(r.Method == http.MethodPost && r.URL.Path == "/v1/me/personal-workspace") {
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			mux.ServeHTTP(w, r)
		})
		privateHandler = http.NotFoundHandler()
	}
	endpoints := []pl.Endpoint{{Port: "19443", TLS: external, Handler: publicHandler}, {Port: "19444", TLS: internal, Handler: privateHandler}}
	if mode == "serve" && os.Getenv("YIJIE_PERSONAL_WEB") == "true" {
		web, err := mountPersonalWeb(mux, pool, access, env.Home)
		if err != nil {
			return err
		}
		endpoints = append(endpoints, web)
	}
	if mode == "serve" {
		stopCredits := startWebCreditReconciliation(ctx, store)
		defer stopCredits()
	}
	return pl.Serve(ctx, endpoints...)
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, "personal-local: initialization or service failed")
		os.Exit(1)
	}
}
