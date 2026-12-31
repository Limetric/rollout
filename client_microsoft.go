package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// microsoftAPIPath is the prefix every submission API call sits under.
const microsoftAPIPath = "v1.0/my"

// MicrosoftClient talks to the Microsoft Store submission API. It is safe for
// concurrent use.
type MicrosoftClient struct {
	cfg    *MicrosoftConfig
	http   *http.Client
	tokens oauth2.TokenSource
	// upload sends files to the signed storage address a submission names. It
	// carries no Partner Center token.
	upload *http.Client
	// exe talks to the API for MSI and EXE apps, which takes other tokens.
	exe *http.Client
}

// newMicrosoftClient builds a client from the resolved configuration.
func newMicrosoftClient(ctx context.Context) (*MicrosoftClient, error) {
	cfg, err := loadMicrosoftConfig(configPath)
	if err != nil {
		return nil, err
	}
	return newMicrosoftClientFor(ctx, cfg)
}

// newMicrosoftClientFor builds a client from an already-loaded config.
func newMicrosoftClientFor(ctx context.Context, cfg *MicrosoftConfig) (*MicrosoftClient, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	signed := func(tokens oauth2.TokenSource) *http.Client {
		return &http.Client{
			Transport: &oauth2.Transport{Source: tokens},
			Timeout:   60 * time.Second,
			// The transport signs every request it sends, so a followed
			// redirect would hand the token to another host.
			CheckRedirect: refuseRedirect,
		}
	}
	tokens := microsoftTokenSource(ctx, cfg)
	return &MicrosoftClient{
		cfg:    cfg,
		tokens: tokens,
		http:   signed(tokens),
		exe:    signed(microsoftExeTokenSource(ctx, cfg)),
		upload: &http.Client{Timeout: 10 * time.Minute, CheckRedirect: refuseRedirect},
	}, nil
}

// do issues one JSON request and decodes the response into out, which may be
// nil. path is relative to the API root. Only GETs are retried: a write whose
// response was lost may have taken effect.
func (c *MicrosoftClient) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	call := microsoftCall{
		client: c.http, method: method, parseError: parseMicrosoftAPIError,
		url: c.cfg.BaseURL + "/" + microsoftAPIPath + "/" + path,
	}
	if len(query) > 0 {
		call.url += "?" + query.Encode()
	}
	data, err := call.send(ctx, body)
	if err != nil {
		return err
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode %s response: %w", call.url, err)
		}
	}
	return nil
}

// microsoftCall is one request to either Microsoft Store API. They share
// retries and transport failures, and differ in headers and error bodies.
type microsoftCall struct {
	client      *http.Client
	method, url string
	headers     map[string]string
	parseError  func(resp *http.Response, body []byte) error
	// checkBody, when set, looks for a refusal in a 2xx response.
	checkBody func(resp *http.Response, body []byte) error
}

// send issues the request, retrying reads only, and returns the response body.
func (m microsoftCall) send(ctx context.Context, body any) ([]byte, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
	}
	policy := policyFor(m.method)
	for attempt := 1; ; attempt++ {
		data, retryAfter, err := m.attempt(ctx, payload)
		if err == nil {
			return data, nil
		}
		var apiErr *microsoftAPIError
		if !errors.As(err, &apiErr) || attempt >= retryMaxAttempts || !policy.retryable(apiErr.Status) {
			return nil, err
		}
		select {
		case <-time.After(backoffDelay(attempt, retryAfter)):
		case <-ctx.Done():
			return nil, err
		}
	}
}

