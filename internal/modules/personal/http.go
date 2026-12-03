package personal

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	identity "github.com/36Dge/yijie-api/internal/modules/identity/domain"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/google/uuid"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

type Verifier interface {
	Verify(context.Context, string) (authn.Identity, error)
}
type Resolver interface {
	ResolvePrincipal(context.Context, string, string) (identity.Principal, error)
}
type API struct {
	Store  Store
	Tokens Verifier
	Users  Resolver
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if status == 401 {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.WriteHeader(status)
	if status != 204 {
		_ = json.NewEncoder(w).Encode(v)
	}
}
func failure(w http.ResponseWriter, err error) {
	var low Insufficient
	var reply personalaccounts.Error
	status := 503
	reply.Code = "unavailable"
	switch {
	case errors.As(err, &low):
		status = 409
		reply.Code = "insufficient_credits"
		reply.BalanceHundredths = &low.Balance
		reply.Revision = &low.Revision
	case errors.Is(err, ErrInvalid):
		status = 400
		reply.Code = "invalid_request"
	case errors.Is(err, authn.ErrUnauthorized):
		status = 401
		reply.Code = "unauthenticated"
	case errors.Is(err, ErrDenied), errors.Is(err, identity.ErrUserSuspended), errors.Is(err, identity.ErrIdentityNotFound):
		status = 403
		reply.Code = "access_denied"
	case errors.Is(err, ErrMissing):
		status = 404
		reply.Code = "not_found"
	case errors.Is(err, ErrClaimExpired):
		status = 409
		reply.Code = "expired"
	case errors.Is(err, ErrConflict):
		status = 409
		reply.Code = "idempotency_conflict"
	}
	respond(w, status, reply)
}
func readJSON(w http.ResponseWriter, r *http.Request, dest any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dest); err != nil {
		return ErrInvalid
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return ErrInvalid
	}
	return nil
}
func oneUUID(values []string) (uuid.UUID, error) {
	if len(values) != 1 {
		return uuid.Nil, ErrInvalid
	}
	id, e := uuid.Parse(values[0])
	if e != nil || id == uuid.Nil || values[0] != id.String() {
		return uuid.Nil, ErrInvalid
	}
	return id, nil
}
func (a API) token(r *http.Request) (authn.Identity, error) {
	hs := r.Header.Values("Authorization")
	if len(hs) != 1 {
		return authn.Identity{}, authn.ErrUnauthorized
	}
	t, e := authn.BearerToken(hs[0])
	if e != nil {
		return authn.Identity{}, e
	}
	return a.Tokens.Verify(r.Context(), t)
}
func (a API) Register(m *http.ServeMux) {
	m.HandleFunc("POST /v1/me/personal-workspace", a.open)
	m.HandleFunc("POST /v1/me/conversation-sends", a.scoped(a.admit))
	m.HandleFunc("GET /v1/me/conversation-sends/{send_id}", a.scoped(a.send))
	m.HandleFunc("GET /v1/me/credits", a.scoped(a.credits))
	m.HandleFunc("GET /v1/me/credits/overview", a.scoped(a.creditOverview))
	m.HandleFunc("POST /v1/me/credits/claims", a.scoped(a.claimCredits))
	m.HandleFunc("GET /v1/me/credits/usage", a.scoped(a.creditUsage))
	m.HandleFunc("PUT /v1/me/credits/usage-labels", a.scoped(a.fillUsageLabels))
	m.HandleFunc("GET /v1/me/credits/postings", a.scoped(a.postings))
	m.HandleFunc("GET /v1/me/credits/postings/{posting_id}/lines", a.scoped(a.postingLines))
}

