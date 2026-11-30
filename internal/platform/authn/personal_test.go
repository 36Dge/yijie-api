package authn

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"testing"
	"time"
)

func TestPersonalVerifierRequiresSMSClient(t *testing.T) {
	private, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	key := mustJWK(t, private, "local-sms-component", jwa.RS256())
	pub, e := key.PublicKey()
	if e != nil {
		t.Fatal(e)
	}
	keys := jwk.NewSet()
	if e = keys.AddKey(pub); e != nil {
		t.Fatal(e)
	}
	const client = "yijie-personal-desktop"
	v, e := NewPersonalVerifier(testIssuer, client, staticKeySet{set: keys})
	if e != nil {
		t.Fatal(e)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name, client, acr string
		allowed           bool
	}{{"verified phone", client, PersonalSMSAssurance, true}, {"other registered client", "ordinary-client", PersonalSMSAssurance, false}, {"ordinary browser", client, "1", false}} {
		t.Run(tc.name, func(t *testing.T) {
			raw := mustSign(t, key, claims(now, map[string]any{"azp": tc.client, "acr": tc.acr}))
			id, e := v.Verify(context.Background(), raw)
			if tc.allowed {
				if e != nil || id.Issuer != testIssuer || id.Subject == "" {
					t.Fatal("SMS identity unavailable", e)
				}
			} else if !errors.Is(e, ErrUnauthorized) {
				t.Fatal("incorrect assurance accepted")
			}
		})
	}
}
