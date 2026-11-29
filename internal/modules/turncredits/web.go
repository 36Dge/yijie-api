package turncredits

import (
	"context"
	"crypto/sha256"
	"fmt"

	wire "github.com/36Dge/yijie-api/internal/contracts/turncredits"
)

// The existing web ledger owns actual dispatch, empty results and scoped joins.
// Admission or an HTTP 200 without usable content is not a billed search.
func (l *Ledger) ReconcileWeb(ctx context.Context) error {
	rows, err := l.db.Query(ctx, `SELECT op.turn_id::text,op.id,w.id::text,w.tool,w.state,w.dispatch,w.transport_fact,w.search_outcome,COALESCE(w.search_error,''),w.provider_billable,w.deadline<now()-interval '2 minutes'
   FROM demo_credit_operations op JOIN demo_credit_accounts a ON a.scope=op.scope
   LEFT JOIN web_search_call_refs ref ON ref.call_id=CASE WHEN op.id LIKE 'web:%' THEN substr(op.id,5)::uuid END
   JOIN web_operations w ON w.id=COALESCE(ref.operation_id,CASE WHEN op.id LIKE 'web:%' THEN substr(op.id,5)::uuid END)
   JOIN web_bindings b ON b.id=w.binding_id AND b.user_id=a.owner_id AND b.tenant_id=a.tenant_id
   WHERE op.scope=$1 AND op.receipt IS NULL AND op.id LIKE 'web:%'
   AND (ref.operation_id IS DISTINCT FROM ref.call_id OR w.provider_billable IS NOT NULL OR w.transport_fact='responded' OR w.state IN ('unknown','cancelled') OR w.deadline<now()-interval '2 minutes' OR (w.dispatch='not_dispatched' AND w.state IN ('cancelled','rejected')))`, l.scope)
	if err != nil {
		return err
	}
	var events []wire.CreditEvent
	for rows.Next() {
		var root, op, id, tool, state, dispatch, transport, outcome, code string
		var billed *bool
		var overdue bool
		if err = rows.Scan(&root, &op, &id, &tool, &state, &dispatch, &transport, &outcome, &code, &billed, &overdue); err != nil {
			rows.Close()
			return err
		}
		e := wire.CreditEvent{Kind: wire.Confirm, Turn: root, Operation: op, Receipt: fmt.Sprintf("%x", sha256.Sum256([]byte("kimi-rest/"+id))), Version: TariffVersion}
		switch {
		case op != "web:"+id:
			// A durable alias is only a lookup of the original operation.
			// Never let scan order move a physical fee into the follower’s turn.
			e.Receipt = fmt.Sprintf("%x", sha256.Sum256([]byte("kimi-rest-alias/"+op)))
		case billed != nil && !*billed:
		case billed != nil && *billed, state == "completed" && dispatch == "completed" && transport == "responded" && (outcome == "results" || outcome == "partial"):
			meter := map[string]string{"kimi_web_search": "kimi.web.basic", "kimi_web_search_pro": "kimi.web.pro", "kimi_web_fetch": "kimi.web.fetch"}[tool]
			if meter == "" {
				continue
			}
			e.Lines = []wire.CreditLine{{Meter: meter, Quantity: 1}}
		case outcome == "empty", dispatch == "not_dispatched" && (state == "cancelled" || state == "rejected"), outcome == "failed" && (code == "no_content" || code == "rate_limited" || code == "invalid_arguments" || code == "permission_denied"):
		case overdue && dispatch == "not_dispatched":
		case overdue && state == "dispatch_committed" || (state == "unknown" || state == "cancelled") && (transport == "attempted" || transport == "uncertain" || code == "timeout" || code == "upstream_unavailable" || code == "outcome_unknown"):
			basis := "web_lost_response"
			e.Kind, e.Receipt, e.Basis = wire.Waive, "", &basis
		default:
			continue
		}
		events = append(events, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, e := range events {
		if err = l.Apply(ctx, e); err != nil {
			return err
		}
	}
	// A writer can lose the local product POST and the loss acknowledgement
	// together. After its request window, local rows are sufficient to waive
	// the unmatched operation. A live or durably completed job is excluded.
	rows, err = l.db.Query(ctx, `SELECT op.turn_id::text,op.id FROM demo_credit_operations op
		WHERE op.scope=$1 AND op.id LIKE 'web:%' AND op.receipt IS NULL
		AND op.opened_at<now()-interval '2 minutes' AND NOT EXISTS (
		  SELECT 1 FROM web_operations w WHERE w.id=CASE WHEN op.id LIKE 'web:%' THEN substr(op.id,5)::uuid END
		  OR w.id=(SELECT ref.operation_id FROM web_search_call_refs ref WHERE ref.call_id=substr(op.id,5)::uuid))
		ORDER BY op.opened_at,op.id LIMIT 128`, l.scope)
	if err != nil {
		return err
	}
	var missing []wire.CreditEvent
	basis := "web_lost_response"
	for rows.Next() {
		e := wire.CreditEvent{Kind: wire.Waive, Basis: &basis}
		if err = rows.Scan(&e.Turn, &e.Operation); err != nil {
			rows.Close()
			return err
		}
		missing = append(missing, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, e := range missing {
		if err = l.Apply(ctx, e); err != nil {
			return err
		}
	}
	return nil
}
