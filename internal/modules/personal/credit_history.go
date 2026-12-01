package personal

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"

	wire "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	perms "github.com/36Dge/yijie-api/internal/modules/authorization/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type creditBooks struct {
	account, archive, generation     uuid.UUID
	accountRevision, archiveRevision int64
}

func booksFor(ctx context.Context, tx pgx.Tx, user, tenant uuid.UUID) (b creditBooks, err error) {
	b.account, _, b.accountRevision, err = lockAccount(ctx, tx, user, tenant, perms.TaskRead)
	if err != nil {
		return
	}
	err = tx.QueryRow(ctx, `SELECT id,archive_scope,source_revision FROM personal_credit_imports
		WHERE target_scope=$1 AND user_id=$2 AND tenant_id=$3 AND published_revision IS NOT NULL`, b.account, user, tenant).
		Scan(&b.generation, &b.archive, &b.archiveRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return
}

func postingKind(key string) wire.PersonalCreditPostingKind {
	switch {
	case key == "initial_grant":
		return wire.InitialGrant
	case key == "signup_award":
		return wire.SignupAward
	case strings.HasPrefix(key, "demo_import/"):
		return wire.MigrationTransfer
	case strings.HasPrefix(key, "adjust/"), strings.HasPrefix(key, "demo_receipt/"):
		return wire.Adjustment
	}
	if id, e := uuid.Parse(key); e == nil && id.String() == key {
		return wire.TurnCharge
	}
	return wire.Other
}

// The token contains only two positions. Authenticated associated data binds it
// to the current reader, tenant, journal, object and published cutover generation.
type creditCursor struct {
	aead    cipher.AEAD
	context []byte
}

func newCreditCursor(ctx context.Context, tx pgx.Tx, kind string, ids ...uuid.UUID) (creditCursor, error) {
	var c creditCursor
	var secret []byte
	if e := tx.QueryRow(ctx, "SELECT secret FROM personal_credit_cursor_secret WHERE singleton").Scan(&secret); e != nil {
		return c, e
	}
	defer clear(secret)
	block, e := aes.NewCipher(secret)
	if e != nil {
		return c, e
	}
	c.aead, e = cipher.NewGCMWithRandomNonce(block)
	if e != nil {
		return c, e
	}
	c.context = []byte("personal-credit-v1/" + kind + "/")
	for _, id := range ids {
		c.context = append(c.context, id[:]...)
	}
	return c, nil
}
func (c creditCursor) encode(watermark, position int64) *string {
	var p [16]byte
	binary.BigEndian.PutUint64(p[:8], uint64(watermark))
	binary.BigEndian.PutUint64(p[8:], uint64(position))
	s := base64.RawURLEncoding.EncodeToString(c.aead.Seal(nil, nil, p[:], c.context))
	return &s
}
func (c creditCursor) decode(s string) (int64, int64, error) {
	if len(s) > 512 {
		return 0, 0, ErrInvalid
	}
	b, e := base64.RawURLEncoding.Strict().DecodeString(s)
	if e != nil || len(b) != 16+c.aead.Overhead() {
		return 0, 0, ErrInvalid
	}
	p, e := c.aead.Open(nil, nil, b, c.context)
	if e != nil {
		return 0, 0, ErrInvalid
	}
	high, pos := int64(binary.BigEndian.Uint64(p[:8])), int64(binary.BigEndian.Uint64(p[8:]))
	if high < 1 || pos < 1 || pos > high {
		return 0, 0, ErrInvalid
	}
	return high, pos, nil
}

func (s Store) Postings(ctx context.Context, user, tenant uuid.UUID, book string, limit int, cursor string) (out wire.CreditPostingPage, err error) {
	out.Items = []wire.PersonalCreditPosting{}
	if (book != "account" && book != "imported") || limit < 1 || limit > 100 {
		return out, ErrInvalid
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, e := booksFor(ctx, tx, user, tenant)
		if e != nil {
			return e
		}
		scope, high := b.account, b.accountRevision
		if book == "imported" {
			scope, high = b.archive, b.archiveRevision
		}
		if scope == uuid.Nil {
			if cursor != "" {
				return ErrInvalid
			}
			return nil
		}
		token, e := newCreditCursor(ctx, tx, "postings/"+book, user, tenant, scope, b.generation)
		if e != nil {
			return e
		}
		before := high + 1
		if cursor != "" {
			watermark, position, e := token.decode(cursor)
			if e != nil || watermark > high {
				return ErrInvalid
			}
			high, before = watermark, position
		}
		rows, e := tx.Query(ctx, `SELECT posting_id,revision,posting_key,delta FROM demo_credit_postings
			WHERE scope=$1 AND revision<=$2 AND revision<$3 ORDER BY revision DESC LIMIT $4`, scope, high, before, limit+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var item wire.PersonalCreditPosting
			var key string
			if e = rows.Scan(&item.PostingId, &item.Revision, &key, &item.DeltaHundredths); e != nil {
				return e
			}
			if len(out.Items) == limit {
				out.NextCursor = token.encode(high, out.Items[limit-1].Revision)
				break
			}
			item.Kind = postingKind(key)
			out.Items = append(out.Items, item)
		}
		return rows.Err()
	})
	return
}

