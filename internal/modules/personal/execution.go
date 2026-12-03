package personal

import (
	"context"
	"errors"
	wire "github.com/36Dge/yijie-api/internal/contracts/personalexecution"
	credits "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	perms "github.com/36Dge/yijie-api/internal/modules/authorization/domain"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"net/http"
	"strings"
)

const HostIdentityPrefix = "spiffe://yijie.local/feat-178/host/"

func hostInstance(r *http.Request) (uuid.UUID, error) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		return uuid.Nil, ErrDenied
	}
	uris := r.TLS.PeerCertificates[0].URIs
	if len(uris) != 1 {
		return uuid.Nil, ErrDenied
	}
	raw, ok := strings.CutPrefix(uris[0].String(), HostIdentityPrefix)
	if !ok {
		return uuid.Nil, ErrDenied
	}
	id, e := oneUUID([]string{raw})
	if e != nil {
		return uuid.Nil, ErrDenied
	}
	return id, nil
}
func (s Store) Claim(ctx context.Context, id, host uuid.UUID) (out wire.ClaimResult, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var user, tenant uuid.UUID
		if e := tx.QueryRow(ctx, "SELECT user_id,tenant_id FROM personal_conversation_sends WHERE id=$1 AND host_instance_id=$2", id, host).Scan(&user, &tenant); e != nil {
			return missing(e)
		}
		if _, _, _, e := lockAccount(ctx, tx, user, tenant, perms.TaskCreate); e != nil {
			return e
		}
		var state string
		var valid bool
		if e := tx.QueryRow(ctx, "SELECT state,deadline>now() FROM personal_conversation_sends WHERE id=$1 AND host_instance_id=$2 FOR UPDATE", id, host).Scan(&state, &valid); e != nil {
			return missing(e)
		}
		if state != "accepted" {
			out.State = wire.ClaimResultState(state)
			return nil
		}
		if !valid {
			return ErrClaimExpired
		}
		if _, e := tx.Exec(ctx, "UPDATE personal_conversation_sends SET state='dispatching' WHERE id=$1", id); e != nil {
			return e
		}
		out.AllowDispatch = true
		out.State = "dispatching"
		return nil
	})
	return
}
func missing(e error) error {
	if errors.Is(e, pgx.ErrNoRows) {
		return ErrMissing
	}
	return e
}
func (s Store) Observe(ctx context.Context, id, host uuid.UUID, in wire.DispatchObservation) error {
	if !in.Outcome.Valid() {
		return ErrInvalid
	}
	if in.Outcome == "confirmed" {
		if in.ThreadId == nil || in.TurnId == nil || *in.ThreadId == uuid.Nil || *in.TurnId == uuid.Nil {
			return ErrInvalid
		}
	} else if in.ThreadId != nil || in.TurnId != nil {
		return ErrInvalid
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var state string
		var thread, turn *uuid.UUID
		e := tx.QueryRow(ctx, "SELECT state,thread_id,turn_id FROM personal_conversation_sends WHERE id=$1 AND host_instance_id=$2 FOR UPDATE", id, host).Scan(&state, &thread, &turn)
		if e != nil {
			return missing(e)
		}
		switch in.Outcome {
		case "unknown":
			if state == "unknown" || state == "confirmed" || state == "closed" {
				return nil
			}
			if state != "dispatching" {
				return ErrConflict
			}
		case "confirmed":
			if thread != nil {
				if *thread != *in.ThreadId || turn == nil || *turn != *in.TurnId {
					return ErrConflict
				}
				return nil
			}
			if state != "dispatching" && state != "unknown" {
				return ErrConflict
			}
		case "closed":
			if state == "closed" {
				return nil
			}
			if state != "confirmed" && state != "dispatching" {
				return ErrConflict
			}
		}
		var root *uuid.UUID
		if in.ThreadId != nil && in.TurnId != nil {
			value := creditRoot(*in.ThreadId, *in.TurnId)
			root = &value
		}
		_, e = tx.Exec(ctx, `UPDATE personal_conversation_sends SET state=$2,thread_id=COALESCE(thread_id,$3),
			turn_id=COALESCE(turn_id,$4),credit_root=COALESCE(credit_root,$5) WHERE id=$1`, id, in.Outcome, in.ThreadId, in.TurnId, root)
		return e
	})
}
func (s Store) PostEvent(ctx context.Context, id, host uuid.UUID, event credits.CreditEvent) error {
	var scope, thread, turn uuid.UUID
	e := s.DB.QueryRow(ctx, `SELECT p.credit_scope,s.thread_id,s.turn_id FROM personal_conversation_sends s
 JOIN personal_workspaces p ON (p.user_id,p.tenant_id)=(s.user_id,s.tenant_id)
 WHERE s.id=$1 AND s.host_instance_id=$2 AND s.state IN ('confirmed','closed')`, id, host).Scan(&scope, &thread, &turn)
	if e != nil {
		return missing(e)
	}
	if event.Turn != creditRoot(thread, turn).String() {
		return ErrConflict
	}
	e = turncredits.ForExistingAccount(s.DB, scope).Apply(ctx, event)
	if turncredits.NeedsReview(e) {
		return ErrConflict
	}
	return e
}
func (s Store) PrivateHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /internal/v1/imported-credit-operations/{binding_id}/receipts/{receipt}", s.importedReceiptHandler)
	handle := func(path string, op func(http.ResponseWriter, *http.Request, uuid.UUID, uuid.UUID) error) {
		mux.HandleFunc("POST /internal/v1/personal-sends/{send_id}/"+path, func(w http.ResponseWriter, r *http.Request) {
			host, e := hostInstance(r)
			if e != nil {
				failure(w, e)
				return
			}
			id, e := oneUUID([]string{r.PathValue("send_id")})
			if e == nil {
				e = op(w, r, id, host)
			}
			if e != nil {
				failure(w, e)
			}
		})
	}
	handle("claim", func(w http.ResponseWriter, r *http.Request, id, host uuid.UUID) error {
		if r.ContentLength != 0 {
			return ErrInvalid
		}
		v, e := s.Claim(r.Context(), id, host)
		if e == nil {
			respond(w, 200, v)
		}
		return e
	})
	handle("outcome", func(w http.ResponseWriter, r *http.Request, id, host uuid.UUID) error {
		var v wire.DispatchObservation
		if e := readJSON(w, r, &v); e != nil {
			return e
		}
		if e := s.Observe(r.Context(), id, host, v); e != nil {
			return e
		}
		respond(w, 204, nil)
		return nil
	})
	handle("events", func(w http.ResponseWriter, r *http.Request, id, host uuid.UUID) error {
		var v credits.CreditEvent
		if e := readJSON(w, r, &v); e != nil {
			return e
		}
		if e := s.PostEvent(r.Context(), id, host, v); e != nil {
			return e
		}
		respond(w, 204, nil)
		return nil
	})
	return mux
}
