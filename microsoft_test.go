package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

const (
	testTenantID = "11111111-2222-3333-4444-555555555555"
	testClientID = "66666666-7777-8888-9999-000000000000"
	testSecret   = "sup3r~secret.value"
)

// fakeStore stands in for Entra and Partner Center at once. Requests to the
// production API host are sent here, so tests run with a real credential
// instead of the static test-mode token.
type fakeStore struct {
	*httptest.Server
	// expiresIn is the lifetime of issued tokens. v1 sends it as a string.
	expiresIn atomic.Value
	minted    atomic.Int64
	// entra and api override the default answers when set.
	entra, api http.HandlerFunc
	// exe answers the API for MSI and EXE apps.
	exe   http.HandlerFunc
	forms []url.Values
}

func newFakeStore(t *testing.T) *fakeStore {
	t.Helper()
	f := &fakeStore{}
	f.expiresIn.Store("3599")
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, microsoftExePath) {
			if f.exe == nil {
				t.Errorf("unexpected call to the MSI/EXE API: %s %s", r.Method, r.URL.Path)
				return
			}
			f.exe(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/"+microsoftAPIPath+"/") {
			_ = r.ParseForm()
			f.forms = append(f.forms, r.PostForm)
			if f.entra != nil {
				f.entra(w, r)
				return
			}
			if r.URL.Path == "/"+testTenantID+"/oauth2/v2.0/token" {
				writeJSON(w, http.StatusOK, `{"token_type":"Bearer","expires_in":3599,"access_token":"exe-token"}`)
				return
			}
			if r.URL.Path != "/"+testTenantID+"/oauth2/token" {
				t.Errorf("token request went to %s", r.URL.Path)
			}
			writeJSON(w, http.StatusOK, fmt.Sprintf(`{"token_type":"Bearer","expires_in":%q,"access_token":"token-%d"}`, f.expiresIn.Load(), f.minted.Add(1)))
			return
		}
		if f.api != nil {
			f.api(w, r)
			return
		}
		writeJSON(w, http.StatusOK, `{"value":[{"id":"9NBLGGH4R315","primaryName":"Contoso"}],"totalCount":1}`)
	}))
	t.Cleanup(f.Close)

	original := microsoftLoginBaseURL
	microsoftLoginBaseURL = f.URL
	t.Cleanup(func() { microsoftLoginBaseURL = original })
	return f
}

// setMicrosoftEnv configures a complete credential through the environment and
// points the config at an empty file.
func setMicrosoftEnv(t *testing.T) {
	t.Helper()
	clearPlayEnv(t)
	t.Setenv(microsoftTenantEnv, testTenantID)
	t.Setenv(microsoftClientEnv, testClientID)
	t.Setenv(microsoftSecretEnv, testSecret)
	useConfig(t, writeConfig(t, ""))
}

func useConfig(t *testing.T, path string) {
	t.Helper()
	original := configPath
	configPath = path
	t.Cleanup(func() { configPath = original })
}

// client builds a client with real credentials whose API traffic reaches the
// fake.
func (f *fakeStore) client(t *testing.T, cfg *MicrosoftConfig) *MicrosoftClient {
	t.Helper()
	c, err := newMicrosoftClientFor(t.Context(), cfg)
	if err != nil {
		t.Fatalf("newMicrosoftClientFor: %v", err)
	}
	// Only the API address changes, and only after the token source was built
	// for the production one.
	cfg.BaseURL, cfg.ExeBaseURL = f.URL, f.URL
	return c
}

func mustLoadMicrosoft(t *testing.T) *MicrosoftConfig {
	t.Helper()
	cfg, err := loadMicrosoftConfig(configPath)
	if err != nil {
		t.Fatalf("loadMicrosoftConfig: %v", err)
	}
	return cfg
}

// --- configuration ---