func creditPageParams(r *http.Request, allowBook bool) (book, cursor string, limit int, err error) {
	book, limit = "account", 50
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", "", 0, ErrInvalid
	}
	for name, values := range query {
		if len(values) != 1 || values[0] == "" {
			return "", "", 0, ErrInvalid
		}
		switch name {
		case "book":
			if !allowBook || (values[0] != "account" && values[0] != "imported") {
				return "", "", 0, ErrInvalid
			}
			book = values[0]
		case "cursor":
			if len(values[0]) > 512 {
				return "", "", 0, ErrInvalid
			}
			cursor = values[0]
		case "limit":
			limit, err = strconv.Atoi(values[0])
			if err != nil || limit < 1 || limit > 100 {
				return "", "", 0, ErrInvalid
			}
		default:
			return "", "", 0, ErrInvalid
		}
	}
	return
}
func (a API) postings(w http.ResponseWriter, r *http.Request, user, tenant uuid.UUID) error {
	book, cursor, limit, e := creditPageParams(r, true)
	if e != nil {
		return e
	}
	page, e := a.Store.Postings(r.Context(), user, tenant, book, limit, cursor)
	if e == nil {
		respond(w, http.StatusOK, page)
	}
	return e
}
func (a API) postingLines(w http.ResponseWriter, r *http.Request, user, tenant uuid.UUID) error {
	id, e := oneUUID([]string{r.PathValue("posting_id")})
	if e != nil {
		return e
	}
	_, cursor, limit, e := creditPageParams(r, false)
	if e != nil {
		return e
	}
	page, e := a.Store.PostingLines(r.Context(), user, tenant, id, limit, cursor)
	if e == nil {
		respond(w, http.StatusOK, page)
	}
	return e
}
func (a API) requestWorkspace(r *http.Request) (user, tenant uuid.UUID, err error) {
	token, err := a.token(r)
	if err != nil {
		return
	}
	principal, err := a.Users.ResolvePrincipal(r.Context(), token.Issuer, token.Subject)
	if err != nil {
		return
	}
	tenant, err = oneUUID(r.Header.Values("X-Yijie-Tenant-ID"))
	return principal.UserID, tenant, err
}

func (a API) scoped(handler func(http.ResponseWriter, *http.Request, uuid.UUID, uuid.UUID) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, tenant, err := a.requestWorkspace(r)
		if err == nil {
			err = handler(w, r, user, tenant)
		}
		if err != nil {
			failure(w, err)
		}
	}
}
func (a API) open(w http.ResponseWriter, r *http.Request) {
	tok, e := a.token(r)
	if e != nil {
		failure(w, e)
		return
	}
	if r.ContentLength != 0 || len(r.URL.Query()) != 0 || r.Header.Get("X-Yijie-Tenant-ID") != "" {
		failure(w, ErrInvalid)
		return
	}
	ws, created, e := a.Store.Open(r.Context(), tok)
	if e != nil {
		failure(w, e)
		return
	}
	status := 200
	if created {
		status = 201
	}
	respond(w, status, ws)
}
func (a API) admit(w http.ResponseWriter, r *http.Request, user, tenant uuid.UUID) error {
	k, e := oneUUID(r.Header.Values("Idempotency-Key"))
	if e != nil {
		return e
	}
	var v personalaccounts.SendIntent
	if e = readJSON(w, r, &v); e != nil {
		return e
	}
	result, created, e := a.Store.Admit(r.Context(), user, tenant, k, v)
	if e == nil {
		status := 200
		if created {
			status = 201
		}
		respond(w, status, result)
	}
	return e
}
func (a API) send(w http.ResponseWriter, r *http.Request, user, tenant uuid.UUID) error {
	id, e := oneUUID([]string{r.PathValue("send_id")})
	if e != nil {
		return e
	}
	v, e := a.Store.ReadSend(r.Context(), user, tenant, id)
	if e == nil {
		respond(w, 200, v)
	}
	return e
}
func (a API) credits(w http.ResponseWriter, r *http.Request, user, tenant uuid.UUID) error {
	var send *uuid.UUID
	for k, v := range r.URL.Query() {
		if k != "send_id" {
			return ErrInvalid
		}
		id, e := oneUUID(v)
		if e != nil {
			return e
		}
		send = &id
	}
	v, e := a.Store.Credits(r.Context(), user, tenant, send)
	if e == nil {
		respond(w, 200, v)
	}
	return e
}
