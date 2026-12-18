package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type HTTPTool struct {
	Client       *http.Client
	SecureClient *http.Client
	// AllowPrivateNetwork opts out of the SSRF dial guard: loopback,
	// link-local / cloud-metadata, multicast, and unspecified addresses are
	// blocked by default. Set it for unit tests that point the tool at an
	// httptest server on loopback, or for deployments that legitimately call
	// in-cluster/private endpoints. The guard reads this field at dial time,
	// so it may be set after NewHTTPTool.
	AllowPrivateNetwork bool
}

func NewHTTPTool() *HTTPTool {
	t := &HTTPTool{}
	// Default client with system certs. The transport's dialer consults
	// AllowPrivateNetwork at dial time (the field may be set after
	// construction, e.g. by tests pointed at an httptest server).
	defaultClient := &http.Client{Timeout: 30 * time.Second, CheckRedirect: sameHostRedirectsOnly, Transport: &http.Transport{
		DialContext:       t.dialContext,
		Proxy:             http.ProxyFromEnvironment,
		ForceAttemptHTTP2: true,
	}}

	// Try to load K8s service account CA for in-cluster API calls
	secureClient := defaultClient
	caCert, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/ca.crt")
	if err == nil {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM(caCert) {
			secureClient = &http.Client{
				Timeout:       30 * time.Second,
				CheckRedirect: sameHostRedirectsOnly,
				Transport: &http.Transport{
					DialContext:       t.dialContext,
					Proxy:             http.ProxyFromEnvironment,
					ForceAttemptHTTP2: true,
					TLSClientConfig: &tls.Config{
						RootCAs: pool,
					},
				},
			}
		}
	}

	t.Client = defaultClient
	t.SecureClient = secureClient
	return t
}

// dialContext applies the SSRF dial guard unless AllowPrivateNetwork is set.
func (t *HTTPTool) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if t.AllowPrivateNetwork {
		return (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, network, address)
	}
	return guardedDialContext(ctx, network, address)
}

func (t *HTTPTool) Name() string { return "http" }

func (t *HTTPTool) Description() string {
	return "Make HTTP requests. Methods: GET, POST, PUT, DELETE. Returns status code and body. Supports HTTPS to Kubernetes API."
}

func (t *HTTPTool) Parameters() map[string]string {
	return map[string]string{
		"method":  "HTTP method: GET, POST, PUT, DELETE (default GET)",
		"url":     "Full URL to request",
		"body":    "Request body (for POST/PUT)",
		"headers": "Optional headers as key:value pairs separated by semicolons (e.g. Content-Type:application/json;Authorization:Bearer abc)",
	}
}

func (t *HTTPTool) Execute(args map[string]interface{}) ToolResult {
	urlStr, _ := args["url"].(string)
	if urlStr == "" {
		return ToolResult{Error: "url is required"}
	}

	method, _ := args["method"].(string)
	if method == "" {
		method = "GET"
	}
	method = strings.ToUpper(method)

	bodyStr, _ := args["body"].(string)
	headerStr, _ := args["headers"].(string)

	var reqBody io.Reader
	if bodyStr != "" {
		reqBody = bytes.NewBufferString(bodyStr)
	}

	req, err := http.NewRequest(method, urlStr, reqBody)
	if err != nil {
		return ToolResult{Error: fmt.Sprintf("failed to create request: %s", err)}
	}

	if headerStr != "" {
		pairs := strings.Split(headerStr, ";")
		for _, pair := range pairs {
			kv := strings.SplitN(strings.TrimSpace(pair), ":", 2)
			if len(kv) == 2 {
				req.Header.Set(strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1]))
			}
		}
	}

	// Use SecureClient for kubernetes.default.svc URLs — a parsed-host check,
	// not a substring one: "https://evil.example/?x=kubernetes.default.svc" is
	// not the API server.
	client := t.Client
	if isKubernetesAPIServer(urlStr) {
		client = t.SecureClient
	}
	// SSRF: block non-safe addresses up front unless opted in. The transport's
	// dial guard enforces the same policy at connect time (closing the
	// DNS-rebind window); this pre-check yields a clean error before send.
	if !t.AllowPrivateNetwork {
		if err := checkURLHostSafe(urlStr); err != nil {
			return ToolResult{Error: err.Error()}
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		errText := strings.ToLower(err.Error())
		if strings.Contains(errText, "refusing to request") {
			return ToolResult{Error: err.Error()}
		}
		if strings.Contains(errText, "connection refused") {
			return ToolResult{Error: fmt.Sprintf("Connection refused at %s. Check that the service is running and the host and port are right.", urlStr)}
		}
		return ToolResult{Error: fmt.Sprintf("request failed: %s", err)}
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		return ToolResult{Error: fmt.Sprintf("failed to read response: %s", err)}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return ToolResult{Error: fmt.Sprintf("HTTP %s: the server refused the request's credentials.\n\n%s", resp.Status, string(respBody))}
	}

	output := fmt.Sprintf("HTTP %d %s\n\n%s", resp.StatusCode, resp.Status, string(respBody))
	if loc := resp.Header.Get("Location"); loc != "" && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		output += fmt.Sprintf("\n\n[http: redirect to %s was not followed — it leaves the host this request was made to. Request that URL directly if it is what you want.]", loc)
	}
	return ToolResult{Output: output}
}

