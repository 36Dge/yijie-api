package turncredits

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	wire "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Each run uses a newly created, private PostgreSQL schema with the exact feature migration.
func TestLocalDemoSettlement(t *testing.T) {
	file := os.Getenv("YIJIE_CREDIT_TEST_DSN_FILE")
	if file == "" {
		t.Skip("local PostgreSQL not selected")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal("local database credential unavailable")
	}
	dsn := strings.TrimSpace(string(raw))
	ctx := context.Background()
	schema := "feat177_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("local PostgreSQL unavailable")
	}
	defer admin.Close(ctx)
	ident := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+ident+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid local PostgreSQL configuration")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	migration, err := os.ReadFile(filepath.Join("..", "..", "platform", "migrations", "sql", "00010_local_turn_credits.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, strings.Split(string(migration), "-- +goose Down")[0]); err != nil {
		t.Fatal(err)
	}
	policyMigration, err := os.ReadFile(filepath.Join("..", "..", "platform", "migrations", "sql", "00012_credit_exception_policy.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, strings.Split(string(policyMigration), "-- +goose Down")[0]); err != nil {
		t.Fatal(err)
	}
	t.Run("exception policy postings and allocations", func(t *testing.T) { testPolicySettlement(t, pool) })
	t.Run("confirmed model stream disconnects", func(t *testing.T) { testModelStreamDisconnects(t, pool) })
	scope := uuid.New()
	l, err := New(ctx, pool, scope)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := l.View(ctx, "")
	if err != nil || initial.BalanceHundredths != initialGrant {
		t.Fatal("initial grant", initial, err)
	}
	if _, err = New(ctx, pool, scope); err != nil {
		t.Fatal(err)
	}
	h := func(v string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(v))) }
	root := uuid.NewString()
	apply := func(kind wire.CreditEventKind, op, receipt string, lines ...wire.CreditLine) {
		t.Helper()
		if err := l.Apply(ctx, wire.CreditEvent{Kind: kind, Turn: root, Operation: op, Receipt: receipt, Version: TariffVersion, Lines: lines}); err != nil {
			t.Fatal(err)
		}
	}
	apply(wire.Start, "", "")
	apply(wire.Open, h("text"), "")
	apply(wire.Open, h("tool"), "")
	// 1000 regular Kimi tokens -> 0.013 CNY; 50% uplift -> 0.0195 -> 0.020 = 0.20 points.
	apply(wire.Confirm, h("text"), h("r1"), wire.CreditLine{Meter: "kimi.k31.input", Quantity: 1000})
	apply(wire.Close, "", "")
	v, err := l.View(ctx, root)
	if err != nil || v.State != wire.Pending || v.BalanceHundredths != initialGrant {
		t.Fatal("premature partial debit", v, err)
	}
	// One hosted search: 0.030 CNY -> 0.045 CNY -> 0.45 points.
	for range 2 {
		apply(wire.Confirm, h("tool"), h("r2"), wire.CreditLine{Meter: "kimi.hosted_search", Quantity: 1})
	}
	v, err = l.View(ctx, root)
	if err != nil || v.State != wire.Settled || v.PointsHundredths == nil || *v.PointsHundredths != 65 || v.BalanceHundredths != initialGrant-65 {
		t.Fatal("mixed turn", v, err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		turn := uuid.NewString()
		op := h(turn)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, e := range []wire.CreditEvent{{Kind: wire.Start}, {Kind: wire.Open, Operation: op}, {Kind: wire.Confirm, Operation: op, Receipt: h("one shared supplier bill"), Lines: []wire.CreditLine{{Meter: "ark.seedream5.output.small", Quantity: 1}}}, {Kind: wire.Close}} {
				e.Turn = turn
				e.Version = TariffVersion
				if err := l.Apply(ctx, e); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	v, err = l.View(ctx, "")
	if err != nil || v.BalanceHundredths != initialGrant-65-450 || v.Revision != 4 {
		t.Fatal("duplicate receipt or concurrent debit", v, err)
	}
	var grants int
	if err = pool.QueryRow(ctx, "SELECT COUNT(*) FROM demo_credit_postings WHERE posting_key='initial_grant' AND scope=$1", scope).Scan(&grants); err != nil || grants != 1 {
		t.Fatal("duplicate grant", grants, err)
	}

	t.Run("web supplier receipts and aliases", func(t *testing.T) {
		testScope := uuid.New()
		webLedger, err := New(ctx, pool, testScope)
		if err != nil {
			t.Fatal(err)
		}
		// Materialize only the three read-side relations used by the reconciler.
		// The actual additive migration supplies the historical nullable column.
		_, err = pool.Exec(ctx, `CREATE TABLE web_bindings(id uuid PRIMARY KEY,user_id uuid,tenant_id uuid);
		CREATE TABLE web_operations(id uuid PRIMARY KEY,binding_id uuid,tool text,state text,dispatch text,transport_fact text,search_outcome text,search_error text,deadline timestamptz NOT NULL DEFAULT now());
		CREATE TABLE web_search_call_refs(call_id uuid PRIMARY KEY,operation_id uuid);`)
		if err != nil {
			t.Fatal(err)
		}
		m, err := os.ReadFile(filepath.Join("..", "..", "platform", "migrations", "sql", "00011_web_provider_billable.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, strings.Split(string(m), "-- +goose Down")[0]); err != nil {
			t.Fatal(err)
		}
		binding := uuid.New()
		_, err = pool.Exec(ctx, `INSERT INTO web_bindings SELECT $1,owner_id,tenant_id FROM demo_credit_accounts WHERE scope=$2`, binding, testScope)
		if err != nil {
			t.Fatal(err)
		}
		open := func(turn string, call uuid.UUID) {
			t.Helper()
			for _, e := range []wire.CreditEvent{{Kind: wire.Start}, {Kind: wire.Open, Operation: "web:" + call.String()}, {Kind: wire.Close}} {
				e.Turn = turn
				e.Version = TariffVersion
				if err := webLedger.Apply(ctx, e); err != nil {
					t.Fatal(err)
				}
			}
		}
		yes, no := true, false
		balance := initialGrant
		for _, row := range []struct {
			name, tool, state, transport, outcome string
			charged                               *bool
			points                                int64
		}{
			{"normal basic", "kimi_web_search", "completed", "responded", "results", nil, 15},
			{"pro output partially delivered", "kimi_web_search_pro", "unknown", "responded", "failed", &yes, 23},
			{"fetch blank markdown", "kimi_web_fetch", "unknown", "responded", "failed", &no, 0},
			{"provider rejection", "kimi_web_search_pro", "unknown", "responded", "failed", &no, 0},
			{"fetch success", "kimi_web_fetch", "completed", "responded", "results", &yes, 15},
			{"attempt without reply", "kimi_web_search", "unknown", "attempted", "unknown", nil, 0},
		} {
			id := uuid.New()
			root := uuid.NewString()
			open(root, id)
			dispatch := "may_have_dispatched"
			if row.state == "completed" {
				dispatch = "completed"
			}
			_, err := pool.Exec(ctx, `INSERT INTO web_operations(id,binding_id,tool,state,dispatch,transport_fact,search_outcome,search_error,provider_billable) VALUES($1,$2,$3,$4,$5,$6,$7,NULL,$8)`, id, binding, row.tool, row.state, dispatch, row.transport, row.outcome, row.charged)
			if err != nil {
				t.Fatal(err)
			}
			if err := webLedger.ReconcileWeb(ctx); err != nil {
				t.Fatal(err)
			}
			v, err := webLedger.View(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			if row.points < 0 {
				if v.State != wire.Pending || v.BalanceHundredths != balance {
					t.Fatal(row.name, v)
				}
			} else {
				balance -= row.points
				if v.PointsHundredths == nil || *v.PointsHundredths != row.points || v.BalanceHundredths != balance {
					t.Fatal(row.name, v)
				}
			}
			alias := uuid.New()
			aliasTurn := uuid.NewString()
			open(aliasTurn, alias)
			if _, err = pool.Exec(ctx, `INSERT INTO web_search_call_refs VALUES($1,$2)`, alias, id); err != nil {
				t.Fatal(err)
			}
			if err = webLedger.ReconcileWeb(ctx); err != nil {
				t.Fatal(err)
			}
			v, err = webLedger.View(ctx, aliasTurn)
			if err != nil || v.PointsHundredths == nil || *v.PointsHundredths != 0 || v.BalanceHundredths != balance {
				t.Fatal("alias", row.name, v, err)
			}
		}
		// A missing local product row stays open while the physical POST can
		// still return. The original closed request is waived after its window.
		unmatched := uuid.New()
		noReply := uuid.NewString()
		open(noReply, unmatched)
		if err = webLedger.ReconcileWeb(ctx); err != nil {
			t.Fatal(err)
		}
		if v, _ := webLedger.View(ctx, noReply); v.State != wire.Pending {
			t.Fatal("active request waived", v)
		}
		if _, err = pool.Exec(ctx, "UPDATE demo_credit_operations SET opened_at=now()-interval '3 minutes' WHERE scope=$1 AND id=$2", testScope, "web:"+unmatched.String()); err != nil {
			t.Fatal(err)
		}
		if err = webLedger.ReconcileWeb(ctx); err != nil {
			t.Fatal(err)
		}
		if v, _ := webLedger.View(ctx, noReply); v.State != wire.Settled || v.PointsHundredths == nil || *v.PointsHundredths != 0 {
			t.Fatal("closed response loss unresolved", v)
		}
		t.Logf("Basic 0.15 + Pro 0.23 + Fetch 0.15 = 0.53; six alias reads free, balance %.2f", float64(balance)/100)
	})

	// These rates live only in this test process and the isolated test schema.
	prices := map[string]int64{"sample.input": 200000, "sample.output": 200000, "sample.image": 500000000, "sample.video": 100000, "sample.search": 250000000, "sample.single": 2000000000}
	for key, price := range prices {
		tariff[key] = price
	}
	defer func() {
		for key := range prices {
			delete(tariff, key)
		}
	}()
	l, err = New(ctx, pool, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	root = uuid.NewString()
	apply(wire.Start, "", "")
	apply(wire.Open, h("mixed"), "")
	apply(wire.Confirm, h("mixed"), h("mixed result"), wire.CreditLine{Meter: "sample.input", Quantity: 615}, wire.CreditLine{Meter: "sample.output", Quantity: 907}, wire.CreditLine{Meter: "sample.image", Quantity: 1}, wire.CreditLine{Meter: "sample.video", Quantity: 4000}, wire.CreditLine{Meter: "sample.search", Quantity: 1})
	apply(wire.Close, "", "")
	v, err = l.View(ctx, root)
	if err != nil || v.PointsHundredths == nil || *v.PointsHundredths != 2182 || v.BalanceHundredths != 999997818 {
		t.Fatal("documented mixed turn", v, err)
	}
	root = uuid.NewString()
	apply(wire.Start, "", "")
	apply(wire.Open, h("single"), "")
	apply(wire.Confirm, h("single"), h("single receipt"), wire.CreditLine{Meter: "sample.single", Quantity: 1})
	apply(wire.Close, "", "")
	v, err = l.View(ctx, root)
	if err != nil || v.PointsHundredths == nil || *v.PointsHundredths != 3000 {
		t.Fatal("2 CNY must cost 30 points", v, err)
	}
	// A video status read in a later turn finishes the original operation.
	videoTurn := uuid.NewString()
	root = videoTurn
	apply(wire.Start, "", "")
	apply(wire.Open, h("video"), "")
	apply(wire.Close, "", "")
	root = uuid.NewString()
	apply(wire.Start, "", "")
	apply(wire.Open, h("query"), "")
	apply(wire.Confirm, h("query"), h("query"))
	apply(wire.Close, "", "")
	root = videoTurn
	for range 2 {
		apply(wire.Confirm, h("video"), h("task completion"), wire.CreditLine{Meter: "ark.seedance25.480_720.text", Quantity: 4000})
	}
	v, err = l.View(ctx, videoTurn)
	if err != nil || v.PointsHundredths == nil || *v.PointsHundredths != 420 {
		t.Fatal("late video generated once", v, err)
	}

	// A delayed supplier response is priced at dispatch, including when the writer
	// has since advanced to a newer version with a different price.
	tariffVersions["test-later"] = map[string]int64{"sample.single": 3000000000}
	defer delete(tariffVersions, "test-later")
	root = uuid.NewString()
	apply(wire.Start, "", "")
	apply(wire.Open, h("late"), "")
	apply(wire.Close, "", "")
	newer := wire.CreditEvent{Kind: wire.Confirm, Turn: root, Operation: h("late"), Receipt: h("late receipt"), Version: "test-later", Lines: []wire.CreditLine{{Meter: "sample.single", Quantity: 1}}}
	if err = l.Apply(ctx, newer); err != nil {
		t.Fatal(err)
	}
	v, err = l.View(ctx, root)
	if err != nil || v.PointsHundredths == nil || *v.PointsHundredths != 3000 {
		t.Fatal("repriced an old dispatch", v, err)
	}
	root = uuid.NewString()
	apply(wire.Start, "", "")
	newer.Turn = root
	newer.Operation = h("new price")
	newer.Receipt = h("new price receipt")
	if err = l.Apply(ctx, wire.CreditEvent{Kind: wire.Open, Turn: root, Operation: newer.Operation, Version: "test-later"}); err != nil {
		t.Fatal(err)
	}
	if err = l.Apply(ctx, newer); err != nil {
		t.Fatal(err)
	}
	apply(wire.Close, "", "")
	v, err = l.View(ctx, root)
	if err != nil || v.PointsHundredths == nil || *v.PointsHundredths != 4500 {
		t.Fatal("new dispatch ignored newer tariff", v, err)
	}
}
