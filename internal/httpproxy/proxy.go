// Package httpproxy forwards HTTP requests using credentials held by the host.
// It passes request and response bodies through without interpreting them.
package httpproxy

import (
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
)

// Authenticator applies host credentials to an outgoing request. It may be
// called concurrently. A failure prevents the request from reaching the
// upstream; its error text is never returned to the client or logged.
type Authenticator func(*http.Request) error

// NewHTTP forwards to the exact endpoint, including its path and query. Incoming
// URLs cannot change that destination. Credentials belong in headers, not URL
// userinfo. A nil authenticator is valid for an unauthenticated upstream.
//
// Client authorization and cookies are removed before host headers are applied.
// Other end-to-end headers and bodies pass through, including streaming replies.
// The upstream is trusted not to reflect credentials in its responses; response
// payloads are not inspected or redacted.
func NewHTTP(endpoint string, authenticate Authenticator) (*httputil.ReverseProxy, error) {
	target, err := url.Parse(endpoint)
	if err != nil || target.Hostname() == "" ||
		(target.Scheme != "http" && target.Scheme != "https") ||
		target.User != nil || target.Fragment != "" || target.Opaque != "" {
		return nil, errors.New("proxy endpoint must be an absolute HTTP(S) URL without userinfo or a fragment")
	}

	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			endpoint := *target
			r.Out.URL = &endpoint
			r.Out.Host = target.Host
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Proxy-Authorization")
			r.Out.Header.Del("Cookie")
		},
		Transport:     &credentialTransport{authenticate: authenticate},
		FlushInterval: -1,
		// Transport errors can contain credential-provider errors or URL queries.
		ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "HTTP upstream unavailable", http.StatusBadGateway)
		},
	}, nil
}

type credentialTransport struct {
	authenticate Authenticator
}

func (t *credentialTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.authenticate != nil {
		r = r.Clone(r.Context())
		if err := t.authenticate(r); err != nil {
			if r.Body != nil {
				_ = r.Body.Close()
			}
			return nil, err
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}
