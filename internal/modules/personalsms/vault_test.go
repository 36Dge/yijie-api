package personalsms

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

// These synthetic hashes and key match the original on-disk format for the
// two test numbers ending in 0000 and 0001.
const (
	legacyPhoneKeyA  = "23b20070d68b85b39c869262c71c5ead8cc3968264ec89c21e02481a54a57f1a"
	legacyPhoneKeyB  = "0a838cdbee6e510321115ce274fb006150b6476c7690087e5ef20ab4b8881414"
	legacyConfigJSON = `{
		"id":"example-id","secret":"example-secret","scheme":"","sign":"example","template":"example",
		"limit":2,"campaign":"c77eaab4-32a7-4d92-9af5-b22e8b460969",
		"index_key":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=",
		"allowed":["` + legacyPhoneKeyA + `","` + legacyPhoneKeyB + `"]
	}`
)

func TestCreateSMSConfigForOpenRegistration(t *testing.T) {
	input := formValues{ID: "example-id", Secret: "example-secret", Sign: "example", Template: "example"}
	config, err := input.config(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if len(config.IndexKey) != 32 || config.Campaign == uuid.Nil {
		t.Fatal("new configuration needs a protected identity")
	}
}

func TestSaveLegacyConfigPreservesIdentity(t *testing.T) {
	original, err := decodeConfig([]byte(legacyConfigJSON))
	if err != nil {
		t.Fatal(err)
	}
	updated, err := (formValues{Sign: "updated", Template: original.Template}).config(original)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := json.Marshal(updated)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(saved, []byte(`"allowed"`)) {
		t.Fatal("saved configuration still contains the retired list")
	}
	reloaded, err := decodeConfig(saved)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reloaded.IndexKey, original.IndexKey) || reloaded.Campaign != original.Campaign ||
		reloaded.ID != original.ID || reloaded.Secret != original.Secret || reloaded.Limit != original.Limit ||
		reloaded.Sign != "updated" {
		t.Fatal("configuration update lost the saved identity or provider settings")
	}
}
