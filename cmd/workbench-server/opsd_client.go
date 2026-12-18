// D57 — HTTP client for the workbench-opsd control socket (contract §4.3).
// HTTP/1.1 over a Unix socket; the URL host is the placeholder "opsd".
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

const (
	opsdHealthTimeout = 3 * time.Second
	opsdPollWait      = 25 * time.Second
	opsdMaxBody       = 8 << 20
)

type opsdClient struct {
	sock string
	hc   *http.Client
}

func newOpsdClient(sock string) *opsdClient {
	return &opsdClient{
		sock: sock,
		hc: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
			DisableKeepAlives: true,
		}},
	}
}

// opsdError is a non-2xx answer from opsd (never contains secret values).
type opsdError struct {
	Status  int
	Code    string
	Message string
}

func (e *opsdError) Error() string {
	return fmt.Sprintf("opsd %d %s: %s", e.Status, e.Code, e.Message)
}

func (c *opsdClient) do(ctx context.Context, method, path, token string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://opsd"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set(hostexec.ExecTokenHeader, token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, opsdMaxBody))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var eb hostexec.ErrorBody
		_ = json.Unmarshal(raw, &eb)
		return &opsdError{Status: resp.StatusCode, Code: eb.Error.Code, Message: eb.Error.Message}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("opsd: malformed response: %w", err)
		}
	}
	return nil
}

func (c *opsdClient) health(ctx context.Context) (hostexec.HealthResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, opsdHealthTimeout)
	defer cancel()
	var h hostexec.HealthResponse
	err := c.do(ctx, http.MethodGet, "/v1/health", "", nil, &h)
	return h, err
}

func (c *opsdClient) create(ctx context.Context, r hostexec.CreateRequest) (hostexec.CreateResponse, error) {
	var out hostexec.CreateResponse
	err := c.do(ctx, http.MethodPost, "/v1/requests", "", r, &out)
	return out, err
}

func (c *opsdClient) status(ctx context.Context, id, token string, wait time.Duration) (hostexec.StatusResponse, error) {
	q := url.Values{}
	if wait > 0 {
		q.Set("wait", wait.String())
	}
	p := "/v1/requests/" + url.PathEscape(id)
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	var out hostexec.StatusResponse
	err := c.do(ctx, http.MethodGet, p, token, nil, &out)
	return out, err
}

func (c *opsdClient) execute(ctx context.Context, id, token string, secrets map[string]string) (hostexec.ExecuteResponse, error) {
	if secrets == nil {
		secrets = map[string]string{}
	}
	var out hostexec.ExecuteResponse
	err := c.do(ctx, http.MethodPost, "/v1/requests/"+url.PathEscape(id)+"/execute", token,
		hostexec.ExecuteRequest{SecretEnv: secrets}, &out)
	return out, err
}

func (c *opsdClient) cancel(ctx context.Context, id, token string) error {
	return c.do(ctx, http.MethodDelete, "/v1/requests/"+url.PathEscape(id), token, nil, nil)
}