func TestMicrosoftValidateNamesTheProblem(t *testing.T) {
	tests := []struct {
		name                   string
		toml                   string
		tenant, client, secret string
		want                   string // empty means valid
	}{
		{name: "complete", tenant: testTenantID, client: testClientID, secret: testSecret},
		{name: "tenant domain", tenant: "contoso.onmicrosoft.com", client: testClientID, secret: testSecret},
		{name: "ids from the file", toml: "[microsoft]\ntenant_id = \"" + testTenantID + "\"\nclient_id = \"" + testClientID + "\"\n", secret: testSecret},
		{name: "nothing", want: "no Microsoft Store credentials"},
		{name: "no tenant", client: testClientID, secret: testSecret, want: "no tenant ID"},
		{name: "no client", tenant: testTenantID, secret: testSecret, want: "no client ID"},
		{name: "no secret", tenant: testTenantID, client: testClientID, want: "no client secret"},
		// `common` signs in users, never an application, and a path would
		// change which endpoint the secret is posted to.
		{name: "multi-tenant alias", tenant: "common", client: testClientID, secret: testSecret, want: "tenant ID is neither"},
		{name: "path in tenant", tenant: "evil.com/x", client: testClientID, secret: testSecret, want: "tenant ID is neither"},
		{name: "client is not a GUID", tenant: testTenantID, client: "my-app", secret: testSecret, want: "client ID is not a GUID"},
		{name: "remote plain HTTP", toml: "[microsoft]\napi_base_url = \"http://proxy.example.com\"\n", tenant: testTenantID, client: testClientID, secret: testSecret, want: "must start with https://"},
		{name: "remote HTTPS", toml: "[microsoft]\napi_base_url = \"https://proxy.example.com\"\n", tenant: testTenantID, client: testClientID, secret: testSecret},
		{name: "secret in TOML", toml: "[microsoft]\nclient_secret = \"" + testSecret + "\"\n", tenant: testTenantID, client: testClientID, secret: testSecret, want: "delete it there"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearPlayEnv(t)
			t.Setenv(microsoftTenantEnv, tc.tenant)
			t.Setenv(microsoftClientEnv, tc.client)
			t.Setenv(microsoftSecretEnv, tc.secret)
			useConfig(t, writeConfig(t, tc.toml))
			err := mustLoadMicrosoft(t).validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate = %v, want it to contain %q", err, tc.want)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Errorf("error leaks the secret: %v", err)
			}
		})
	}
}

