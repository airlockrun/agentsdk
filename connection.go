package agentsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/airlockrun/agentsdk/wire"
)

// ConnectionHandle is a compile-time binding to a registered connection.
// Returned by RegisterConnection, used to make proxied HTTP requests.
type ConnectionHandle struct {
	slug  string
	agent *Agent
}

// MaxBufferedResponseBytes is the limit for successful RequestJSON responses.
const MaxBufferedResponseBytes = 20 << 20 // 20 MiB

// MaxConnectionErrorBodyBytes is the most response body data retained on a
// ConnectionHTTPError.
const MaxConnectionErrorBodyBytes = 4096

// Do sends a request through Airlock's credential-injecting proxy.
// Check StatusCode even when err is nil: upstream non-2xx responses,
// including redirects, are returned with their live bodies. The caller
// must close Body on every response. Request is nil to protect proxy credentials.
//
// Host authorization_required returns *AuthRequiredError. Other host or
// unidentified non-2xx responses return *ConnectionHTTPError.
//
//	resp, err := h.Do(ctx, agentsdk.RequestOpts{Path: "/export"})
//	if err != nil { return err }
//	defer resp.Body.Close()
//	if resp.StatusCode != http.StatusOK { return fmt.Errorf("export: HTTP %d", resp.StatusCode) }
//	_, err = io.Copy(dst, resp.Body)
//	return err
func (h *ConnectionHandle) Do(ctx context.Context, opts RequestOpts) (*http.Response, error) {
	if !h.agent.runtimeAvailable() {
		return nil, h.agent.runtimeUnavailable("ConnectionHandle.Do")
	}
	if opts.Path == "" {
		return nil, errors.New("agentsdk: RequestOpts.Path is required")
	}
	method := opts.Method
	if method == "" {
		method = "GET"
	}
	bodyBytes, err := encodeProxyBody(opts.Body)
	if err != nil {
		return nil, fmt.Errorf("agentsdk: encode proxy body: %w", err)
	}

	reqBody := wire.ProxyRequest{Method: method, Path: opts.Path, Body: string(bodyBytes), Headers: opts.Headers}
	b, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	c := h.agent.client
	req, err := c.newRequest(ctx, http.MethodPost, "/api/agent/proxy/"+h.slug, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := *c.http
	transport := &connectionTransport{next: client.Transport}
	if transport.next == nil {
		transport.next = http.DefaultTransport
	}
	client.Transport = transport
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agentsdk: proxy %s: %w", h.slug, err)
	}
	if transport.location != nil {
		resp.Header["Location"] = transport.location
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		source := ConnectionErrorSourceUnknown
		if values := resp.Header.Values(wire.ConnectionResponseSourceHeader); len(values) == 1 {
			source = connectionErrorSource(values[0])
		}
		if source != ConnectionErrorSourceUpstream {
			defer resp.Body.Close()
			return nil, h.responseError(resp, source)
		}
	}
	resp.Header.Del(wire.ConnectionResponseSourceHeader)
	resp.Request = nil
	return resp, nil
}

// connectionTransport is scoped to one proxy call. http.Client parses Location
// before CheckRedirect and includes malformed values in errors. Keep the header
// out of redirect processing so the authenticated POST cannot be replayed and
// signed URLs stay in the response. Client.Do still manages the body timeout.
type connectionTransport struct {
	next     http.RoundTripper
	location []string
}

func (t *connectionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err == nil && resp != nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		t.location = resp.Header.Values("Location")
		resp.Header.Del("Location")
	}
	return resp, err
}

func (h *ConnectionHandle) responseError(resp *http.Response, source ConnectionErrorSource) error {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxConnectionErrorBodyBytes+1))
	if readErr != nil {
		return fmt.Errorf("agentsdk: read connection error response: %w", readErr)
	}
	truncated := len(body) > MaxConnectionErrorBodyBytes
	if truncated {
		body = body[:MaxConnectionErrorBodyBytes]
	}
	var hostError wire.ConnectionErrorResponse
	if source == ConnectionErrorSourceHost {
		_ = json.Unmarshal(body, &hostError)
		if hostError.Code == wire.ConnectionErrorCodeAuthorizationRequired {
			return &AuthRequiredError{Slug: hostError.Slug, ConnName: hostError.ConnName, AuthURL: hostError.AuthURL}
		}
	}
	httpErr := &ConnectionHTTPError{
		Slug: h.slug, StatusCode: resp.StatusCode, Body: body,
		BodyTruncated: truncated, Source: source, Code: string(hostError.Code),
	}
	if hostError.Code == wire.ConnectionErrorCodeGatewayTimeout {
		httpErr.cause = context.DeadlineExceeded
	}
	return httpErr
}

func connectionErrorSource(value string) ConnectionErrorSource {
	switch value {
	case string(wire.ConnectionResponseSourceHost):
		return ConnectionErrorSourceHost
	case string(wire.ConnectionResponseSourceUpstream):
		return ConnectionErrorSourceUpstream
	default:
		return ConnectionErrorSourceUnknown
	}
}

// RequestJSON calls Do, checks for a 2xx status, and closes the body.
// It returns *ConnectionHTTPError for upstream non-2xx responses and
// propagates Do errors. Empty success bodies return the zero value of T;
// bodies over MaxBufferedResponseBytes (20 MiB) return ErrOutputTooLarge.
//
//	state, err := agentsdk.RequestJSON[PlaybackState](ctx, conn,
//	    agentsdk.RequestOpts{Path: "/v1/me/player"})
func RequestJSON[T any](ctx context.Context, h *ConnectionHandle, opts RequestOpts) (T, error) {
	var zero T
	resp, err := h.Do(ctx, opts)
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return zero, h.responseError(resp, ConnectionErrorSourceUpstream)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxBufferedResponseBytes+1))
	if err != nil {
		return zero, err
	}
	if len(raw) > MaxBufferedResponseBytes {
		return zero, ErrOutputTooLarge
	}
	if len(raw) == 0 {
		return zero, nil
	}
	var out T
	method := opts.Method
	if method == "" {
		method = "GET"
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return zero, fmt.Errorf("agentsdk: decode %s %s: %w", method, opts.Path, err)
	}
	return out, nil
}

func encodeProxyBody(body any) ([]byte, error) {
	switch v := body.(type) {
	case nil:
		return nil, nil
	case []byte:
		return v, nil
	case string:
		return []byte(v), nil
	case io.Reader:
		return io.ReadAll(v)
	default:
		return json.Marshal(v)
	}
}
