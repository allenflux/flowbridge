package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
)

var errBackendSubmitOutcomeUnknown = errors.New("backend submit outcome is unknown")

type BackendClient struct {
	baseURL string
	client  *http.Client
}

// HTTP/2 rejects or drops connection-specific headers. Use HTTP/1.1 for
// those requests and keep normal protocol negotiation for everything else.
type backendTransport struct {
	standard *http.Transport
	http1    *http.Transport
}

func newBackendTransport(standard *http.Transport) *backendTransport {
	http1 := standard.Clone()
	http1.Protocols = new(http.Protocols)
	http1.Protocols.SetHTTP1(true)
	// Clone can inherit "h2" in the TLS handshake's protocol list.
	if http1.TLSClientConfig != nil {
		http1.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	return &backendTransport{standard: standard, http1: http1}
}

func (t *backendTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "https" {
		for _, key := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Transfer-Encoding", "Upgrade", "Te"} {
			if _, present := req.Header[key]; present {
				return t.http1.RoundTrip(req)
			}
		}
	}
	return t.standard.RoundTrip(req)
}

func (t *backendTransport) CloseIdleConnections() {
	t.standard.CloseIdleConnections()
	t.http1.CloseIdleConnections()
}

type BackendHTTPError struct {
	Operation     string
	StatusCode    int
	APIKeyPresent bool
	Body          string
}

func (e *BackendHTTPError) Error() string {
	return fmt.Sprintf("%s returned HTTP %d apikey_present=%t: %s", e.Operation, e.StatusCode, e.APIKeyPresent, e.Body)
}

func NewBackendClient(cfg Config) *BackendClient {
	normalizeConfig(&cfg)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	connectionsPerHost := cfg.WorkerConcurrency + 2
	if connectionsPerHost < 4 {
		connectionsPerHost = 4
	}
	transport.MaxIdleConns = connectionsPerHost * 2
	transport.MaxIdleConnsPerHost = connectionsPerHost
	transport.MaxConnsPerHost = connectionsPerHost
	transport.ResponseHeaderTimeout = cfg.HTTPTimeout

	return &BackendClient{
		baseURL: cfg.BackendBaseURL,
		client: &http.Client{
			Timeout:   cfg.HTTPTimeout,
			Transport: newBackendTransport(transport),
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				// Custom authentication headers do not receive net/http's built-in
				// cross-origin credential protection. Keep them on this backend.
				if len(via) > 0 && (!strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme) || !strings.EqualFold(req.URL.Host, via[0].URL.Host)) {
					return errors.New("backend redirect to a different origin is not allowed")
				}
				return nil
			},
		},
	}
}

func (c *BackendClient) CloseIdleConnections() {
	c.client.CloseIdleConnections()
}

// Keep HTTP metadata separate from the raw JSON stored and shown as a step result.
type backendResponse struct {
	body    json.RawMessage
	headers http.Header
}

func encodeBackendForm(form map[string]string, contentType string) ([]byte, error) {
	mediaType, params, _ := mime.ParseMediaType(contentType)
	switch mediaType {
	case "application/json":
		return json.Marshal(form)
	case "multipart/form-data":
		var buf bytes.Buffer
		writer := multipart.NewWriter(&buf)
		if err := writer.SetBoundary(params["boundary"]); err != nil {
			return nil, err
		}
		for key, value := range form {
			if err := writer.WriteField(key, value); err != nil {
				return nil, err
			}
		}
		if err := writer.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	default:
		values := url.Values{}
		for key, value := range form {
			values.Set(key, value)
		}
		return []byte(values.Encode()), nil
	}
}

func (c *BackendClient) PostForm(ctx context.Context, path string, form map[string]string, apiKey string, headers http.Header) (backendResponse, map[string]any, error) {
	body, err := encodeBackendForm(form, headers.Get("Content-Type"))
	if err != nil {
		return backendResponse{}, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return backendResponse{}, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	applyBackendHeaders(req, apiKey, headers)
	return c.do(req, "backend "+path, apiKey)
}

func (c *BackendClient) GetTask(ctx context.Context, taskID string, apiKey string, headers http.Header) (backendResponse, map[string]any, error) {
	values := url.Values{}
	values.Set("task_id", taskID)
	if strings.TrimSpace(apiKey) != "" {
		values.Set("apikey", strings.TrimSpace(apiKey))
	}
	u := c.baseURL + "/api/public/task?" + values.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return backendResponse{}, nil, err
	}
	applyBackendHeaders(req, apiKey, headers)
	return c.do(req, "backend task query", apiKey)
}

func (c *BackendClient) do(req *http.Request, operation, apiKey string) (backendResponse, map[string]any, error) {
	submitting := req.Method == http.MethodPost
	resp, err := c.client.Do(req)
	if err != nil {
		if submitting {
			err = fmt.Errorf("%w: sending %s: %w", errBackendSubmitOutcomeUnknown, operation, err)
		}
		return backendResponse{}, nil, err
	}
	defer resp.Body.Close()
	raw, err := readBackendBody(resp)
	response := backendResponse{body: raw}
	if err != nil && (!submitting || resp.StatusCode < 400 || resp.StatusCode >= 500) {
		if submitting {
			err = fmt.Errorf("%w: reading %s HTTP %d response: %w", errBackendSubmitOutcomeUnknown, operation, resp.StatusCode, err)
		}
		return response, nil, err
	}
	if resp.StatusCode >= 400 {
		message := string(raw)
		if err != nil {
			message = fmt.Sprintf("%s (response read error: %v)", raw, err)
		}
		return response, nil, &BackendHTTPError{
			Operation:     operation,
			StatusCode:    resp.StatusCode,
			APIKeyPresent: strings.TrimSpace(apiKey) != "",
			Body:          message,
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		if submitting {
			err = fmt.Errorf("%w: %s returned invalid JSON: %w", errBackendSubmitOutcomeUnknown, operation, err)
		}
		return response, nil, err
	}
	response.headers = resp.Header
	return response, decoded, nil
}

func backendTaskID(resp map[string]any) string {
	for _, key := range []string{"task_id", "uuid"} {
		if value, ok := resp[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func backendStatus(resp map[string]any) int {
	status, _ := parseBackendStatus(resp)
	return status
}

func parseBackendStatus(resp map[string]any) (int, bool) {
	value, ok := resp["status"]
	if !ok {
		return 0, false
	}
	var status int
	switch typed := value.(type) {
	case float64:
		status = int(typed)
		if float64(status) != typed {
			return 0, false
		}
	case int:
		status = typed
	case string:
		switch strings.TrimSpace(typed) {
		case "-1":
			status = StatusFailed
		case "0":
			status = StatusPending
		case "1":
			status = StatusRunning
		case "2":
			status = StatusSuccess
		case "3":
			status = 3
		default:
			return 0, false
		}
	default:
		return 0, false
	}
	if status != StatusFailed && status != StatusPending && status != StatusRunning && status != StatusSuccess && status != 3 {
		return 0, false
	}
	return status, true
}