func TestMicrosoftSavedSecret(t *testing.T) {
	clearPlayEnv(t)
	t.Setenv(microsoftTenantEnv, testTenantID)
	t.Setenv(microsoftClientEnv, strings.ToUpper(testClientID))
	useConfig(t, writeConfig(t, ""))
	if err := writeMicrosoftSecret(microsoftSecret{ClientSecret: testSecret, ClientID: testClientID, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	cfg := mustLoadMicrosoft(t)
	if err := cfg.validate(); err != nil || cfg.clientSecret != testSecret {
		t.Fatalf("saved secret was not used: %v", err)
	}

	t.Run("the environment wins", func(t *testing.T) {
		t.Setenv(microsoftSecretEnv, "from-env")
		if got := mustLoadMicrosoft(t).clientSecret; got != "from-env" {
			t.Errorf("clientSecret = %q", got)
		}
	})
	t.Run("another application's secret is not sent", func(t *testing.T) {
		t.Setenv(microsoftClientEnv, testTenantID)
		cfg := mustLoadMicrosoft(t)
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "belongs to application "+testClientID) {
			t.Errorf("validate = %v", err)
		}
		if cfg.clientSecret != "" {
			t.Error("the mismatched secret was still resolved")
		}
	})
	t.Run("a corrupt store is reported", func(t *testing.T) {
		path, _ := tokenStorePath(microsoftPlatformName)
		if err := os.WriteFile(path, []byte(testSecret), 0o600); err != nil {
			t.Fatal(err)
		}
		err := mustLoadMicrosoft(t).validate()
		if err == nil || !strings.Contains(err.Error(), "corrupt") || strings.Contains(err.Error(), testSecret) {
			t.Errorf("validate = %v", err)
		}
	})
}

func TestMicrosoftConfigured(t *testing.T) {
	clearPlayEnv(t)
	useConfig(t, writeConfig(t, "[play]\npackage_name = \"com.example.app\"\n"))
	if microsoftConfigured() {
		t.Error("a Play-only setup must not count as a Microsoft one")
	}
	// Every --config profile shares the store, so this key may be another's.
	if err := writeMicrosoftSecret(microsoftSecret{ClientSecret: testSecret, ClientID: testClientID}); err != nil {
		t.Fatal(err)
	}
	if microsoftConfigured() {
		t.Error("a saved key alone must not count as a Microsoft setup")
	}
	t.Setenv(microsoftTenantEnv, testTenantID)
	if !microsoftConfigured() {
		t.Error("a half-finished setup is what doctor has to report on")
	}
}

// TestMicrosoftSecretNeverDisplayed covers every place the credential is
// described to a human, including an ID field holding the secret by mistake.
func TestMicrosoftSecretNeverDisplayed(t *testing.T) {
	for _, env := range []string{microsoftSecretEnv, microsoftClientEnv, microsoftTenantEnv} {
		t.Run(env, func(t *testing.T) {
			setMicrosoftEnv(t)
			t.Setenv(env, testSecret)
			var out bytes.Buffer
			if err := microsoftShowConfig(&out); err != nil {
				t.Fatal(err)
			}
			_, err := microsoftDoctor(t.Context(), &out, true)
			fmt.Fprint(&out, err)
			// Not even the tail: redactSecret's four characters are fine for
			// telling Play clients apart, and unnecessary here.
			for _, leak := range []string{testSecret, testSecret[len(testSecret)-4:]} {
				if strings.Contains(out.String(), leak) {
					t.Errorf("output leaks %q:\n%s", leak, out.String())
				}
			}
		})
	}
}

// --- tokens and requests ---

func TestMicrosoftTokenRequest(t *testing.T) {
	setMicrosoftEnv(t)
	store := newFakeStore(t)
	var auth []string
	store.api = func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		writeJSON(w, http.StatusOK, `{"value":[]}`)
	}
	client := store.client(t, mustLoadMicrosoft(t))
	for range 2 {
		if _, err := client.listApplications(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.forms) != 1 {
		t.Fatalf("token requests = %d, want the token to be reused", len(store.forms))
	}
	want := url.Values{
		"grant_type": {"client_credentials"}, "client_id": {testClientID},
		"client_secret": {testSecret}, "resource": {"https://manage.devcenter.microsoft.com"},
	}
	if got := store.forms[0].Encode(); got != want.Encode() {
		t.Errorf("token form = %s", got)
	}
	if auth[0] != "Bearer token-1" || auth[1] != "Bearer token-1" {
		t.Errorf("authorization = %v", auth)
	}
}

func TestMicrosoftTokenRenewal(t *testing.T) {
	setMicrosoftEnv(t)
	store := newFakeStore(t)
	// Inside oauth2's early-expiry window, so every call finds it expired.
	store.expiresIn.Store("1")
	var auth []string
	store.api = func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		writeJSON(w, http.StatusOK, `{"value":[]}`)
	}
	client := store.client(t, mustLoadMicrosoft(t))
	for range 2 {
		if _, err := client.listApplications(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(auth, ",") != "Bearer token-1,Bearer token-2" {
		t.Errorf("authorization = %v, want a fresh token per call", auth)
	}
}

func TestMicrosoftTokenFailures(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		want    string
		verdict liveResult
	}{
		{"wrong secret", 401, `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client secret provided.\r\nTrace ID: abc"}`, "not its ID", liveFailed},
		{"expired secret", 401, `{"error":"invalid_client","error_description":"AADSTS7000222: expired"}`, "has expired", liveFailed},
		{"unknown application", 400, `{"error":"unauthorized_client","error_description":"AADSTS700016: not found"}`, "no application with that client ID", liveFailed},
		{"unknown tenant", 400, `{"error":"invalid_request","error_description":"AADSTS90002: not found"}`, "tenant does not exist", liveFailed},
		{"unlisted code", 400, `{"error":"invalid_request","error_description":"AADSTS1: odd ` + testSecret + `\nTrace ID: abc"}`, "AADSTS1: odd [redacted]", liveFailed},
		{"body that is not JSON", 403, `<html>` + testSecret + `</html>`, "without giving a reason", liveFailed},
		{"outage", 503, `{"error":"temporarily_unavailable"}`, "try again shortly", liveInconclusive},
		{"throttled", 429, `{}`, "try again shortly", liveInconclusive},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setMicrosoftEnv(t)
			store := newFakeStore(t)
			store.entra = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, tc.status, tc.body) }
			store.api = func(http.ResponseWriter, *http.Request) { t.Error("the API was called without a token") }

			_, err := runMicrosoftApps(t.Context(), store.client(t, mustLoadMicrosoft(t)), MicrosoftAppsArgs{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
			if strings.Contains(err.Error(), testSecret) || strings.Contains(err.Error(), "Trace ID") {
				t.Errorf("error carries the response body: %v", err)
			}
			if got := liveVerdictFor(err); got != tc.verdict {
				t.Errorf("verdict = %v, want %v", got, tc.verdict)
			}
			var cause *oauth2.RetrieveError
			if !errors.As(err, &cause) {
				t.Error("the cause is no longer reachable")
			}
		})
	}
}

