// Package personallocal owns the fixed FEAT-178 loopback deployment boundary.
package personallocal

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/36Dge/yijie-api/internal/platform/ownedcredential"
)

const (
	Issuer   = "https://localhost:18443/realms/yijie-178"
	ClientID = "yijie-personal-desktop"
	IDPPeer  = "spiffe://yijie.local/feat-178/idp"
)

type Environment struct{ Home, DSN, CA, Pin string }

func Load() (Environment, error) {
	var env Environment
	if os.Getenv("YIJIE_ENV") != "local" || os.Getenv("YIJIE_LOGIN_PROFILE") != "phone_sms" || os.Getenv("YIJIE_LOCAL_PROFILE") != "" {
		return env, errors.New("personal local profile required")
	}
	home := os.Getenv("YIJIE_PERSONAL_HOME")
	i, e := os.Lstat(home)
	if e != nil || !filepath.IsAbs(home) || filepath.Clean(home) != home || !i.IsDir() || i.Mode().Perm() != 0700 {
		return env, errors.New("personal directory unavailable")
	}
	meta, ok := i.Sys().(*syscall.Stat_t)
	if !ok || int(meta.Uid) != os.Geteuid() {
		return env, errors.New("personal directory owner mismatch")
	}
	read := func(n string) ([]byte, error) { return ownedcredential.ReadFile(filepath.Join(home, n), 16384) }
	ds, e := read("api-dsn")
	if e != nil {
		return env, errors.New("dedicated database configuration missing")
	}
	defer clear(ds)
	ca, e := read("ca.pem")
	if e != nil {
		return env, errors.New("dedicated CA missing")
	}
	pin, e := read("ca.sha256")
	h := sha256.Sum256(ca)
	if e != nil || strings.TrimSpace(string(pin)) != hex.EncodeToString(h[:]) {
		return env, errors.New("dedicated CA pin mismatch")
	}
	return Environment{home, strings.TrimSpace(string(ds)), filepath.Join(home, "ca.pem"), hex.EncodeToString(h[:])}, nil
}
func (e Environment) TLS(private bool) (*tls.Config, error) {
	cert, e1 := ownedcredential.ReadFile(filepath.Join(e.Home, "server.pem"), 16384)
	key, e2 := ownedcredential.ReadFile(filepath.Join(e.Home, "server.key"), 16384)
	defer clear(key)
	if e1 != nil || e2 != nil {
		return nil, errors.New("personal service identity missing")
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return nil, errors.New("personal service certificate mismatch")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}
	if private {
		b, err := ownedcredential.ReadFile(e.CA, 16384)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(b) {
			return nil, errors.New("personal CA unavailable")
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return cfg, nil
}

type Endpoint struct {
	Port    string
	TLS     *tls.Config
	Handler http.Handler
}

func Serve(parent context.Context, endpoints ...Endpoint) error {
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	servers := make([]*http.Server, 0, len(endpoints))
	var listeners []net.Listener
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()
	for _, ep := range endpoints {
		l, e := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", ep.Port))
		if e != nil {
			return errors.New("personal service port unavailable")
		}
		listeners = append(listeners, tls.NewListener(l, ep.TLS))
		servers = append(servers, &http.Server{Handler: ep.Handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384, ErrorLog: log.New(io.Discard, "", 0)})
	}
	finished := make(chan error, len(servers))
	for i, sv := range servers {
		go func() { finished <- sv.Serve(listeners[i]) }()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-finished:
	}
	for _, sv := range servers {
		if e := sv.Shutdown(context.Background()); err == nil {
			err = e
		}
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
