package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	sms "github.com/36Dge/yijie-api/internal/modules/personalsms"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"io"
	"os"
	"runtime"
	"slices"
	"time"
)

func init() { runtime.LockOSThread() }
func run() error {
	if len(os.Args) != 2 {
		return errors.New("expected probe, setup, configure, authorize, status, diagnose, audit-recent-sends or serve")
	}
	attended := os.Args[1] == "setup" || os.Args[1] == "configure" || os.Args[1] == "authorize"
	if err := sms.SetKeychainInteraction(attended); err != nil {
		return err
	}
	switch os.Args[1] {
	case "probe":
		return sms.Probe()
	case "setup", "configure":
		env, e := pl.Load()
		if e != nil {
			return e
		}
		ctx := context.Background()
		db, e := personal.DedicatedPool(ctx, env.DSN)
		if e != nil {
			return e
		}
		defer db.Close()
		// Serialize the form and the database binding so two simultaneous
		// first-time dialogs cannot install different identity-index keys.
		lock, e := db.Begin(ctx)
		if e != nil {
			return e
		}
		defer lock.Rollback(ctx)
		var acquired bool
		if e = lock.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(178, 1)").Scan(&acquired); e != nil {
			return e
		}
		if !acquired {
			return errors.New("SMS configuration already in progress")
		}
		if e = sms.CheckProtectedIdentity(ctx, db); e != nil {
			return e
		}
		if os.Args[1] == "setup" {
			if _, e = sms.Load(); !errors.Is(e, sms.ErrUnconfigured) {
				return e
			}
		}
		if e = sms.Configure(); e != nil {
			return e
		}
		return sms.CheckProtectedIdentity(ctx, db)
	case "diagnose":
		c, e := sms.Load()
		if e != nil {
			return e
		}
		return sms.Diagnose(c, os.Stdout)
	case "check-signs":
		// Only public signature names from the operator's PNVS console enter stdin.
		c, e := sms.Load()
		if e != nil {
			return e
		}
		var approved []string
		if e = json.NewDecoder(io.LimitReader(os.Stdin, 4096)).Decode(&approved); e != nil || len(approved) == 0 {
			return errors.New("expected the approved PNVS signature list")
		}
		fmt.Printf("SMS_SIGN_CHECK approved=%t\n", slices.Contains(approved, c.Sign))
		return nil
	case "audit-recent-sends":
		c, e := sms.Load()
		if e != nil {
			return e
		}
		env, e := pl.Load()
		if e != nil {
			return e
		}
		ctx := context.Background()
		db, e := personal.DedicatedPool(ctx, env.DSN)
		if e != nil {
			return e
		}
		defer db.Close()
		return sms.AuditRecentSends(ctx, c, db, os.Stdout)
	case "status", "authorize":
		_, e := sms.Load()
		return e
	case "serve":
		env, e := pl.Load()
		if e != nil {
			return errors.New("personal environment unavailable")
		}
		c, e := sms.Load()
		if e != nil {
			return e
		}
		provider, e := sms.NewAliyun(c)
		if e != nil {
			return e
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		db, e := personal.DedicatedPool(ctx, env.DSN)
		if e != nil {
			return e
		}
		defer db.Close()
		if e = sms.CheckProtectedIdentity(ctx, db); e != nil {
			return e
		}
		s := sms.Service{DB: db, Config: c, Provider: provider}
		if e = s.Cleanup(ctx); e != nil {
			return errors.New("SMS state unavailable")
		}
		tlsConfig, e := env.TLS(true)
		if e != nil {
			return e
		}
		go func() {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					_ = s.Cleanup(ctx)
				}
			}
		}()
		return pl.Serve(ctx, pl.Endpoint{Port: "19445", TLS: tlsConfig, Handler: s.Handler()})
	}
	return errors.New("unknown SMS adapter operation")
}
func main() {
	if e := run(); e != nil {
		switch {
		case errors.Is(e, sms.ErrIdentityRecovery):
			fmt.Fprintln(os.Stderr, "SMS_IDENTITY_RECOVERY_REQUIRED")
			os.Exit(5)
		case errors.Is(e, sms.ErrCancelled):
			fmt.Fprintln(os.Stderr, "SMS_SETUP_CANCELLED")
			os.Exit(2)
		case errors.Is(e, sms.ErrSecureStore):
			fmt.Fprintln(os.Stderr, "SMS_LOGIN_KEYCHAIN_UNAVAILABLE:", e)
			os.Exit(3)
		case errors.Is(e, sms.ErrUnconfigured):
			fmt.Fprintln(os.Stderr, "SMS_SETUP_REQUIRED")
			os.Exit(4)
		default:
			fmt.Fprintln(os.Stderr, "SMS_ADAPTER_UNAVAILABLE")
			os.Exit(1)
		}
	}
	if os.Args[1] != "serve" {
		fmt.Println("OK")
	}
}