// TestMicrosoftRefusesRedirects: both hops carry a credential, and Go would
// resend it to whatever address the response names.
func TestMicrosoftRefusesRedirects(t *testing.T) {
	setMicrosoftEnv(t)
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("credential replayed to another host: %s %s", r.Method, r.URL)
	}))
	defer elsewhere.Close()
	redirect := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	}

	store := newFakeStore(t)
	store.api = redirect
	if _, err := store.client(t, mustLoadMicrosoft(t)).listApplications(t.Context(), nil); err == nil {
		t.Error("an API redirect was accepted")
	}
	store.entra = redirect
	if _, err := store.client(t, mustLoadMicrosoft(t)).listApplications(t.Context(), nil); err == nil {
		t.Error("a token redirect was accepted")
	}
}

func TestMicrosoftAPIErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   []string
	}{
		{"not associated", 401, `{"code":"Unauthorized","message":"nope"}`, []string{"401 (Unauthorized): nope", "Entra accepted the credentials"}},
		{"missing role", 403, `{"error":{"code":"Forbidden","message":"denied"}}`, []string{"403 (Forbidden): denied", "Manager role"}},
		{"unsupported app", 409, `{"message":"unsupported"}`, []string{"409 (Conflict): unsupported", "mandatory updates"}},
		{"html body", 400, "<html>\n  bad gateway" + strings.Repeat("x", 500) + "</html>", []string{"<html> bad gatewayx", "…"}},
		{"empty body", 400, "", []string{"no details given"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setMicrosoftEnv(t)
			store := newFakeStore(t)
			store.api = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("MS-CorrelationId", "corr-1")
				writeJSON(w, tc.status, tc.body)
			}
			_, err := store.client(t, mustLoadMicrosoft(t)).listApplications(t.Context(), nil)
			for _, want := range append(tc.want, "corr-1") {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to contain %q", err, want)
				}
			}
		})
	}
}

func TestMicrosoftRetriesReadsOnly(t *testing.T) {
	setMicrosoftEnv(t)
	original := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = original })

	store := newFakeStore(t)
	var calls int
	store.api = func(w http.ResponseWriter, _ *http.Request) {
		if calls++; calls < 3 {
			writeJSON(w, http.StatusServiceUnavailable, `{}`)
			return
		}
		writeJSON(w, http.StatusOK, `{}`)
	}
	client := store.client(t, mustLoadMicrosoft(t))
	if err := client.do(t.Context(), http.MethodGet, "applications", nil, nil, nil); err != nil || calls != 3 {
		t.Errorf("GET: err = %v after %d calls, want success on the third", err, calls)
	}
	calls = 0
	if err := client.do(t.Context(), http.MethodPost, "applications/x/submissions", nil, map[string]string{}, nil); err == nil || calls != 1 {
		t.Errorf("POST: err = %v after %d calls, want one failed attempt", err, calls)
	}
}

