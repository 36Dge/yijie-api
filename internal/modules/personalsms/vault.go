package personalsms

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"regexp"
	"strings"
)

var (
	ErrCancelled    = errors.New("configuration cancelled")
	ErrSecureStore  = errors.New("SMS login keychain unavailable")
	ErrUnconfigured = errors.New("SMS configuration is missing")
	phonePattern    = regexp.MustCompile(`^\+861[0-9]{10}$`)
	codePattern     = regexp.MustCompile(`^[0-9]{6}$`)
)

type Config struct {
	ID       string    `json:"id"`
	Secret   string    `json:"secret"`
	Scheme   string    `json:"scheme"`
	Sign     string    `json:"sign"`
	Template string    `json:"template"`
	Limit    int       `json:"limit,omitempty"` // Read older Keychain records; no spending policy.
	Campaign uuid.UUID `json:"campaign"`
	IndexKey []byte    `json:"index_key"`
}
type formValues struct {
	ID, Secret, Scheme, Sign, Template string
}

func (c Config) key(phone string) []byte {
	m := hmac.New(sha256.New, c.IndexKey)
	m.Write([]byte("yijie-sms-index-v1\x00" + phone))
	return m.Sum(nil)
}
func (c Config) aead() (cipher.AEAD, error) {
	h := hmac.New(sha256.New, c.IndexKey)
	h.Write([]byte("yijie-178/short-lived-phone/v1"))
	block, e := aes.NewCipher(h.Sum(nil))
	if e != nil {
		return nil, e
	}
	return cipher.NewGCMWithRandomNonce(block)
}
func (c Config) validate() error {
	if c.ID == "" || c.Secret == "" || len(c.ID) > 256 || len(c.Secret) > 256 || c.Sign == "" || len(c.Sign) > 256 || c.Template == "" || len(c.Template) > 64 || len([]rune(c.Scheme)) > 20 || c.Campaign == uuid.Nil || len(c.IndexKey) != 32 {
		return errors.New("invalid SMS configuration")
	}
	return nil
}
func Load() (Config, error) {
	raw, e := keychainRead()
	if e != nil {
		return Config{}, e
	}
	defer clear(raw)
	return decodeConfig(raw)
}

func decodeConfig(raw []byte) (Config, error) {
	var stored struct {
		Config
		// Old Keychain records also contained recipient hashes. Read them only for format compatibility.
		LegacyRecipients []string `json:"allowed"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&stored) != nil || stored.Config.validate() != nil {
		return Config{}, ErrSecureStore
	}
	return stored.Config, nil
}
func Configure() error {
	if e := Probe(); e != nil {
		return e
	}
	previous, e := Load()
	if e != nil && !errors.Is(e, ErrUnconfigured) {
		return e
	}
	form, e := showForm(previous)
	if e != nil {
		return e
	}
	defer clear(form)
	var input formValues
	if e = json.Unmarshal(form, &input); e != nil {
		return errors.New("invalid configuration form")
	}
	c, e := input.config(previous)
	if e != nil {
		return e
	}
	raw, e := json.Marshal(c)
	if e != nil {
		return ErrSecureStore
	}
	defer clear(raw)
	return keychainSave(raw)
}

func (input formValues) config(c Config) (Config, error) {
	id, secret := strings.TrimSpace(input.ID), strings.TrimSpace(input.Secret)
	if id != "" || secret != "" {
		c.ID, c.Secret = id, secret
	}
	c.Scheme = strings.TrimSpace(input.Scheme)
	c.Sign = strings.TrimSpace(input.Sign)
	c.Template = strings.TrimSpace(input.Template)
	if c.IndexKey == nil {
		c.IndexKey = make([]byte, 32)
		if _, err := rand.Read(c.IndexKey); err != nil {
			return Config{}, ErrSecureStore
		}
		c.Campaign = uuid.New()
	}
	if err := c.validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}
