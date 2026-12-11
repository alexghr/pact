package oauth

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const maxTokenBodyBytes = 64 << 10

// ProxyOptions describe the only HTTPS request the proxy may replace.
type ProxyOptions struct {
	Host  string
	Path  string
	Match func(contentType string, body []byte) bool
	Renew func(context.Context) (TokenResponse, error)
}

// Proxy terminates TLS for one token host and intercepts only matching token
// exchange requests. All other hosts use CONNECT tunnels with end-to-end TLS.
type Proxy struct {
	options         ProxyOptions
	upstreamBaseURL string
	addr            string
	caDir           string
	caBundlePath    string
	leafCert        tls.Certificate
	listener        net.Listener
	upstreamClient  *http.Client

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	mu        sync.Mutex
	conns     map[net.Conn]struct{}
	closeOnce sync.Once
}

func NewProxy(opts ProxyOptions, env []string) (*Proxy, error) {
	return newProxy(opts, env, "", nil)
}

func newProxy(opts ProxyOptions, env []string, upstreamBaseURL string, sysBundle []byte) (*Proxy, error) {
	if opts.Host == "" || opts.Path == "" || opts.Match == nil || opts.Renew == nil {
		return nil, errors.New("OAuth proxy requires a token endpoint and refresh handlers")
	}
	if upstreamBaseURL == "" {
		upstreamBaseURL = "https://" + opts.Host
	}

	if len(sysBundle) == 0 {
		var err error
		sysBundle, err = readSystemCABundle(env)
		if err != nil {
			return nil, err
		}
	}

	caPEM, leafCert, err := generateEphemeralCerts(opts.Host)
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral OAuth proxy certs: %w", err)
	}

	caDir, err := os.MkdirTemp("", "pact-oauth-ca-*")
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
	upstreamClient := NewHTTPClient(HTTPClientOptions{
		RootCAs:      pool,
		DisableProxy: true,
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(caDir)
		return nil, fmt.Errorf("listen on OAuth proxy: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &Proxy{
		options:         opts,
		upstreamBaseURL: strings.TrimRight(upstreamBaseURL, "/"),
		addr:            listener.Addr().String(),
		caDir:           caDir,
		caBundlePath:    caBundlePath,
		leafCert:        leafCert,
		listener:        listener,
		upstreamClient:  upstreamClient,
		ctx:             ctx,
		cancel:          cancel,
		conns:           make(map[net.Conn]struct{}),
	}

	p.wg.Go(p.acceptLoop)
	return p, nil
}

func (p *Proxy) Close() {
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

func (p *Proxy) acceptLoop() {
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

func (p *Proxy) trackConn(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *Proxy) untrackConn(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

func (p *Proxy) serveConn(conn net.Conn) {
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

func (p *Proxy) isTokenTarget(hostport string) bool {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return strings.EqualFold(host, p.options.Host) && port == "443"
}

func (p *Proxy) tunnelTCP(clientConn net.Conn, clientReader *bufio.Reader, target string) {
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

func (p *Proxy) serveTokenMITM(clientConn net.Conn, clientReader *bufio.Reader) {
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

func (p *Proxy) handleTokenRequest(w io.Writer, req *http.Request) bool {
	if req.Method != http.MethodPost || req.URL.RequestURI() != p.options.Path {
		return p.forwardUpstream(w, req, req.Body)
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxTokenBodyBytes+1))
	if err != nil {
		return false
	}
	if len(body) > maxTokenBodyBytes {
		return p.forwardUpstream(w, req, io.MultiReader(bytes.NewReader(body), req.Body))
	}
	if !p.options.Match(req.Header.Get("Content-Type"), body) {
		return p.forwardUpstream(w, req, bytes.NewReader(body))
	}
	return p.writeHostRenewal(w, req.Close)
}

func (p *Proxy) writeHostRenewal(w io.Writer, closeConn bool) bool {
	status := http.StatusOK
	var payload []byte
	tok, err := p.options.Renew(p.ctx)
	if err != nil || tok.AccessToken == "" || tok.ExpiresIn <= 0 {
		status = http.StatusServiceUnavailable
		payload, _ = json.Marshal(ErrorResponse{Error: "temporarily_unavailable", Description: "host OAuth refresh unavailable"})
	} else {
		payload, _ = json.Marshal(tok)
	}
	resp := &http.Response{
		StatusCode: status, ProtoMajor: 1, ProtoMinor: 1, Close: closeConn,
		Header: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}},
		Body:   io.NopCloser(bytes.NewReader(payload)), ContentLength: int64(len(payload)),
	}
	return resp.Write(w) == nil && !closeConn
}

func (p *Proxy) forwardUpstream(w io.Writer, req *http.Request, body io.Reader) bool {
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

// Env configures the child to use the loopback proxy and trust its temporary CA.
func (p *Proxy) Env(base []string, trustNode bool) []string {
	env := proxyChildEnv(base, p.addr, p.caBundlePath)
	if trustNode {
		env = append(env, "NODE_EXTRA_CA_CERTS="+p.caBundlePath)
	}
	return env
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
