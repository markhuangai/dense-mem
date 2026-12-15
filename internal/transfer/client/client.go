package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/netguard"
	"github.com/markhuangai/dense-mem/internal/transfer"
)

type client struct{ http *http.Client }

func New() *client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: netguard.DialControl}
	return &client{http: &http.Client{
		Transport: &http.Transport{Proxy: nil, DialContext: dialer.DialContext, DisableCompression: true, ForceAttemptHTTP2: true,
			TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 20 * time.Second, MaxResponseHeaderBytes: 16 << 10, MaxIdleConns: 8, IdleConnTimeout: 30 * time.Second},
		Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func retryAfter(raw string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(raw, 10, 32); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if value, err := http.ParseTime(raw); err == nil && value.After(now) {
		return value.Sub(now)
	}
	return 0
}

func (c *client) Exchange(ctx context.Context, base string, wire transfer.WireRequest) (*transfer.WireReply, time.Duration, error) {
	normalized, err := transfer.SourceBase(base)
	if err != nil || normalized != base {
		return nil, 0, transfer.ErrInvalid
	}
	body, err := json.Marshal(wire)
	if err != nil || len(body) > transfer.MaxWireBytes {
		return nil, 0, transfer.ErrInvalid
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+transfer.Route, bytes.NewReader(body))
	if err != nil {
		return nil, 0, transfer.ErrInvalid
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		var certificate *tls.CertificateVerificationError
		if errors.Is(err, netguard.ErrAddressBlocked) {
			return nil, 0, &transfer.PeerFailure{Reason: "source_address_blocked"}
		}
		if errors.As(err, &certificate) {
			return nil, 0, &transfer.PeerFailure{Reason: "certificate_invalid"}
		}
		var dns *net.DNSError
		if errors.As(err, &dns) {
			return nil, 0, &transfer.PeerFailure{Reason: "source_dns_failed", Transient: true}
		}
		return nil, 0, &transfer.PeerFailure{Reason: "connection_failed", Transient: true}
	}
	defer response.Body.Close()
	delay := retryAfter(response.Header.Get("Retry-After"), time.Now().UTC())
	if remaining, err := strconv.Atoi(response.Header.Get("X-RateLimit-Remaining")); err == nil && remaining <= 0 {
		if reset, err := strconv.ParseInt(response.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			if wait := time.Until(time.Unix(reset, 0)); wait > delay {
				delay = wait
			}
		}
	}
	if response.StatusCode != http.StatusOK {
		transient := false
		switch response.StatusCode {
		case 408, 429, 500, 502, 503, 504:
			transient = true
		}
		return nil, delay, &transfer.PeerFailure{Status: response.StatusCode, Reason: "peer_http_rejection", Transient: transient, RetryAfter: delay}
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || response.Header.Get("Content-Encoding") != "" {
		return nil, 0, transfer.ErrIntegrity
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, transfer.MaxWireBytes+1))
	if readErr != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		var networkError net.Error
		if errors.Is(readErr, io.ErrUnexpectedEOF) || errors.As(readErr, &networkError) {
			return nil, 0, &transfer.PeerFailure{Reason: "incomplete_response", Transient: true}
		}
		return nil, 0, transfer.ErrIntegrity
	}
	if len(data) > transfer.MaxWireBytes {
		return nil, 0, transfer.ErrIntegrity
	}
	var envelope struct {
		Data transfer.WireReply `json:"data"`
	}
	if err := jsonstrict.Decode(bytes.NewReader(data), &envelope, transfer.MaxWireBytes); err != nil {
		return nil, 0, transfer.ErrIntegrity
	}
	if envelope.Data.Envelope == "" || transfer.ValidateIdentity(envelope.Data.Source) != nil {
		return nil, 0, transfer.ErrIntegrity
	}
	return &envelope.Data, delay, nil
}
