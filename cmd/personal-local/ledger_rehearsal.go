package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/personal/rehearsal"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/ownedcredential"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// This command has no destination, amount or DSN argument. Only the fixed
// daily source is readable. All writable business tables are freshly migrated
// under an operator-owned disposable namespace.
func dailyCreditSource(ctx context.Context) (*pgxpool.Pool, uuid.UUID, error) {
	api, err := os.Getwd()
	if err != nil {
		return nil, uuid.Nil, err
	}
	if exact, e := filepath.EvalSymlinks(api); e != nil || exact != api || filepath.Base(api) != "yijie-api" {
		return nil, uuid.Nil, errors.New("run in the original API checkout")
	}
	siblings := filepath.Dir(api)
	home := filepath.Join(siblings, "yijie-desktop", ".local", "demo-fast", "host-home")
	queue := filepath.Join(home, "turn-credit-delivery.db")
	if _, err := os.Lstat(queue); errors.Is(err, os.ErrNotExist) {
		userHome, e := os.UserHomeDir()
		if e != nil {
			return nil, uuid.Nil, e
		}
		root := filepath.Join(userHome, "Library", "Application Support", "ai.yijie.feat178", "environment")
		b, e := ownedcredential.ReadFile(filepath.Join(root, "active-account-cutover.json"), 2048)
		if e != nil {
			return nil, uuid.Nil, e
		}
		var marker struct{ Run uuid.UUID }
		if json.Unmarshal(b, &marker) != nil || marker.Run == uuid.Nil {
			return nil, uuid.Nil, errors.New("daily archive location unavailable")
		}
		queue = filepath.Join(filepath.Dir(home), ".account-archive", marker.Run.String(), "host-home", "turn-credit-delivery.db")
	}
	if exact, e := filepath.EvalSymlinks(queue); e != nil || exact != queue {
		return nil, uuid.Nil, errors.New("daily credit source unavailable")
	}
	raw, err := ownedcredential.ReadFile(filepath.Join(siblings, "yijie-infra", "environments", "local", "generated", "builtin-web", "postgres-dsn"), 4096)
	if err != nil {
		return nil, uuid.Nil, err
	}
	defer clear(raw)
	dsn := strings.TrimSpace(string(raw))
	u, e := url.Parse(dsn)
	if e != nil || u.Scheme != "postgres" || u.Host != "127.0.0.1:5432" || u.Path != "/yijie_api" || u.User == nil || u.User.Username() != "yijie" || u.RawQuery != "sslmode=disable" || u.Fragment != "" {
		return nil, uuid.Nil, errors.New("unexpected daily database")
	}
	cfg, e := pgxpool.ParseConfig(dsn)
	if e != nil || len(cfg.ConnConfig.Fallbacks) != 0 {
		return nil, uuid.Nil, errors.New("invalid daily database configuration")
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.ConnConfig.RuntimeParams["search_path"] = "pg_catalog, public"
	cfg.MaxConns = 3
	db, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		return nil, uuid.Nil, e
	}
	return db, uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-local-demo/"+home)), nil
}

type ledgerRehearsalReport struct {
	Version           int   `json:"schema_version"`
	SourceRevision    int64 `json:"source_revision"`
	SourceNet         int64 `json:"source_net"`
	Initial           int64 `json:"initial"`
	Staged            int64 `json:"staged"`
	StagedRows        int   `json:"staged_visible_rows"`
	Published         int64 `json:"published"`
	Replayed          int64 `json:"replayed"`
	PublishedRevision int64 `json:"published_revision"`
	ReplayRevision    int64 `json:"replay_revision"`
	ImportedRows      int   `json:"imported_rows"`
	ArchivedSum       int64 `json:"archived_sum"`
	OtherBalance      int64 `json:"other_balance"`
	OtherRows         int   `json:"other_imported_rows"`
	Sends             int   `json:"conversation_sends"`
	Transfers         int   `json:"transfer_postings"`
	Released          bool  `json:"schema_released"`
}

func rehearseDailyLedger(ctx context.Context, env pl.Environment, out io.Writer) (err error) {
	src, scope, err := dailyCreditSource(ctx)
	if err != nil {
		return err
	}
	defer src.Close()
	observer, err := personal.DedicatedPool(ctx, env.DSN)
	if err != nil {
		return err
	}
	defer observer.Close()
	scratch, err := rehearsal.Create(ctx, env.DSN)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, scratch.Close()) }()
	store := personal.Store{DB: scratch.Pool}
	open := func() (wire.PersonalWorkspace, error) {
		ws, _, e := store.Open(ctx, authn.Identity{Issuer: "urn:yijie:isolated-ledger-rehearsal", Subject: uuid.NewString()})
		return ws, e
	}
	owner, e := open()
	if e != nil {
		return e
	}
	other, e := open()
	if e != nil {
		return e
	}
	report := ledgerRehearsalReport{Version: 1}
	first, e := store.Credits(ctx, owner.UserId, owner.TenantId, nil)
	if e != nil {
		return e
	}
	report.Initial = first.BalanceHundredths
	migration := personal.LedgerRehearsal{Source: src, SourceScope: scope, Destination: store}
	check, e := migration.Stage(ctx, owner, uuid.New())
	if e != nil {
		return e
	}
	report.SourceRevision, report.SourceNet = check.OriginalRevision, check.Net
	stage, e := store.Credits(ctx, owner.UserId, owner.TenantId, nil)
	if e != nil {
		return e
	}
	report.Staged = stage.BalanceHundredths
	book, e := store.Postings(ctx, owner.UserId, owner.TenantId, "imported", 50, "")
	if e != nil {
		return e
	}
	report.StagedRows = len(book.Items)
	if _, e = migration.Publish(ctx, owner, uuid.New()); e != nil {
		return e
	}
	current, e := store.Credits(ctx, owner.UserId, owner.TenantId, nil)
	if e != nil {
		return e
	}
	report.Published, report.PublishedRevision = current.BalanceHundredths, current.Revision
	if _, e = migration.Publish(ctx, owner, uuid.New()); e != nil {
		return e
	}
	current, e = store.Credits(ctx, owner.UserId, owner.TenantId, nil)
	if e != nil {
		return e
	}
	report.Replayed, report.ReplayRevision = current.BalanceHundredths, current.Revision
	cursor := ""
	for {
		book, e = store.Postings(ctx, owner.UserId, owner.TenantId, "imported", 32, cursor)
		if e != nil {
			return e
		}
		for _, entry := range book.Items {
			report.ImportedRows++
			report.ArchivedSum += entry.DeltaHundredths
		}
		if book.NextCursor == nil {
			break
		}
		cursor = *book.NextCursor
	}
	book, e = store.Postings(ctx, other.UserId, other.TenantId, "imported", 50, "")
	if e != nil {
		return e
	}
	report.OtherRows = len(book.Items)
	current, e = store.Credits(ctx, other.UserId, other.TenantId, nil)
	if e != nil {
		return e
	}
	report.OtherBalance = current.BalanceHundredths
	if e = scratch.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM personal_conversation_sends),
		(SELECT count(*) FROM demo_credit_postings WHERE posting_key LIKE 'demo_import/%')`).Scan(&report.Sends, &report.Transfers); e != nil {
		return e
	}
	if e = scratch.Close(); e != nil {
		return e
	}
	report.Released, e = scratch.HasBeenReleased(ctx, observer)
	if e != nil {
		return e
	}
	return json.NewEncoder(out).Encode(report)
}
