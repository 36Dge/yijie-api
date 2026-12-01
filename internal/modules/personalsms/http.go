package personalsms

import (
	"encoding/json"
	"errors"
	wire "github.com/36Dge/yijie-api/internal/contracts/personalsms"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/google/uuid"
	"io"
	"net/http"
)

func (s Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/sms/challenges", func(w http.ResponseWriter, r *http.Request) {
		var in wire.SmsIntent
		if readRequest(w, r, &in) != nil {
			reply(w, nil, ErrInvalid)
			return
		}
		out, e := s.Send(r.Context(), in)
		reply(w, out, e)
	})
	mux.HandleFunc("POST /internal/v1/sms/challenges/{challenge_id}/verify", func(w http.ResponseWriter, r *http.Request) {
		id, e := uuid.Parse(r.PathValue("challenge_id"))
		var in wire.SmsProof
		if e != nil || readRequest(w, r, &in) != nil {
			reply(w, nil, ErrInvalid)
			return
		}
		sub, e := s.Verify(r.Context(), id, in)
		reply(w, wire.VerifiedPhone{Subject: sub}, e)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 || len(r.TLS.PeerCertificates[0].URIs) != 1 || r.TLS.PeerCertificates[0].URIs[0].String() != pl.IDPPeer {
			w.WriteHeader(403)
			_ = json.NewEncoder(w).Encode(wire.Error{Code: "access_denied"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}
func readRequest(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if e := dec.Decode(v); e != nil {
		return ErrInvalid
	}
	if e := dec.Decode(&struct{}{}); e != io.EOF {
		return ErrInvalid
	}
	return nil
}
func reply(w http.ResponseWriter, v any, e error) {
	if e == nil {
		_ = json.NewEncoder(w).Encode(v)
		return
	}
	code := wire.ErrorCode("unavailable")
	status := 503
	var reason wire.ErrorReason
	switch {
	case errors.Is(e, ErrInvalid):
		status, code = 400, "invalid_request"
	case errors.Is(e, ErrExpired):
		status, code = 403, "expired"
	case errors.Is(e, ErrBudget):
		status, code, reason = 429, "rate_limited", wire.OperatorBudget
	case errors.Is(e, ErrRate):
		status, code = 429, "rate_limited"
	case errors.Is(e, ErrUnknown):
		status, code = 503, "result_unknown"
	}
	var supplier *providerFailure
	if errors.As(e, &supplier) {
		switch supplier.reason {
		case "daily_limit", "frequency_limit", "recipient", "verification_failed", "service_busy", "service_not_enabled":
			reason = wire.ErrorReason(supplier.reason)
		case "billing":
			reason = wire.ServiceBilling
		case "access_key", "ram_permission", "sms_signature", "sms_template", "template_parameters", "sms_scheme", "request_parameters":
			reason = wire.ServiceConfiguration
		default:
			reason = wire.OutcomeUnknown
		}
	}
	body := wire.Error{Code: code}
	if reason != "" {
		body.Reason = &reason
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