// --- apps ---

func TestMicrosoftAppsPaging(t *testing.T) {
	setMicrosoftEnv(t)
	store := newFakeStore(t)
	var queries []string
	store.api = func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		if r.URL.Query().Get("skip") == "" {
			// An absolute link to another host must not redirect the walk.
			writeJSON(w, http.StatusOK, `{"@nextLink":"https://elsewhere.invalid/applications?skip=1&top=1","totalCount":2,
				"value":[{"id":"A","primaryName":"One","pendingApplicationSubmission":{"id":"p1"}}]}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"totalCount":2,"value":[{"id":"B","primaryName":"Two","lastPublishedApplicationSubmission":{"id":"s1"}}]}`)
	}
	res, err := runMicrosoftApps(t.Context(), store.client(t, mustLoadMicrosoft(t)), MicrosoftAppsArgs{})
	if err != nil {
		t.Fatal(err)
	}
	want := []MicrosoftAppInfo{
		{AppID: "A", Name: "One", PendingSubmissionID: "p1"},
		{AppID: "B", Name: "Two", PublishedSubmissionID: "s1"},
	}
	if fmt.Sprint(res.Apps) != fmt.Sprint(want) || res.Message != "" {
		t.Errorf("result = %+v", res)
	}
	if strings.Join(queries, "|") != "|skip=1&top=1" {
		t.Errorf("queries = %q", queries)
	}
}

func TestMicrosoftAppsEdges(t *testing.T) {
	t.Run("an account without apps answers 404", func(t *testing.T) {
		setMicrosoftEnv(t)
		store := newFakeStore(t)
		store.api = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusNotFound, `{}`) }
		res, err := runMicrosoftApps(t.Context(), store.client(t, mustLoadMicrosoft(t)), MicrosoftAppsArgs{})
		if err != nil || res.Apps == nil || len(res.Apps) != 0 || res.Message == "" {
			t.Errorf("result = %+v, %v", res, err)
		}
	})
	t.Run("a link to the same page is an error, not a loop", func(t *testing.T) {
		setMicrosoftEnv(t)
		store := newFakeStore(t)
		store.api = func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `{"@nextLink":"applications?skip=1","value":[{"id":"A"}]}`)
		}
		if _, err := runMicrosoftApps(t.Context(), store.client(t, mustLoadMicrosoft(t)), MicrosoftAppsArgs{}); err == nil {
			t.Error("expected an error")
		}
	})
	t.Run("a capped list says so", func(t *testing.T) {
		setMicrosoftEnv(t)
		store := newFakeStore(t)
		var page int
		store.api = func(w http.ResponseWriter, _ *http.Request) {
			page++
			writeJSON(w, http.StatusOK, fmt.Sprintf(`{"@nextLink":"applications?skip=%d","value":[{"id":"A"}]}`, page))
		}
		res, err := runMicrosoftApps(t.Context(), store.client(t, mustLoadMicrosoft(t)), MicrosoftAppsArgs{})
		if err != nil || len(res.Apps) != maxPages || res.completeness() == "" {
			t.Errorf("%d apps, message %q, %v", len(res.Apps), res.Message, err)
		}
	})
}

