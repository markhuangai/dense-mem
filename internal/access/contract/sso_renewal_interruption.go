package contract

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"weak"
)

type ssoRenewalRecheckKey struct{}

// WithSSORenewalRecheck marks the budget of an already authenticated Recall
// recheck, not ordinary sign-in, token issuance or a provider-local timeout.
func WithSSORenewalRecheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, ssoRenewalRecheckKey{}, ctx)
}

// SSORenewalRecheckInterruption requires the inherited request cancellation
// and the actual standard context sentinel in a single cause chain. An
// independent HTTP or socket timeout may merely implement Is(DeadlineExceeded)
// and must not become optional if the Recall deadline also happens to expire.
func SSORenewalRecheckInterruption(ctx context.Context, cause error) error {
	budget, ok := ctx.Value(ssoRenewalRecheckKey{}).(context.Context)
	if !ok || cause == nil {
		return nil
	}
	stopped := budget.Err()
	if stopped == nil || stopped != ctx.Err() {
		return nil
	}
	if stopped == context.DeadlineExceeded {
		deadline, hasDeadline := budget.Deadline()
		if own, ok := ctx.Deadline(); ok && (!hasDeadline || own.Before(deadline)) {
			return nil
		}
	}
	for err := cause; err != nil; err = errors.Unwrap(err) {
		if err == stopped {
			return stopped
		}
	}
	return nil
}

// ObserveSSORenewalHTTP bridges SDK operations that stringify body I/O errors,
// retry after a real response, or replace an earlier exchange failure with the
// ambient context error. It observes the first exchange and actual same-origin
// redirects followed by net/http, not a new SDK authentication probe. It never
// retains a raw error, response body or credential. Unmarked clients are
// returned as-is. Call finished only after the SDK operation returns.
func ObserveSSORenewalHTTP(ctx context.Context, client *http.Client) (observed *http.Client, finished func() error) {
	if ctx.Value(ssoRenewalRecheckKey{}) == nil {
		return client, func() error { return nil }
	}
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	base := copy.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	proof := &ssoRenewalTransport{base: base}
	copy.Transport = proof
	return &copy, func() error {
		if stopped := proof.stopped.Load(); stopped != nil {
			return *stopped
		}
		return nil
	}
}

type ssoRenewalOrigin struct{ scheme, host, port string }

func renewalOrigin(u *url.URL) ssoRenewalOrigin {
	if u == nil || u.User != nil {
		return ssoRenewalOrigin{}
	}
	scheme, host, port := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()), u.Port()
	if host == "" || scheme != "https" && scheme != "http" {
		return ssoRenewalOrigin{}
	}
	if port == "" {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	return ssoRenewalOrigin{scheme, host, port}
}

type ssoRenewalRedirect struct {
	response weak.Pointer[http.Response]
	origin   ssoRenewalOrigin
	method   string
}

type ssoRenewalTransport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	started bool
	next    ssoRenewalRedirect
	stopped atomic.Pointer[error]
}

func (p *ssoRenewalTransport) observe(req *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started {
		p.started = true
		return true
	}
	next := p.next
	p.next = ssoRenewalRedirect{}
	// net/http sets Response to the specific redirect response. A fresh
	// SDK probe has no such link and cannot establish a new proof chain.
	return req.Response != nil && next.response.Value() == req.Response &&
		next.method == req.Method && next.origin == renewalOrigin(req.URL)
}

func (p *ssoRenewalTransport) rememberRedirect(req *http.Request, resp *http.Response) {
	method := req.Method
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther:
		if method != http.MethodGet && method != http.MethodHead {
			method = http.MethodGet
		}
	case http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		// net/http preserves the method and follows only if a required body
		// can be replayed. Actual following is proven by the next request.
	default:
		return
	}
	origin := renewalOrigin(req.URL)
	if origin.host == "" || resp.Header.Get("Location") == "" {
		return
	}
	// Keep only a weak identity and detached origin components, not the
	// response, request URL or headers.
	origin = ssoRenewalOrigin{strings.Clone(origin.scheme), strings.Clone(origin.host), strings.Clone(origin.port)}
	p.mu.Lock()
	p.next = ssoRenewalRedirect{weak.Make(resp), origin, method}
	p.mu.Unlock()
}

func (p *ssoRenewalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	observed := p.observe(req)
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		// A pre-dispatch cancellation on the original exchange or a
		// followed redirect does not overwrite a terminal reply. A later
		// SDK probe must not dispatch or turn a prior failure into proof.
		if observed {
			p.capture(ctx, err)
		}
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := p.base.RoundTrip(req)
	if !observed {
		return resp, err
	}
	if err != nil && resp == nil {
		p.capture(ctx, err)
	} else if err == nil && resp != nil {
		if resp.Body != nil && resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			resp.Body = &ssoRenewalBody{ReadCloser: resp.Body, capture: func(err error) { p.capture(ctx, err) }}
		}
		p.rememberRedirect(req, resp)
	}
	return resp, err
}

func (p *ssoRenewalTransport) capture(ctx context.Context, cause error) {
	if stopped := SSORenewalRecheckInterruption(ctx, cause); stopped != nil {
		p.stopped.Store(&stopped)
	}
}

type ssoRenewalBody struct {
	io.ReadCloser
	first   sync.Once
	capture func(error)
}

func (b *ssoRenewalBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.first.Do(func() { b.capture(err) })
	}
	return n, err
}
