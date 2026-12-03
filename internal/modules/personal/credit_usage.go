package personal

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	perms "github.com/36Dge/yijie-api/internal/modules/authorization/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var usageModelID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func validUsageDisplay(display wire.UsageDisplay) bool {
	return strings.TrimSpace(display.TaskTitle) != "" && utf8.RuneCountInString(display.TaskTitle) <= 255 &&
		strings.IndexFunc(display.TaskTitle, unicode.IsControl) < 0 &&
		(display.Model == nil || usageModelID.MatchString(*display.Model))
}

// Resolve historical sends with the same billing key as live dispatch. No posting is rewritten.
func backfillUsageRoots(ctx context.Context, pool *pgxpool.Pool) error {
	const limit = 256
	for {
		var n int
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT id,thread_id,turn_id FROM personal_conversation_sends
				WHERE credit_root IS NULL AND thread_id IS NOT NULL ORDER BY id LIMIT $1 FOR UPDATE`, limit)
			if err != nil {
				return err
			}
			var batch pgx.Batch
			var id, thread, turn uuid.UUID
			_, err = pgx.ForEachRow(rows, []any{&id, &thread, &turn}, func() error {
				batch.Queue("UPDATE personal_conversation_sends SET credit_root=$2 WHERE id=$1", id, creditRoot(thread, turn))
				return nil
			})
			if err != nil {
				return err
			}
			n = batch.Len()
			if n == 0 {
				return nil
			}
			return tx.SendBatch(ctx, &batch).Close()
		})
		if err != nil || n < limit {
			return err
		}
	}
}

type usageQuery struct {
	from, until *time.Time
	page, size  int64
	revision    int64
}

func parseUsageQuery(raw string) (usageQuery, error) {
	q := usageQuery{page: 1, size: 10}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return q, ErrInvalid
	}
	for name, args := range values {
		if len(args) != 1 || args[0] == "" {
			return q, ErrInvalid
		}
		value := args[0]
		switch name {
		case "from", "until":
			at, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				return q, ErrInvalid
			}
			if name == "from" {
				q.from = &at
			} else {
				q.until = &at
			}
		case "page", "page_size", "revision":
			num, err := strconv.ParseInt(value, 10, 64)
			if err != nil || num < 1 {
				return q, ErrInvalid
			}
			switch name {
			case "page":
				if num > 2147483647 {
					return q, ErrInvalid
				}
				q.page = num
			case "page_size":
				if num != 10 && num != 50 && num != 100 {
					return q, ErrInvalid
				}
				q.size = num
			case "revision":
				if num > 9007199254740991 {
					return q, ErrInvalid
				}
				q.revision = num
			}
		default:
			return q, ErrInvalid
		}
	}
	if (q.from == nil) != (q.until == nil) || q.from != nil && !q.from.Before(*q.until) {
		return q, ErrInvalid
	}
	return q, nil
}

func (a API) creditUsage(w http.ResponseWriter, r *http.Request, user, tenant uuid.UUID) error {
	q, err := parseUsageQuery(r.URL.RawQuery)
	if err != nil {
		return err
	}
	page, err := a.Store.creditUsage(r.Context(), user, tenant, q)
	if err == nil {
		respond(w, http.StatusOK, page)
	}
	return err
}

const usagePageSQL = `
WITH books(scope, high) AS (
	SELECT $1::uuid,$2::bigint
	UNION ALL
	SELECT archive_scope,source_revision FROM personal_credit_imports
	WHERE target_scope=$1 AND user_id=$3 AND tenant_id=$4 AND published_revision <= $2
), debits AS (
	SELECT p.scope,p.revision,p.posting_id,-p.delta AS points,p.recorded_at,
		CASE WHEN p.posting_key LIKE 'adjust/%' THEN split_part(p.posting_key,'/',2)
			ELSE p.posting_key END AS root_key
	FROM books b JOIN demo_credit_postings p ON p.scope=b.scope AND p.revision<=b.high
	WHERE p.delta<0 AND p.posting_key NOT IN ('signup_award','initial_grant') AND p.posting_key NOT LIKE 'demo_import/%'
), timed AS (
	SELECT d.*, t.id AS root_id,s.usage_title,s.usage_model,
		coalesce(CASE WHEN d.scope=$1 THEN d.recorded_at END,
			to_timestamp(coalesce(t.ended_at_ms,t.began_at_ms)/1000.0),s.created_at) AS occurred_at
	FROM debits d
	LEFT JOIN demo_credit_turns t ON t.scope=d.scope AND t.id=CASE
		WHEN d.root_key ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN d.root_key::uuid END
	LEFT JOIN personal_conversation_sends s ON d.scope=$1 AND s.user_id=$3 AND s.tenant_id=$4 AND s.credit_root=t.id
), filtered AS (
	SELECT * FROM timed WHERE $5::timestamptz IS NULL OR (occurred_at >= $5 AND occurred_at < $6::timestamptz)
), page AS (
	SELECT * FROM filtered ORDER BY occurred_at DESC NULLS LAST,revision DESC,posting_id DESC LIMIT $7 OFFSET $8
)
SELECT totals.n,p.posting_id,p.points,p.occurred_at,p.usage_title,coalesce(p.usage_model,measured.model)
FROM (SELECT count(*) AS n FROM filtered) totals LEFT JOIN page p ON true
LEFT JOIN LATERAL (
	SELECT CASE WHEN count(DISTINCT model)=1 THEN min(model) END AS model FROM (
		SELECT CASE WHEN l.meter LIKE 'kimi.k31.%' THEN 'kimi-k3.1-pro'
			WHEN l.meter LIKE 'kimi.k3.%' THEN 'kimi-k3'
			WHEN l.meter LIKE 'minimax.m3.%' THEN 'MiniMax-M3'
			WHEN l.meter LIKE 'minimax.flash.%' THEN 'MiniMax-M3.1-Flash' END AS model
		FROM demo_credit_operations o JOIN demo_credit_lines l ON l.scope=o.scope AND l.receipt=o.receipt
		WHERE p.usage_model IS NULL AND o.scope=p.scope AND o.turn_id=p.root_id AND l.quantity>0
	) evidence
) measured ON true
ORDER BY p.occurred_at DESC NULLS LAST,p.revision DESC,p.posting_id DESC`

func (s Store) creditUsage(ctx context.Context, user, tenant uuid.UUID, q usageQuery) (out wire.CreditUsagePage, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		scope, _, revision, err := lockAccount(ctx, tx, user, tenant, perms.TaskRead)
		if err != nil {
			return err
		}
		if q.revision > revision {
			return ErrInvalid
		}
		if q.revision != 0 {
			revision = q.revision
		}
		out, err = readUsagePage(ctx, tx, user, tenant, scope, revision, q)
		return err
	})
	return
}

func readUsagePage(ctx context.Context, tx pgx.Tx, user, tenant, scope uuid.UUID, revision int64, q usageQuery) (wire.CreditUsagePage, error) {
	out := wire.CreditUsagePage{Revision: revision, Items: []wire.PersonalCreditUsage{}}
	rows, err := tx.Query(ctx, usagePageSQL, scope, revision, user, tenant, q.from, q.until, q.size, (q.page-1)*q.size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id *uuid.UUID
		var points *int64
		var row wire.PersonalCreditUsage
		if err := rows.Scan(&out.Total, &id, &points, &row.OccurredAt, &row.TaskTitle, &row.Model); err != nil {
			return out, err
		}
		if id != nil {
			row.PostingId, row.PointsHundredths = *id, *points
			out.Items = append(out.Items, row)
		}
	}
	return out, rows.Err()
}

func (a API) creditOverview(w http.ResponseWriter, r *http.Request, user, tenant uuid.UUID) error {
	if r.URL.RawQuery != "" {
		return ErrInvalid
	}
	out, err := a.Store.creditOverview(r.Context(), user, tenant)
	if err == nil {
		respond(w, http.StatusOK, out)
	}
	return err
}

func (s Store) creditOverview(ctx context.Context, user, tenant uuid.UUID) (out wire.PersonalCreditOverview, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		scope, balance, revision, err := lockAccount(ctx, tx, user, tenant, perms.TaskRead)
		if err != nil {
			return err
		}
		page, err := readUsagePage(ctx, tx, user, tenant, scope, revision, usageQuery{page: 1, size: 1})
		if err != nil {
			return err
		}
		out.BalanceHundredths, out.Revision, out.DebitCount = balance, revision, page.Total
		out.ClaimAllowance, err = claimAllowance(ctx, tx, user)
		if err != nil {
			return err
		}
		if len(page.Items) > 0 && page.Items[0].OccurredAt != nil {
			latest := page.Items[0]
			out.LatestDatedDebit = &wire.DatedDebit{OccurredAt: *latest.OccurredAt, PointsHundredths: latest.PointsHundredths}
		}
		return nil
	})
	return
}

func (a API) fillUsageLabels(w http.ResponseWriter, r *http.Request, user, tenant uuid.UUID) error {
	var batch []wire.SendUsageLabels
	if len(r.URL.Query()) != 0 || readJSON(w, r, &batch) != nil {
		return ErrInvalid
	}
	if err := a.Store.fillUsageLabels(r.Context(), user, tenant, batch); err != nil {
		return err
	}
	respond(w, http.StatusNoContent, nil)
	return nil
}

func (s Store) fillUsageLabels(ctx context.Context, user, tenant uuid.UUID, labels []wire.SendUsageLabels) error {
	if len(labels) == 0 || len(labels) > 10 {
		return ErrInvalid
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, _, _, err := lockAccount(ctx, tx, user, tenant, perms.TaskCreate); err != nil {
			return err
		}
		for _, entry := range labels {
			if entry.SendId == uuid.Nil || !validUsageDisplay(entry.Display) {
				return ErrInvalid
			}
			tag, err := tx.Exec(ctx, `UPDATE personal_conversation_sends SET usage_title=coalesce(usage_title,$4),
				usage_model=coalesce(usage_model,$5) WHERE id=$1 AND user_id=$2 AND tenant_id=$3`,
				entry.SendId, user, tenant, entry.Display.TaskTitle, entry.Display.Model)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrMissing
			}
		}
		return nil
	})
}
