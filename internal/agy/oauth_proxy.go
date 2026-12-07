package agy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alexghr/pact/internal/oauth"
	"golang.org/x/oauth2"
)

const (
	oauthTokenHost    = "oauth2.googleapis.com"
	oauthTokenPort    = "443"
	maxTokenFormBytes = 64 << 10
	hostAuthTimeout   = refreshTimeout + 15*time.Second
)

type oauthProxyOptions struct {
	targetHost      string
	targetPort      string
	upstreamBaseURL string
	systemCABundle  []byte
	baseEnv         []string
}

// oauthProxy runs on container loopback as agy's HTTPS_PROXY. It terminates TLS
// solely for oauth2.googleapis.com:443 using an ephemeral in-memory CA and
// intercepts only POST /token requests carrying the session's dummy refresh
// token, exchanging them via hostbridge POST /harness/agy-auth. All other
// hosts use transparent raw TCP CONNECT tunneling with end-to-end TLS intact.
type oauthProxy struct {
	authURL         string
	dummyRefresh    string
	targetHost      string
	targetPort      string
	upstreamBaseURL string
	addr            string
	caDir           string
	caBundlePath    string
	leafCert        tls.Certificate
	listener        net.Listener
	authClient      *http.Client
	upstreamClient  *http.Client

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	mu        sync.Mutex
	conns     map[net.Conn]struct{}
	closeOnce sync.Once
}

func newOAuthProxy(authURL, dummyRefresh string, baseEnv []string) (*oauthProxy, error) {
	return newOAuthProxyWithOptions(authURL, dummyRefresh, oauthProxyOptions{baseEnv: baseEnv})
}