func TestMicrosoftAppsCommand(t *testing.T) {
	setMicrosoftEnv(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/my/applications" {
			t.Errorf("path = %s", r.URL.Path)
		}
		writeJSON(w, http.StatusOK, `{"value":[{"id":"9NBLGGH4R315","primaryName":"Contoso","lastPublishedApplicationSubmission":{"id":"115"}}]}`)
	})
	t.Setenv("MICROSOFT_API_BASE_URL", api.URL)
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetArgs([]string{"microsoft", "apps", "--format", "csv", "--config", configPath})
	t.Cleanup(func() {
		rootCmd.SetOut(nil)
		rootCmd.SetArgs(nil)
		microsoftAppsFormat = "json"
	})
	if err := rootCmd.Execute(); err != nil {
		t.Fatal(err)
	}
	want := "app_id,name,published_submission_id,pending_submission_id\n9NBLGGH4R315,Contoso,115,\n"
	if out.String() != want {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
}

// --- doctor ---

func TestMicrosoftDoctorLive(t *testing.T) {
	tests := []struct {
		name  string
		entra int
		api   int
		want  liveResult
		text  string
	}{
		{"ready", 0, 0, liveOK, "1 app registered"},
		{"rejected by Entra", 401, 0, liveFailed, "entra sign-in:       ✗"},
		{"Entra unavailable", 503, 0, liveInconclusive, "entra sign-in:       ?"},
		{"missing role", 0, 403, liveFailed, "Manager role"},
		{"no apps yet", 0, 404, liveUnverified, "reserve an app name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setMicrosoftEnv(t)
			store := newFakeStore(t)
			if tc.entra != 0 {
				store.entra = func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, tc.entra, `{"error":"invalid_client","error_description":"x"}`)
				}
			}
			if tc.api != 0 {
				store.api = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, tc.api, `{}`) }
			}
			var out bytes.Buffer
			res, err := runMicrosoftDoctorLive(t.Context(), &out, store.client(t, mustLoadMicrosoft(t)))
			if res != tc.want || (err != nil) != (tc.want == liveFailed || tc.want == liveInconclusive) {
				t.Errorf("verdict = %v, %v, want %v", res, err, tc.want)
			}
			if !strings.Contains(out.String(), tc.text) {
				t.Errorf("output = %q, want it to contain %q", out.String(), tc.text)
			}
		})
	}
}

func TestMicrosoftDoctorSetup(t *testing.T) {
	setMicrosoftEnv(t)
	newFakeStore(t).entra = func(http.ResponseWriter, *http.Request) { t.Error("--offline reached the network") }
	if res, err := microsoftDoctor(t.Context(), &bytes.Buffer{}, true); res != liveOffline || err != nil {
		t.Errorf("offline = %v, %v", res, err)
	}
	t.Setenv(microsoftSecretEnv, "")
	if res, err := microsoftDoctor(t.Context(), &bytes.Buffer{}, false); res != liveUnconfigured || err == nil {
		t.Errorf("incomplete = %v, %v", res, err)
	}
}

// --- mixed setups ---

// TestPlayOnlySetupIsUnaffected: someone who only ships to Google Play must not
// have to change anything because a second platform exists.
func TestPlayOnlySetupIsUnaffected(t *testing.T) {
	clearPlayEnv(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, `{}`) })
	useConfig(t, writeConfig(t, "[play]\npackage_name = \"com.example.app\"\napi_base_url = \""+api.URL+"\"\n"))
	captureWarnings(t)

	targets, skipped := configuredPlatforms(platforms())
	if len(targets) != 1 || targets[0] != playPlatform || len(skipped) != 1 || skipped[0] != microsoftPlatformName {
		t.Errorf("doctor checks %v and skips %v", targets, skipped)
	}
	for _, name := range listTools(t, registerTools) {
		if !strings.HasPrefix(name, "play_") {
			t.Errorf("unexpected tool %s", name)
		}
	}
}

