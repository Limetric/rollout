package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// Partner Center is reached as a Microsoft Entra application, with the OAuth
// client-credentials grant. There is no refresh token: an access token lasts an
// hour and the client secret mints the next one, so the secret is the only
// thing to keep.

// microsoftLoginBaseURL is the Entra token service. It is a package var so
// tests can point token requests at a fake one.
var microsoftLoginBaseURL = "https://login.microsoftonline.com"

// --- the saved client secret ---

// microsoftSecret is what `rollout login microsoft` writes to the platform's
// token store slot. The secret lives there rather than in config.toml for the
// same reason refresh tokens do: the file is 0600, owned by rollout, and not
// one people copy between machines or commit.
type microsoftSecret struct {
	ClientSecret string `json:"client_secret"`
	// ClientID is the application the secret belongs to, so a config that later
	// names another application is reported as a mismatch.
	ClientID  string    `json:"client_id"`
	UpdatedAt time.Time `json:"updated_at"`
}

// readMicrosoftSecret returns the saved secret, or nil when none was saved.
func readMicrosoftSecret() (*microsoftSecret, error) {
	path, err := tokenStorePath(microsoftPlatformName)
	if err != nil {
		return nil, nil // no store location at all: environment only
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the saved client secret: %w", err)
	}
	var s microsoftSecret
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("corrupt secret store %q — delete the file and run `rollout login microsoft`", path)
	}
	if s.ClientSecret == "" {
		return nil, nil
	}
	return &s, nil
}

func writeMicrosoftSecret(s microsoftSecret) error {
	path, err := tokenStorePath(microsoftPlatformName)
	if err != nil {
		return err
	}
	dir, err := tokenStoreDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create secret store directory %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encode secret store: %w", err)
	}
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("write secret store %q: %w", path, err)
	}
	return nil
}

// --- access tokens ---

// microsoftTokenSource mints access tokens for the API of packaged apps and
// renews them as they expire.
func microsoftTokenSource(ctx context.Context, cfg *MicrosoftConfig) oauth2.TokenSource {
	// The submission API documents the v1 endpoint, which names its target with
	// `resource` rather than a scope. This stays the production address when
	// BaseURL is overridden: it is the API's identity, not where requests are
	// sent.
	return entraTokenSource(ctx, cfg, cfg.BaseURL, "/oauth2/token", url.Values{"resource": {defaultMicrosoftBaseURL}})
}

// microsoftExeTokenSource does the same for the API of MSI and EXE apps, which
// is another resource and documents the v2 endpoint.
func microsoftExeTokenSource(ctx context.Context, cfg *MicrosoftConfig) oauth2.TokenSource {
	return entraTokenSource(ctx, cfg, cfg.ExeBaseURL, "/oauth2/v2.0/token", url.Values{"scope": {defaultMicrosoftExeBaseURL + "/.default"}})
}

// entraTokenSource requests tokens for the API at baseURL, or makes one up when
// that is local.
func entraTokenSource(ctx context.Context, cfg *MicrosoftConfig, baseURL, path string, params url.Values) oauth2.TokenSource {
	if isLoopbackURL(baseURL) {
		return oauth2.StaticTokenSource(&oauth2.Token{
			AccessToken: "test-access-token",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
		})
	}
	conf := &clientcredentials.Config{
		ClientID:       cfg.ClientID,
		ClientSecret:   cfg.clientSecret,
		TokenURL:       microsoftLoginBaseURL + "/" + url.PathEscape(cfg.TenantID) + path,
		AuthStyle:      oauth2.AuthStyleInParams,
		EndpointParams: params,
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{
		Timeout: 60 * time.Second,
		// The request body carries the client secret, and a 307 would replay it
		// to wherever the response points.
		CheckRedirect: refuseRedirect,
	})
	return &microsoftTokens{src: conf.TokenSource(ctx), secret: cfg.clientSecret}
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// microsoftTokens explains token failures on their way out.
type microsoftTokens struct {
	src    oauth2.TokenSource
	secret string
}

func (m *microsoftTokens) Token() (*oauth2.Token, error) {
	tok, err := m.src.Token()
	if err == nil {
		return tok, nil
	}
	var rejected *oauth2.RetrieveError
	if !errors.As(err, &rejected) {
		return nil, fmt.Errorf("get a Microsoft Entra access token: %w", err)
	}
	return nil, &microsoftAuthError{cause: rejected, text: describeEntraRejection(rejected, m.secret)}
}

// microsoftAuthError is a refusal by the token service. Its text is composed
// here rather than taken from oauth2, which prints the raw response body when
// it cannot parse one. The cause stays reachable so doctor can still classify
// the failure.
type microsoftAuthError struct {
	cause *oauth2.RetrieveError
	text  string
}

func (e *microsoftAuthError) Error() string { return e.text }
func (e *microsoftAuthError) Unwrap() error { return e.cause }

var entraCodePattern = regexp.MustCompile(`AADSTS\d+`)

// entraFixes maps the sign-in failures a misconfigured application runs into
// to what has to change. The codes are stable; the messages around them are
// not.
var entraFixes = map[string]string{
	"AADSTS7000215": "the client secret is wrong — use the key's value, not its ID, and run `rollout login microsoft` to replace it",
	"AADSTS7000222": "the client secret has expired — create a new key for the application and run `rollout login microsoft`",
	"AADSTS700016":  "this tenant has no application with that client ID — check that both IDs come from the same application in Partner Center → Account settings → Users",
	"AADSTS7000112": "the application is disabled in Microsoft Entra ID — ask a directory administrator to enable it",
	"AADSTS90002":   "the tenant does not exist — check the tenant ID in Partner Center → Account settings → Users → your Entra application",
	"AADSTS900023":  "the tenant ID is not valid — check it in Partner Center → Account settings → Users → your Entra application",
}

func describeEntraRejection(err *oauth2.RetrieveError, secret string) string {
	status := 0
	if err.Response != nil {
		status = err.Response.StatusCode
	}
	if status == http.StatusTooManyRequests || status >= 500 {
		return fmt.Sprintf("Microsoft Entra could not issue a token right now (HTTP %d) — try again shortly", status)
	}
	if err.ErrorCode == "" {
		return fmt.Sprintf("Microsoft Entra refused the sign-in (HTTP %d) without giving a reason — check for a proxy between rollout and %s", status, microsoftLoginBaseURL)
	}
	code := entraCodePattern.FindString(err.ErrorDescription)
	if fix, ok := entraFixes[code]; ok {
		return fmt.Sprintf("Microsoft Entra refused the sign-in (%s, %s): %s", err.ErrorCode, code, fix)
	}
	// The first line is the explanation; trace and correlation IDs follow.
	detail, _, _ := strings.Cut(err.ErrorDescription, "\n")
	detail = strings.TrimSpace(detail)
	if secret != "" {
		detail = strings.ReplaceAll(detail, secret, "[redacted]")
	}
	if detail == "" {
		detail = "check the tenant ID, client ID and client secret, or run `rollout login microsoft`"
	}
	return fmt.Sprintf("Microsoft Entra refused the sign-in (%s): %s", err.ErrorCode, detail)
}