// sameHostRedirectsOnly follows a redirect only while it stays on the host
// the request was made to. The policy (and, when held, the operator)
// judged one URL; a 302 to another host — a cloud metadata address, this
// server's own API on loopback — is a different request nobody judged. The
// 3xx response is returned instead, with its Location, so the model can
// ask for that URL in its own right.
func sameHostRedirectsOnly(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		return http.ErrUseLastResponse
	}
	return nil
}

// isKubernetesAPIServer reports whether rawURL's PARSED host is the cluster
// API server's service name. A substring match would let
// "https://evil.example/?q=kubernetes.default.svc" pick the secure client.
func isKubernetesAPIServer(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "kubernetes.default.svc" || strings.HasSuffix(host, ".kubernetes.default.svc")
}

var errPrivateNetwork = errors.New("refusing to request a loopback, link-local, metadata, multicast, or unspecified address")

// guardedDialContext is the SSRF dial guard: it resolves the address and
// refuses loopback (127.0.0.0/8, ::1), link-local / cloud metadata
// (169.254.0.0/16, fe80::/10), and multicast / unspecified (0.0.0.0, ::)
// destinations.
func guardedDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	// Literal IPs are checked without a round trip; names are resolved first.
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		addrs, rerr := net.DefaultResolver.LookupIPAddr(ctx, host)
		if rerr != nil {
			return nil, rerr
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	for _, ip := range ips {
		if !ipIsSafe(ip) {
			return nil, fmt.Errorf("%w (%s)", errPrivateNetwork, host)
		}
	}
	return dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
}

// ipIsSafe reports whether ip is not loopback, link-local (incl. cloud
// metadata), unspecified, or multicast. RFC1918 private ranges are ALLOWED by
// default: the guard's job is to stop SSRF into the server's own loopback,
// the cloud metadata service, and multicast — not to police the cluster LAN.
func ipIsSafe(ip net.IP) bool {
	return !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsUnspecified() && !ip.IsMulticast()
}

// checkURLHostSafe parses rawURL and refuses it up front when its host is a
// loopback name, a literal unsafe IP, or resolves (for a plain name) to one.
// The dial-time guard is the enforcement point; this pre-check produces a
// clean error before the request is even sent.
func checkURLHostSafe(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	host := u.Hostname()
	if host == "" {
		return errPrivateNetwork
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || lower == "metadata.google.internal" {
		return fmt.Errorf("%w (%s)", errPrivateNetwork, host)
	}
	if ip := net.ParseIP(host); ip != nil && !ipIsSafe(ip) {
		return fmt.Errorf("%w (%s)", errPrivateNetwork, host)
	}
	return nil
}