// attempt sends one request and returns its body, or the Retry-After header
// along with the error.
func (m microsoftCall) attempt(ctx context.Context, payload []byte) (data []byte, retryAfter string, err error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, m.method, m.url, reader)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "rollout/"+versionString())
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range m.headers {
		req.Header.Set(name, value)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		// A token failure surfaces here, wrapped in the request it blocked.
		// The request is beside the point then: nothing was sent to it.
		var authErr *microsoftAuthError
		if errors.As(err, &authErr) {
			return nil, "", authErr
		}
		return nil, "", fmt.Errorf("call %s %s: %w", m.method, m.url, err)
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read %s response: %w", m.url, err)
	}
	if resp.StatusCode >= 300 {
		return nil, resp.Header.Get("Retry-After"), m.parseError(resp, data)
	}
	if m.checkBody != nil {
		if err := m.checkBody(resp, data); err != nil {
			return nil, "", err
		}
	}
	return data, "", nil
}

// microsoftAPIError is a non-2xx response from Partner Center.
type microsoftAPIError struct {
	Status  int
	Code    string
	Message string
	// CorrelationID is what Microsoft support asks for.
	CorrelationID string
	// exe marks an error from the API for MSI and EXE apps. It can refuse a
	// request in the body of a 200 response.
	exe bool
}

func (e *microsoftAPIError) Error() string {
	code := e.Code
	if code == "" {
		code = http.StatusText(e.Status)
	}
	msg := fmt.Sprintf("Partner Center %d (%s): %s", e.Status, code, e.Message)
	if e.Status < 300 {
		msg = fmt.Sprintf("Partner Center refused this (%s): %s", code, e.Message)
	}
	if hint := e.hint(); hint != "" {
		msg += " — " + hint
	}
	if e.CorrelationID != "" {
		msg += " [correlation ID " + e.CorrelationID + "]"
	}
	return msg
}

// hint names the fix for the failures setup actually produces. A request only
// gets here with a token Entra issued, so neither 401 nor 403 is about the
// client secret.
func (e *microsoftAPIError) hint() string {
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		if e.exe {
			return "check that the seller ID belongs to this Partner Center account, and that the application has the Manager role under Account settings → Users → Microsoft Entra applications"
		}
	}
	switch e.Status {
	case http.StatusUnauthorized:
		return "Entra accepted the credentials but Partner Center did not recognize the application; add it to the account in Partner Center → Account settings → Users → Microsoft Entra applications, and check that the tenant is the one associated with that account"
	case http.StatusForbidden:
		return "the application is missing permission; give it the Manager role in Partner Center → Account settings → Users → Microsoft Entra applications"
	case http.StatusConflict:
		if e.exe {
			return ""
		}
		return "Partner Center refused this in the app's current state; apps using mandatory updates or Store-managed consumables are not supported by the API at all"
	case http.StatusTooManyRequests:
		return "Partner Center is rate-limiting this application; retry shortly"
	default:
		return ""
	}
}

// isClientError and isThrottled are what doctor classifies a failure by.
func (e *microsoftAPIError) isClientError() bool {
	return e.Status >= 400 && e.Status < 500 || e.exe && e.Status < 300
}

func (e *microsoftAPIError) isThrottled() bool { return e.Status == http.StatusTooManyRequests }

// parseMicrosoftAPIError reads the API's error body. Its shape is not
// documented, so both the flat and the nested form are accepted and anything
// else is quoted, shortened: gateways answer in HTML.
func parseMicrosoftAPIError(resp *http.Response, body []byte) error {
	type detail struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	var envelope struct {
		detail
		Error detail `json:"error"`
	}
	out := &microsoftAPIError{Status: resp.StatusCode, CorrelationID: resp.Header.Get("MS-CorrelationId")}
	if json.Unmarshal(body, &envelope) == nil {
		out.Code, out.Message = envelope.Code, envelope.Message
		if out.Message == "" {
			out.Code, out.Message = envelope.Error.Code, envelope.Error.Message
		}
	}
	if out.Message == "" {
		out.Message = strings.Join(strings.Fields(string(body)), " ")
		if runes := []rune(out.Message); len(runes) > 300 {
			out.Message = string(runes[:300]) + "…"
		}
	}
	if out.Message == "" {
		out.Message = "no details given"
	}
	return out
}

func isMicrosoftNotFound(err error) bool {
	var apiErr *microsoftAPIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}
