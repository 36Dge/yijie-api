package turncredits

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	wire "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPolicySettlement(t *testing.T, pool *pgxpool.Pool) {
	ctx := context.Background()
	scope := uuid.New()
	l, err := New(ctx, pool, scope)
	if err != nil {
		t.Fatal(err)
	}
	digest := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	apply := func(root string, e wire.CreditEvent) {
		t.Helper()
		e.Turn = root
		e.Version = TariffVersion
		if err := l.Apply(ctx, e); err != nil {
			t.Fatalf("%s: %v", e.Kind, err)
		}
	}
	event := func(kind wire.CreditEventKind, op string) wire.CreditEvent {
		return wire.CreditEvent{Kind: kind, Operation: op}
	}
	start := func(root string, at int64) { apply(root, wire.CreditEvent{Kind: wire.Start, AtMs: &at}) }
	closeAt := func(root string, at int64) { apply(root, wire.CreditEvent{Kind: wire.Close, AtMs: &at}) }
	charge := func(root, op, meter string, qty int64) {
		apply(root, wire.CreditEvent{Kind: wire.Confirm, Operation: op, Receipt: digest("receipt/" + op), Lines: []wire.CreditLine{{Meter: meter, Quantity: qty}}})
	}
	points := func(root string, expected int64) {
		t.Helper()
		v, err := l.View(ctx, root)
		if err != nil || v.State != wire.Settled || v.PointsHundredths == nil || *v.PointsHundredths != expected {
			t.Fatalf("want %d, received %+v (%v)", expected, v, err)
		}
	}
	balance := func(want int64) {
		t.Helper()
		v, err := l.View(ctx, "")
		if err != nil || v.BalanceHundredths != initialGrant-want {
			t.Fatalf("charged %d, want %d (%v)", initialGrant-v.BalanceHundredths, want, err)
		}
		var postings, roots int64
		if err = pool.QueryRow(ctx, `SELECT (SELECT SUM(delta) FROM demo_credit_postings WHERE scope=$1),
   (SELECT COALESCE(SUM(points),0) FROM demo_credit_turns WHERE scope=$1 AND NOT orphan_child)`, scope).Scan(&postings, &roots); err != nil || postings != v.BalanceHundredths || roots != want {
			t.Fatal("journal/turn discrepancy", postings, roots, err)
		}
	}
	line := func(meter string, q int64) []wire.CreditLine { return []wire.CreditLine{{Meter: meter, Quantity: q}} }

	// A known request is estimated once at the original turn, including restart
	// recovery. A later actual receipt replaces the estimate with a journal delta.
	root := uuid.NewString()
	img, video := digest("image"), digest("video")
	start(root, 100)
	until := int64(1)
	apply(root, event(wire.Open, img))
	apply(root, event(wire.Open, video))
	closeAt(root, 200)
	apply(root, wire.CreditEvent{Kind: wire.Arm, Operation: img, AtMs: &until, Lines: line("ark.seedream5.output.small", 1)})
	apply(root, wire.CreditEvent{Kind: wire.Arm, Operation: video, AtMs: &until, Lines: line("ark.seedance25.480_720.text", 108000)})
	for range 2 {
		if err := l.ReconcilePolicy(ctx); err != nil {
			t.Fatal(err)
		}
	}
	points(root, 11790)
	balance(11790)
	charge(root, video, "ark.seedance25.480_720.text", 4000)
	apply(root, event(wire.Estimate, video))
	charge(root, video, "ark.seedance25.480_720.text", 4000)
	points(root, 870)
	balance(870)
	t.Log("dispatched small image 4.50 + default video 113.40 = 117.90; late 4000-token receipt replaces video with 4.20, total 8.70")

	// The fixed fee is independent unless a charged physical receipt is linked
	// to the same native item in this scope and root.
	cmd, paid := digest("opaque"), digest("physical")
	r2 := uuid.NewString()
	start(r2, 300)
	apply(r2, event(wire.Open, cmd))
	apply(r2, event(wire.Open, paid))
	charge(r2, cmd, commandMeter, 1)
	charge(r2, paid, "ark.seedream5.output.small", 1)
	closeAt(r2, 400)
	points(r2, 460)
	elsewhere := digest("receipt/" + video)
	apply(r2, wire.CreditEvent{Kind: wire.CommandLink, Operation: cmd, RelatedOperation: &elsewhere})
	points(r2, 460)
	physicalReceipt := digest("receipt/" + paid)
	for range 2 {
		apply(r2, wire.CreditEvent{Kind: wire.CommandLink, Operation: cmd, RelatedOperation: &physicalReceipt})
	}
	points(r2, 450)
	balance(1320)
	// Two contradictory receipts exclude just the disputed small image; the
	// unknown command now has no matching priced underlying operation.
	apply(r2, wire.CreditEvent{Kind: wire.Confirm, Operation: paid, Receipt: digest("conflict"), Lines: line("ark.seedream5.output.large", 1)})
	points(r2, 10)
	balance(880)
	t.Log("opaque command + unrelated image 4.60; exact in-turn link 4.50; contradicted image waived, independent command 0.10")

	// Three overlapping roots share a 0.10 charge; a non-overlapping child
	// chooses the nearest interval. An unrelated account has no effect.
	roots := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	for i, r := range roots {
		start(r, int64(1000+i*20))
		op := digest(r)
		apply(r, event(wire.Open, op))
		apply(r, wire.CreditEvent{Kind: wire.Confirm, Operation: op, Receipt: op})
		closeAt(r, int64(1100+i*20))
	}
	foreign, err := New(ctx, pool, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	at := int64(1050)
	end := int64(1060)
	if err = foreign.Apply(ctx, wire.CreditEvent{Kind: wire.Start, Turn: uuid.NewString(), AtMs: &at}); err != nil {
		t.Fatal(err)
	}
	child := uuid.NewString()
	childOp := digest(child)
	// Import a previously posted standalone child and move its debit once.
	start(child, at)
	apply(child, event(wire.Open, childOp))
	charge(child, childOp, commandMeter, 1)
	closeAt(child, end)
	points(child, 10)
	balance(890)
	for range 2 {
		apply(child, wire.CreditEvent{Kind: wire.HistoricalChild, AtMs: &at, UntilMs: &end})
	}
	points(roots[0], 4)
	points(roots[1], 3)
	points(roots[2], 3)
	balance(890)
	orphan := uuid.NewString()
	op := digest(orphan)
	at = 1200
	end = 1250
	apply(orphan, wire.CreditEvent{Kind: wire.ChildStart, AtMs: &at})
	apply(orphan, event(wire.Open, op))
	charge(orphan, op, commandMeter, 1)
	apply(orphan, wire.CreditEvent{Kind: wire.ChildClose, AtMs: &end})
	points(roots[2], 13)
	balance(900)
	if err = l.ReconcilePolicy(ctx); err != nil {
		t.Fatal(err)
	}
	points(roots[0], 4)
	points(roots[1], 3)
	points(roots[2], 13)
	balance(900)
	uncompleted := uuid.NewString()
	op = digest(uncompleted)
	start(uncompleted, 1500)
	basis := "commandExecution"
	apply(uncompleted, wire.CreditEvent{Kind: wire.Open, Operation: op, Basis: &basis})
	closeAt(uncompleted, 1510)
	points(uncompleted, 10)
	balance(910)
	apply(uncompleted, wire.CreditEvent{Kind: wire.Confirm, Operation: op, Receipt: op})
	points(uncompleted, 0)
	balance(900)
	t.Log("0.10 allocated 0.04/0.03/0.03; second 0.10 goes to nearest root. Postings and sum of root turns reconcile.")
}