// For old books, only attribute pricing to a particular posting when the
// original root and its immutable receipts still identify that revision.
func capturePrices(ctx context.Context, tx pgx.Tx, scope, id uuid.UUID, key string, delta int64) (wire.CreditPostingLinePageCoverage, error) {
	var coverage wire.CreditPostingLinePageCoverage
	e := tx.QueryRow(ctx, "SELECT coverage FROM personal_credit_posting_details WHERE posting_id=$1", id).Scan(&coverage)
	if !errors.Is(e, pgx.ErrNoRows) {
		return coverage, e
	}
	coverage = wire.Unrecorded
	root, parseErr := uuid.Parse(key)
	hasLines := false
	switch postingKind(key) {
	case wire.InitialGrant, wire.SignupAward, wire.MigrationTransfer:
		coverage = wire.Complete
	case wire.TurnCharge:
		if parseErr != nil {
			return coverage, ErrConflict
		}
		var consistent, split bool
		e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM demo_credit_turns t
			WHERE t.scope=$1 AND t.id=$2 AND t.started AND t.closed AND NOT t.orphan_child AND t.points::numeric=-$3::numeric)
			AND EXISTS(SELECT 1 FROM demo_credit_operations WHERE scope=$1 AND turn_id=$2 AND receipt IS NOT NULL)
			AND NOT EXISTS(SELECT 1 FROM demo_credit_postings WHERE scope=$1 AND posting_key LIKE 'adjust/'||$2::uuid::text||'/%')
			AND NOT EXISTS(SELECT 1 FROM demo_credit_operations o WHERE o.scope=$1 AND o.turn_id=$2 AND
			  EXISTS(SELECT 1 FROM demo_credit_receipts r WHERE r.scope=o.scope AND r.operation=o.id AND r.id<>o.receipt)),
			EXISTS(SELECT 1 FROM demo_credit_child_allocations WHERE scope=$1 AND root_id=$2)
			OR EXISTS(SELECT 1 FROM demo_credit_operations WHERE scope=$1 AND turn_id=$2 AND receipt IS NULL)
			OR EXISTS(SELECT 1 FROM demo_credit_command_links WHERE scope=$1 AND turn_id=$2)`, scope, root, delta).Scan(&consistent, &split)
		if e != nil {
			return coverage, e
		}
		if consistent {
			hasLines = true
			coverage = wire.Complete
			if split {
				coverage = wire.Partial
			}
		}
	}
	if _, e = tx.Exec(ctx, "INSERT INTO personal_credit_posting_details(posting_id,coverage) VALUES($1,$2)", id, coverage); e != nil {
		return coverage, e
	}
	if hasLines {
		_, e = tx.Exec(ctx, `INSERT INTO personal_credit_price_lines(posting_id,ordinal,tariff,meter,quantity,unit_nano_cny,basis)
			SELECT $1,row_number() OVER (ORDER BY o.id,l.meter),o.tariff,l.meter,l.quantity,l.unit_nano_cny,o.basis
			FROM demo_credit_operations o JOIN demo_credit_receipts r ON r.scope=o.scope AND r.operation=o.id AND r.id=o.receipt
			JOIN demo_credit_lines l ON (l.scope,l.receipt)=(r.scope,r.id) WHERE o.scope=$2 AND o.turn_id=$3`, id, scope, root)
	}
	return coverage, e
}

func freezeArchivePrices(ctx context.Context, tx pgx.Tx, scope uuid.UUID) error {
	type posting struct {
		id         uuid.UUID
		key        string
		delta, rev int64
	}
	var after int64
	for {
		rows, e := tx.Query(ctx, "SELECT posting_id,posting_key,delta,revision FROM demo_credit_postings WHERE scope=$1 AND revision>$2 ORDER BY revision LIMIT 128", scope, after)
		if e != nil {
			return e
		}
		batch, e := pgx.CollectRows(rows, func(row pgx.CollectableRow) (posting, error) {
			var p posting
			err := row.Scan(&p.id, &p.key, &p.delta, &p.rev)
			return p, err
		})
		if e != nil {
			return e
		}
		for _, p := range batch {
			if _, e = capturePrices(ctx, tx, scope, p.id, p.key, p.delta); e != nil {
				return e
			}
			after = p.rev
		}
		if len(batch) < 128 {
			return nil
		}
	}
}

func (s Store) PostingLines(ctx context.Context, user, tenant, id uuid.UUID, limit int, cursor string) (out wire.CreditPostingLinePage, err error) {
	out.Items = []wire.PersonalPricingLine{}
	if id == uuid.Nil || limit < 1 || limit > 100 {
		return out, ErrInvalid
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, e := booksFor(ctx, tx, user, tenant)
		if e != nil {
			return e
		}
		var scope uuid.UUID
		var key string
		var delta int64
		e = tx.QueryRow(ctx, `SELECT scope,posting_key,delta FROM demo_credit_postings WHERE posting_id=$1
			AND (scope=$2 OR (scope=$3 AND revision<=$4))`, id, b.account, b.archive, b.archiveRevision).Scan(&scope, &key, &delta)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrMissing
		}
		if e != nil {
			return e
		}
		out.Coverage, e = capturePrices(ctx, tx, scope, id, key, delta)
		if e != nil {
			return e
		}
		token, e := newCreditCursor(ctx, tx, "lines", user, tenant, scope, id, b.generation)
		if e != nil {
			return e
		}
		var high, after int64
		if e = tx.QueryRow(ctx, "SELECT coalesce(max(ordinal),0) FROM personal_credit_price_lines WHERE posting_id=$1", id).Scan(&high); e != nil {
			return e
		}
		if cursor != "" {
			top, pos, e := token.decode(cursor)
			if e != nil || top != high {
				return ErrInvalid
			}
			after = pos
		}
		rows, e := tx.Query(ctx, `SELECT ordinal,tariff,meter,quantity,unit_nano_cny,basis FROM personal_credit_price_lines
			WHERE posting_id=$1 AND ordinal>$2 AND ordinal<=$3 ORDER BY ordinal LIMIT $4`, id, after, high, limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var line wire.PersonalPricingLine
			if e = rows.Scan(&after, &line.Tariff, &line.Meter, &line.Quantity, &line.UnitNanoCny, &line.Basis); e != nil {
				return e
			}
			out.Items = append(out.Items, line)
		}
		if after < high {
			out.NextCursor = token.encode(high, after)
		}
		return rows.Err()
	})
	return
}