func newOAuthProxyWithOptions(authURL, dummyRefresh string, opts oauthProxyOptions) (*oauthProxy, error) {
	if authURL == "" || dummyRefresh == "" {
		return nil, errors.New("oauth proxy requires authURL and dummy refresh token")
	}
	targetHost := opts.targetHost
	if targetHost == "" {
		targetHost = oauthTokenHost
	}
	targetPort := opts.targetPort
	if targetPort == "" {
		targetPort = oauthTokenPort
	}
	upstreamBaseURL := opts.upstreamBaseURL
	if upstreamBaseURL == "" {
		upstreamBaseURL = "https://" + net.JoinHostPort(targetHost, targetPort)
	}

	sysBundle := opts.systemCABundle
	if len(sysBundle) == 0 {
		var err error
		sysBundle, err = readSystemCABundle(opts.baseEnv)
		if err != nil {
			return nil, err
		}
	}

	caPEM, leafCert, err := generateEphemeralCerts(targetHost)
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral OAuth proxy certs: %w", err)
	}

	caDir, err := os.MkdirTemp("", "pact-agy-ca-*")
	if err != nil {
		return nil, fmt.Errorf("create OAuth proxy CA directory: %w", err)
	}
	caBundlePath := filepath.Join(caDir, "ca-certificates.crt")
	var merged bytes.Buffer
	merged.Write(sysBundle)
	if len(sysBundle) > 0 && sysBundle[len(sysBundle)-1] != '\n' {
		merged.WriteByte('\n')
	}
	merged.Write(caPEM)
	if err := os.WriteFile(caBundlePath, merged.Bytes(), 0o600); err != nil {
		_ = os.RemoveAll(caDir)
		return nil, fmt.Errorf("write OAuth proxy CA bundle: %w", err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(sysBundle) {
		_ = os.RemoveAll(caDir)
		return nil, errors.New("parse system CA bundle for OAuth proxy")
	}
	upstreamClient := oauth.NewHTTPClient(oauth.HTTPClientOptions{
		RootCAs:      pool,
		DisableProxy: true,
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(caDir)
		return nil, fmt.Errorf("listen on OAuth proxy: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &oauthProxy{
		authURL:         authURL,
		dummyRefresh:    dummyRefresh,
		targetHost:      strings.ToLower(targetHost),
		targetPort:      targetPort,
		upstreamBaseURL: strings.TrimRight(upstreamBaseURL, "/"),
		addr:            listener.Addr().String(),
		caDir:           caDir,
		caBundlePath:    caBundlePath,
		leafCert:        leafCert,
		listener:        listener,
		authClient: oauth.NewHTTPClient(oauth.HTTPClientOptions{
			DisableProxy:      true,
			DisableKeepAlives: true,
		}),
		upstreamClient: upstreamClient,
		ctx:            ctx,
		cancel:         cancel,
		conns:          make(map[net.Conn]struct{}),
	}

	p.wg.Go(p.acceptLoop)
	return p, nil
}

func (p *oauthProxy) close() {
	p.closeOnce.Do(func() {
		p.cancel()
		_ = p.listener.Close()
		p.mu.Lock()
		for c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
		_ = os.RemoveAll(p.caDir)
	})
}

func (p *oauthProxy) acceptLoop() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.wg.Go(func() {
			p.serveConn(conn)
		})
	}
}

func (p *oauthProxy) trackConn(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *oauthProxy) untrackConn(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

func (p *oauthProxy) serveConn(conn net.Conn) {
	defer conn.Close()
	if !p.trackConn(conn) {
		return
	}
	defer p.untrackConn(conn)

	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}

	if !p.isTokenTarget(req.Host) {
		p.tunnelTCP(conn, br, req.Host)
		return
	}
	p.serveTokenMITM(conn, br)
}

func (p *oauthProxy) isTokenTarget(hostport string) bool {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == p.targetHost && port == p.targetPort
}

func (p *oauthProxy) tunnelTCP(clientConn net.Conn, clientReader *bufio.Reader, target string) {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	upstreamConn, err := dialer.DialContext(p.ctx, "tcp", target)
	if err != nil {
		_, _ = io.WriteString(clientConn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	defer upstreamConn.Close()
	if !p.trackConn(upstreamConn) {
		return
	}
	defer p.untrackConn(upstreamConn)

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(upstreamConn, clientReader)
		closeWrite(upstreamConn)
	})
	_, _ = io.Copy(clientConn, upstreamConn)
	closeWrite(clientConn)
	wg.Wait()
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func (p *oauthProxy) serveTokenMITM(clientConn net.Conn, clientReader *bufio.Reader) {
	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	tlsConn := tls.Server(&bufferedConn{Conn: clientConn, r: clientReader}, &tls.Config{
		Certificates: []tls.Certificate{p.leafCert},
		NextProtos:   []string{"http/1.1"},
		MinVersion:   tls.VersionTLS12,
	})
	handshakeCtx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
	err := tlsConn.HandshakeContext(handshakeCtx)
	cancel()
	if err != nil {
		return
	}
	defer tlsConn.Close()

	tlsReader := bufio.NewReader(tlsConn)
	for {
		req, err := http.ReadRequest(tlsReader)
		if err != nil {
			return
		}
		keepAlive := p.handleTokenRequest(tlsConn, req)
		_ = req.Body.Close()
		if !keepAlive || req.Close {
			return
		}
	}
}

func (p *oauthProxy) handleTokenRequest(w io.Writer, req *http.Request) bool {
	if req.Method == http.MethodPost && req.URL.Path == "/token" {
		body, err := io.ReadAll(io.LimitReader(req.Body, maxTokenFormBytes+1))
		if err != nil {
			return false
		}
		if len(body) <= maxTokenFormBytes {
			if form, err := url.ParseQuery(string(body)); err == nil &&
				form.Get("grant_type") == "refresh_token" &&
				subtle.ConstantTimeCompare([]byte(form.Get("refresh_token")), []byte(p.dummyRefresh)) == 1 {
				return p.writeHostRenewal(w, req.Close)
			}
			return p.forwardUpstream(w, req, bytes.NewReader(body))
		}
		return p.forwardUpstream(w, req, io.MultiReader(bytes.NewReader(body), req.Body))
	}
	return p.forwardUpstream(w, req, req.Body)
}

func (p *oauthProxy) writeHostRenewal(w io.Writer, closeConn bool) bool {
	status, payload := p.exchangeHostAuth()
	headers := http.Header{
		"Content-Type":  []string{"application/json"},
		"Cache-Control": []string{"no-store"},
	}
	if closeConn {
		headers.Set("Connection", "close")
	}
	resp := &http.Response{
		StatusCode:    status,
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        headers,
		Body:          io.NopCloser(bytes.NewReader(payload)),
		ContentLength: int64(len(payload)),
		Close:         closeConn,
	}
	return resp.Write(w) == nil && !closeConn
}

func (p *oauthProxy) exchangeHostAuth() (int, []byte) {
	failBody, _ := json.Marshal(oauth.ErrorResponse{
		Error:       "temporarily_unavailable",
		Description: "host Antigravity token refresh unavailable",
	})

	reqCtx, cancel := context.WithTimeout(p.ctx, hostAuthTimeout)
	defer cancel()
	tok, err := oauth.Refresh(reqCtx, p.authClient, oauth2.Config{
		Endpoint: oauth2.Endpoint{TokenURL: p.authURL},
	}, p.dummyRefresh)
	if err != nil || tok.ExpiresIn <= 0 {
		return http.StatusServiceUnavailable, failBody
	}
	payload, err := json.Marshal(oauth.TokenResponse{
		AccessToken: tok.AccessToken,
		TokenType:   tok.Type(),
		ExpiresIn:   tok.ExpiresIn,
	})
	if err != nil {
		return http.StatusServiceUnavailable, failBody
	}
	return http.StatusOK, payload
}

func (p *oauthProxy) forwardUpstream(w io.Writer, req *http.Request, body io.Reader) bool {
	targetURL := p.upstreamBaseURL + req.URL.RequestURI()
	outReq, err := http.NewRequestWithContext(p.ctx, req.Method, targetURL, body)
	if err != nil {
		return false
	}
	outReq.Header = req.Header.Clone()
	outReq.Header.Del("Content-Length")
	outReq.Header.Del("Proxy-Connection")
	outReq.Header.Del("Proxy-Authorization")

	resp, err := p.upstreamClient.Do(outReq)
	if err != nil {
		errBody := []byte("upstream OAuth endpoint unavailable")
		failResp := &http.Response{
			StatusCode:    http.StatusBadGateway,
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        http.Header{"Content-Type": []string{"text/plain"}},
			Body:          io.NopCloser(bytes.NewReader(errBody)),
			ContentLength: int64(len(errBody)),
			Close:         true,
		}
		_ = failResp.Write(w)
		return false
	}
	defer resp.Body.Close()
	resp.ProtoMajor, resp.ProtoMinor = 1, 1
	resp.Close = req.Close || resp.Close
	return resp.Write(w) == nil && !resp.Close
}

func generateEphemeralCerts(dnsName string) ([]byte, tls.Certificate, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	caSerial, err := randomSerial()
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          caSerial,
		Subject:               pkix.Name{CommonName: "Pact Ephemeral OAuth Proxy CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	leafSerial, err := randomSerial()
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: leafSerial,
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	return caPEM, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, nil
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	return rand.Int(rand.Reader, limit)
}

func readSystemCABundle(baseEnv []string) ([]byte, error) {
	var envCertFile string
	for _, entry := range baseEnv {
		if v, ok := strings.CutPrefix(entry, "SSL_CERT_FILE="); ok {
			envCertFile = v
			break
		}
	}
	candidates := []string{
		envCertFile,
		"/etc/ssl/certs/ca-certificates.crt",
		"/etc/ssl/cert.pem",
		"/etc/pki/tls/certs/ca-bundle.crt",
	}
	for _, path := range candidates {
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err == nil && len(bytes.TrimSpace(data)) > 0 {
			return data, nil
		}
	}
	return nil, errors.New("cannot locate system CA certificate bundle for OAuth proxy")
}

func readProjectedRefreshToken(baseStateDir string) string {
	data, err := os.ReadFile(filepath.Join(baseStateDir, loginFile))
	if err != nil {
		return ""
	}
	var login projectedLogin
	if json.Unmarshal(data, &login) != nil {
		return ""
	}
	return login.Token.RefreshToken
}

func proxyChildEnv(base []string, proxyAddr, caBundle string) []string {
	proxyURL := "http://" + proxyAddr
	out := make([]string, 0, len(base)+4)
	hasHTTPSProxy := false
	hasHTTPSProxyLower := false
	hasSSLCertFile := false
	hasNoProxy := false
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		switch k {
		case "HTTPS_PROXY":
			out = append(out, "HTTPS_PROXY="+proxyURL)
			hasHTTPSProxy = true
		case "https_proxy":
			out = append(out, "https_proxy="+proxyURL)
			hasHTTPSProxyLower = true
		case "SSL_CERT_FILE":
			out = append(out, "SSL_CERT_FILE="+caBundle)
			hasSSLCertFile = true
		case "NO_PROXY":
			out = append(out, "NO_PROXY="+mergeNoProxy(v))
			hasNoProxy = true
		case "no_proxy":
			out = append(out, "no_proxy="+mergeNoProxy(v))
		default:
			out = append(out, entry)
		}
	}
	if !hasHTTPSProxy {
		out = append(out, "HTTPS_PROXY="+proxyURL)
	}
	if !hasHTTPSProxyLower {
		out = append(out, "https_proxy="+proxyURL)
	}
	if !hasSSLCertFile {
		out = append(out, "SSL_CERT_FILE="+caBundle)
	}
	if !hasNoProxy {
		out = append(out, "NO_PROXY="+mergeNoProxy(""))
	}
	return out
}

func mergeNoProxy(existing string) string {
	defaults := []string{"localhost", "127.0.0.1", "::1", "host.docker.internal"}
	var items []string
	seen := make(map[string]bool)
	for raw := range strings.SplitSeq(existing, ",") {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		key := strings.ToLower(item)
		if !seen[key] {
			seen[key] = true
			items = append(items, item)
		}
	}
	for _, d := range defaults {
		if !seen[d] {
			seen[d] = true
			items = append(items, d)
		}
	}
	return strings.Join(items, ",")
}
