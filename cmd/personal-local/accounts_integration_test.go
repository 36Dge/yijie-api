//go:build personalintegration

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"crypto/sha256"
	"fmt"
	accounts "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	execwire "github.com/36Dge/yijie-api/internal/contracts/personalexecution"
	credits "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/lestrrat-go/jwx/v3/jwt"
)

type testIssuerKeys struct{ keys jwk.Set }

func componentPeer(t *testing.T, store personal.Store, serviceURI string) (*http.Client, string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := url.Parse(serviceURI)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{identity}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	trusted := x509.NewCertPool()
	trusted.AddCert(certificate)
	srv := httptest.NewUnstartedServer(store.PrivateHandler())
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: trusted}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}
	httpClient := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	t.Cleanup(httpClient.CloseIdleConnections)
	return httpClient, srv.URL
}

func componentHost(t *testing.T, store personal.Store, instance, send uuid.UUID) func(string, any, any, int) {
	t.Helper()
	httpClient, base := componentPeer(t, store, personal.HostIdentityPrefix+instance.String())
	return func(operation string, payload, out any, status int) {
		t.Helper()
		var body bytes.Buffer
		if payload != nil {
			if err := json.NewEncoder(&body).Encode(payload); err != nil {
				t.Fatal(err)
			}
		}
		res, err := httpClient.Post(base+"/internal/v1/personal-sends/"+send.String()+"/"+operation, "application/json", &body)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s returned %d, want %d", operation, res.StatusCode, status)
		}
		if out != nil {
			if err := json.NewDecoder(res.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func (s testIssuerKeys) KeySet(context.Context, string) (jwk.Set, error) { return s.keys, nil }

// Both subjects are issued by this test's ephemeral issuer. No phone, SMS
// provider, product issuer key or desktop authentication substitute is involved.
type accountRequest func(string, string, string, uuid.UUID, uuid.UUID, any, any, int)

func componentIdentity(t *testing.T) (personal.Verifier, func() string) {
	t.Helper()
	const issuer = "https://accounts.component.invalid"
	const client = "yijie-personal-desktop"
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key, err := jwk.Import(private)
	if err != nil {
		t.Fatal(err)
	}
	if err = key.Set(jwk.KeyIDKey, "component"); err != nil {
		t.Fatal(err)
	}
	if err = key.Set(jwk.AlgorithmKey, jwa.RS256()); err != nil {
		t.Fatal(err)
	}
	public, err := key.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := jwk.NewSet()
	if err = keys.AddKey(public); err != nil {
		t.Fatal(err)
	}
	verifier, err := authn.NewPersonalVerifier(issuer, client, testIssuerKeys{keys})
	if err != nil {
		t.Fatal(err)
	}
	token := func() string {
		now := time.Now().UTC().Truncate(time.Second)
		v := jwt.New()
		for k, x := range map[string]any{"iss": issuer, "sub": uuid.NewString(), "aud": []string{authn.AccessTokenAudience}, "iat": now, "nbf": now, "exp": now.Add(5 * time.Minute), "azp": client, "acr": authn.PersonalSMSAssurance} {
			if err := v.Set(k, x); err != nil {
				t.Fatal(err)
			}
		}
		b, err := jwt.Sign(v, jwt.WithKey(jwa.RS256(), key))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return verifier, token
}

func componentAccounts(t *testing.T, db *pgxpool.Pool) (func() string, accountRequest) {
	t.Helper()
	ctx := context.Background()
	verifier, token := componentIdentity(t)
	api := httptest.NewServer(accountRoutes(db, verifier))
	t.Cleanup(api.Close)
	request := func(account, method, path string, tenant, id uuid.UUID, payload, out any, want int) {
		t.Helper()
		var body bytes.Buffer
		if payload != nil {
			if err := json.NewEncoder(&body).Encode(payload); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, api.URL+path, &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+account)
		if tenant != uuid.Nil {
			req.Header.Set("X-Yijie-Tenant-ID", tenant.String())
		}
		if id != uuid.Nil {
			req.Header.Set("Idempotency-Key", id.String())
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s returned %d, want %d", method, path, res.StatusCode, want)
		}
		if out != nil {
			if e := json.NewDecoder(res.Body).Decode(out); e != nil {
				t.Fatal(e)
			}
		}
	}
	return token, request
}

func TestAccountHTTPIsolationAndLateSettlement(t *testing.T) {
	db := personaltest.Pool(t)
	token, request := componentAccounts(t, db)
	a, b := token(), token()
	var wa, wb, returning accounts.PersonalWorkspace
	open := func(tok string, dst *accounts.PersonalWorkspace, status int) {
		request(tok, "POST", "/v1/me/personal-workspace", uuid.Nil, uuid.Nil, nil, dst, status)
	}
	open(a, &wa, 201)
	open(b, &wb, 201)
	open(a, &returning, 200)
	if wa != returning || wa.UserId == wb.UserId || wa.TenantId == wb.TenantId {
		t.Fatal("workspace ownership or idempotency")
	}
	balance := func(tok string, ws accounts.PersonalWorkspace, path string) accounts.CreditSnapshot {
		var v accounts.CreditSnapshot
		request(tok, "GET", path, ws.TenantId, uuid.Nil, nil, &v, 200)
		return v
	}
	if balance(a, wa, "/v1/me/credits").BalanceHundredths != 3000 || balance(b, wb, "/v1/me/credits").BalanceHundredths != 3000 {
		t.Fatal("signup grants")
	}
	host, op := uuid.New(), uuid.New()
	in := accounts.SendIntent{ConversationRef: uuid.New(), HostInstanceId: host, IntentRevision: uuid.New()}
	var accepted, replayed accounts.SendAdmission
	request(a, "POST", "/v1/me/conversation-sends", wa.TenantId, op, in, &accepted, 201)
	path := "/v2/tasks/" + accepted.TaskId.String()
	request(a, "GET", path, wa.TenantId, uuid.Nil, nil, nil, 200)
	request(b, "GET", path, wb.TenantId, uuid.Nil, nil, nil, 404)
	request(b, "GET", "/v1/me/conversation-sends/"+accepted.SendId.String(), wb.TenantId, uuid.Nil, nil, nil, 404)
	detail := "/v1/me/credits?send_id=" + accepted.SendId.String()
	request(b, "GET", detail, wb.TenantId, uuid.Nil, nil, nil, 404)
	if v := balance(a, wa, detail); v.State != "pending" || v.PointsHundredths != nil {
		t.Fatal("pending state")
	}
	worker := componentHost(t, personal.Store{DB: db}, host, accepted.SendId)
	var claim execwire.ClaimResult
	worker("claim", nil, &claim, 200)
	if !claim.AllowDispatch {
		t.Fatal("first claim must permit dispatch")
	}
	worker("claim", nil, &claim, 200)
	if claim.AllowDispatch {
		t.Fatal("repeat claim permitted another dispatch")
	}
	thread, turn := uuid.New(), uuid.New()
	worker("outcome", execwire.DispatchObservation{Outcome: "confirmed", ThreadId: &thread, TurnId: &turn}, nil, 204)
	root := uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-credit-turn-v1/"+thread.String()+"/"+turn.String())).String()
	post := func(e credits.CreditEvent) {
		t.Helper()
		e.Turn = root
		e.Version = turncredits.TariffVersion
		worker("events", e, nil, 204)
	}
	settle := func(name string, quantity int64) {
		operation := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
		post(credits.CreditEvent{Kind: credits.Open, Operation: operation})
		claim := credits.CreditEvent{Kind: credits.Confirm, Operation: operation, Receipt: operation, Lines: []credits.CreditLine{{Meter: "minimax.flash.standard.input", Quantity: quantity}}}
		post(claim)
		post(claim)
	}
	post(credits.CreditEvent{Kind: credits.Start})
	settle("first", 1993334)
	post(credits.CreditEvent{Kind: credits.Close})
	nearZero := balance(a, wa, detail)
	if nearZero.BalanceHundredths != 10 || nearZero.State != "settled" {
		t.Fatal("initial settlement")
	}
	_ = balance(b, wb, "/v1/me/credits")
	settle("late-operation", 23333)
	final := balance(a, wa, detail)
	if final.BalanceHundredths != -25 || final.PointsHundredths == nil || *final.PointsHundredths != 3025 || final.Revision <= nearZero.Revision {
		t.Fatal("late debit or duplicate receipt")
	}
	request(a, "POST", "/v1/me/conversation-sends", wa.TenantId, op, in, &replayed, 200)
	if accepted.SendId != replayed.SendId {
		t.Fatal("duplicate admission")
	}
	next := in
	next.TaskId = &accepted.TaskId
	next.IntentRevision = uuid.New()
	var denied accounts.Error
	request(a, "POST", "/v1/me/conversation-sends", wa.TenantId, uuid.New(), next, &denied, 409)
	if denied.Code != "insufficient_credits" || denied.BalanceHundredths == nil || *denied.BalanceHundredths != -25 {
		t.Fatal("wrong balance on refusal")
	}
	if balance(b, wb, "/v1/me/credits").BalanceHundredths != 3000 {
		t.Fatal("charged B")
	}
	open(a, &returning, 200)
	if returning != wa || balance(a, wa, detail).Revision != final.Revision {
		t.Fatal("changed grant or balance after reopening")
	}
}