func TestMicrosoftOnlySetupServesItsTools(t *testing.T) {
	clearPlayEnv(t)
	useConfig(t, writeConfig(t, ""))
	newFakeStore(t)
	t.Setenv(microsoftTenantEnv, testTenantID)
	t.Setenv(microsoftClientEnv, testClientID)
	t.Setenv(microsoftSecretEnv, testSecret)
	warnings := captureWarnings(t)

	names := listTools(t, func(ctx context.Context, server *mcp.Server) error { return registerTools(ctx, server) })
	if len(names) == 0 {
		t.Error("no tools are served")
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "microsoft_") {
			t.Errorf("unexpected tool %s", name)
		}
	}
	if !strings.Contains(warnings.String(), "Google Play tools are not being served") {
		t.Errorf("warnings = %q", warnings)
	}
}

// --- sign-in ---

func microsoftLoginFixture(t *testing.T) (*fakeStore, string) {
	t.Helper()
	clearPlayEnv(t)
	captureWarnings(t)
	path := writeConfig(t, "[play]\npackage_name = \"com.example.app\"\n")
	useConfig(t, path)
	return newFakeStore(t), path
}

func TestMicrosoftLoginSavesWorkingCredentials(t *testing.T) {
	_, path := microsoftLoginFixture(t)
	cfg := mustLoadMicrosoft(t)
	var out bytes.Buffer
	p := &fakePrompter{answers: []string{"nonsense", testTenantID, testClientID, "", testSecret}}
	if err := promptMicrosoftCredentials(&out, p, cfg); err != nil {
		t.Fatal(err)
	}
	if err := saveMicrosoftCredentials(path, cfg); err != nil {
		t.Fatal(err)
	}

	toml, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(toml), testSecret) || strings.Contains(out.String(), testSecret) {
		t.Errorf("the secret leaked:\n%s\n%s", toml, out.String())
	}
	for _, want := range []string{"com.example.app", testTenantID, testClientID} {
		if !strings.Contains(string(toml), want) {
			t.Errorf("config lost %q:\n%s", want, toml)
		}
	}
	reloaded := mustLoadMicrosoft(t)
	if err := reloaded.validate(); err != nil || reloaded.clientSecret != testSecret {
		t.Errorf("the saved sign-in does not load: %v", err)
	}
	if runtime.GOOS != "windows" {
		store, _ := tokenStorePath(microsoftPlatformName)
		if fi, err := os.Stat(store); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("secret store mode = %v, %v", fi, err)
		}
	}

	// Signing in again offers what is there: Enter keeps all three.
	if err := promptMicrosoftCredentials(&out, &fakePrompter{answers: []string{"", "", ""}}, reloaded); err != nil {
		t.Fatal(err)
	}
	if reloaded.TenantID != testTenantID || reloaded.ClientID != testClientID || reloaded.clientSecret != testSecret {
		t.Errorf("kept = %+v", reloaded)
	}
	// A different application does not inherit the old one's secret.
	p = &fakePrompter{answers: []string{"", testTenantID, "", "new-secret"}}
	if err := promptMicrosoftCredentials(&out, p, reloaded); err != nil || reloaded.clientSecret != "new-secret" {
		t.Errorf("secret after switching application = %q, %v", reloaded.clientSecret, err)
	}
}

// TestMicrosoftLoginRejectedSavesNothing: credentials Entra refuses must not
// replace ones that work.
func TestMicrosoftLoginRejectedSavesNothing(t *testing.T) {
	store, path := microsoftLoginFixture(t)
	store.entra = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusUnauthorized, `{"error":"invalid_client","error_description":"AADSTS7000215: bad"}`)
	}
	before, _ := os.ReadFile(path)
	cfg := mustLoadMicrosoft(t)
	cfg.TenantID, cfg.ClientID, cfg.clientSecret = testTenantID, testClientID, testSecret
	err := runMicrosoftLogin(t.Context(), &bytes.Buffer{}, cfg, path)
	if err == nil || !strings.Contains(err.Error(), "nothing was saved") {
		t.Fatalf("error = %v", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Errorf("config changed:\n%s", after)
	}
	if saved, err := readMicrosoftSecret(); saved != nil || err != nil {
		t.Errorf("a secret was saved: %v", err)
	}
}

