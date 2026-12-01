package personalsms

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
	Limit    int       `json:"limit"`
	Campaign uuid.UUID `json:"campaign"`
	IndexKey []byte    `json:"index_key"`
	Allowed  []string  `json:"allowed"`
}
type formValues struct {
	ID, Secret, Scheme, Sign, Template, A, B string
	Limit                                    int
}

func normalizePhone(raw string) string {
	s := strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(raw))
	if !strings.HasPrefix(s, "+") {
		s = "+86" + s
	}
	return s
}
func (c Config) key(phone string) []byte {
	m := hmac.New(sha256.New, c.IndexKey)
	m.Write([]byte("yijie-sms-index-v1\x00" + phone))
	return m.Sum(nil)
}
func (c Config) allowed(key []byte) bool {
	for _, s := range c.Allowed {
		raw, e := hex.DecodeString(s)
		if e == nil && hmac.Equal(raw, key) {
			return true
		}
	}
	return false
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
	if c.ID == "" || c.Secret == "" || len(c.ID) > 256 || len(c.Secret) > 256 || c.Sign == "" || len(c.Sign) > 256 || c.Template == "" || len(c.Template) > 64 || len([]rune(c.Scheme)) > 20 || c.Campaign == uuid.Nil || len(c.IndexKey) != 32 || c.Limit < 1 || c.Limit > 1_000_000 {
		return errors.New("invalid SMS configuration")
	}
	if len(c.Allowed) != 0 && (len(c.Allowed) != 2 || c.Allowed[0] == c.Allowed[1]) {
		return errors.New("invalid recipient binding")
	}
	for _, k := range c.Allowed {
		b, e := hex.DecodeString(k)
		if e != nil || len(b) != 32 {
			return errors.New("invalid recipient binding")
		}
	}
	return nil
}
func Load() (Config, error) {
	raw, e := keychainRead()
	if e != nil {
		return Config{}, e
	}
	defer clear(raw)
	var c Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || c.validate() != nil {
		return Config{}, ErrSecureStore
	}
	return c, nil
}
func Configure(openRegistration bool) error {
	if e := Probe(); e != nil {
		return e
	}
	previous, e := Load()
	if e != nil && !errors.Is(e, ErrUnconfigured) {
		return e
	}
	form, e := showForm(previous, openRegistration)
	if e != nil {
		return e
	}
	defer clear(form)
	var input formValues
	if e = json.Unmarshal(form, &input); e != nil {
		return errors.New("invalid configuration form")
	}
	c := Config{ID: strings.TrimSpace(input.ID), Secret: strings.TrimSpace(input.Secret), Scheme: strings.TrimSpace(input.Scheme), Sign: strings.TrimSpace(input.Sign), Template: strings.TrimSpace(input.Template), Limit: input.Limit, Campaign: previous.Campaign, IndexKey: previous.IndexKey}
	if c.ID == "" && c.Secret == "" {
		c.ID, c.Secret = previous.ID, previous.Secret
	}
	if c.IndexKey == nil {
		c.IndexKey = make([]byte, 32)
		if _, e = rand.Read(c.IndexKey); e != nil {
			return ErrSecureStore
		}
		c.Campaign = uuid.New()
	}
	if openRegistration || input.A == "" && input.B == "" {
		c.Allowed = previous.Allowed
	} else {
		a, b := normalizePhone(input.A), normalizePhone(input.B)
		if !phonePattern.MatchString(a) || !phonePattern.MatchString(b) || a == b {
			return errors.New("two distinct mainland phone numbers are required")
		}
		c.Allowed = []string{hex.EncodeToString(c.key(a)), hex.EncodeToString(c.key(b))}
	}
	if e = c.validate(); e != nil {
		return e
	}
	if !openRegistration && (len(c.Allowed) != 2 || c.Limit > 100) {
		return errors.New("restricted setup requires two recipients and a limit of 1 to 100")
	}
	raw, e := json.Marshal(c)
	if e != nil {
		return ErrSecureStore
	}
	defer clear(raw)
	return keychainSave(raw)
}