func TestMicrosoftLoginRollsBackTheConfig(t *testing.T) {
	_, path := microsoftLoginFixture(t)
	before, _ := os.ReadFile(path)
	// The store directory is fine, but the slot itself cannot be replaced.
	slot, _ := tokenStorePath(microsoftPlatformName)
	if err := os.MkdirAll(filepath.Join(slot, "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &MicrosoftConfig{TenantID: testTenantID, ClientID: testClientID, clientSecret: testSecret}
	if err := saveMicrosoftCredentials(path, cfg); err == nil {
		t.Fatal("expected the save to fail")
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Errorf("config was not rolled back:\n%s", after)
	}
}

func TestMicrosoftLoginCommand(t *testing.T) {
	_, path := microsoftLoginFixture(t)
	status := http.StatusOK
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, status, `{"value":[{"id":"A"}],"totalCount":1}`)
	}))
	defer api.Close()
	t.Setenv("MICROSOFT_API_BASE_URL", api.URL) // test mode: the whole command runs offline
	warnings := captureWarnings(t)

	run := func(stdin string, args ...string) (string, error) {
		var out bytes.Buffer
		rootCmd.SetOut(&out)
		rootCmd.SetIn(strings.NewReader(stdin))
		rootCmd.SetArgs(append([]string{"login", "microsoft", "--config", path}, args...))
		t.Cleanup(func() {
			rootCmd.SetOut(nil)
			rootCmd.SetIn(nil)
			rootCmd.SetArgs(nil)
			microsoftLoginTenant, microsoftLoginClient, microsoftLoginSecretStdin = "", "", false
		})
		err := rootCmd.Execute()
		return out.String(), err
	}

	// A first sign-in is kept although the role is missing: that is fixed in
	// Partner Center, not by typing the same values again.
	status = http.StatusForbidden
	if _, err := run("first-secret\n", "--tenant-id", testTenantID, "--client-id", testClientID, "--client-secret-stdin"); err == nil || !strings.Contains(err.Error(), "credentials were saved") {
		t.Errorf("first login without the role: %v", err)
	}
	if saved, err := readMicrosoftSecret(); err != nil || saved == nil || saved.ClientSecret != "first-secret" {
		t.Fatalf("saved = %+v, %v", saved, err)
	}

	status = http.StatusOK
	t.Setenv(microsoftSecretEnv, "older-secret")
	out, err := run(testSecret+"\n", "--client-secret-stdin")
	if err != nil || !strings.Contains(out, "READY") {
		t.Fatalf("login = %v\n%s", err, out)
	}
	saved, err := readMicrosoftSecret()
	if err != nil || saved == nil || saved.ClientSecret != testSecret || saved.ClientID != testClientID {
		t.Fatalf("saved = %+v, %v", saved, err)
	}
	if !strings.Contains(warnings.String(), microsoftSecretEnv) || strings.Contains(warnings.String(), "older-secret") {
		t.Errorf("warnings = %q, want the overriding variable named and its value hidden", warnings)
	}
	if strings.Contains(out, testSecret) {
		t.Errorf("output leaks the secret:\n%s", out)
	}

	// An application Partner Center turns away, or cannot vouch for right now,
	// must not replace the one that works.
	original := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = original })
	before, _ := os.ReadFile(path)
	for _, status = range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		if _, err := run("other-secret\n", "--client-id", testTenantID, "--client-secret-stdin"); err == nil || !strings.Contains(err.Error(), "existing sign-in was kept") {
			t.Errorf("login with HTTP %d: %v", status, err)
		}
		if saved, err := readMicrosoftSecret(); err != nil || saved.ClientSecret != testSecret || saved.ClientID != testClientID {
			t.Errorf("HTTP %d replaced the saved secret: %+v, %v", status, saved, err)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Errorf("HTTP %d changed the config:\n%s", status, after)
		}
	}

	if _, err := run("", "--client-secret-stdin"); err == nil || !strings.Contains(err.Error(), "no client secret") {
		t.Errorf("empty stdin: %v", err)
	}
}
