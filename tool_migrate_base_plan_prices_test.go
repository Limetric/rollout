package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	migrationQuotePath  = "/androidpublisher/v3/applications/com.example.app/pricing:convertRegionPrices"
	migrationActionPath = pricedSubscriptionPath + "/basePlans/monthly:migratePrices"
	wantMigrationBody   = `{"regionsVersion":{"version":"2026/01"},"regionalPriceMigrations":[
 {"regionCode":"IN","oldestAllowedPriceVersionTime":"2024-01-01T00:00:00Z","priceIncreaseType":"PRICE_INCREASE_TYPE_OPT_IN"},
 {"regionCode":"US","oldestAllowedPriceVersionTime":"2025-02-01T12:30:45Z","priceIncreaseType":"PRICE_INCREASE_TYPE_OPT_OUT"}]}`
)

func mixedMigrationArgs() MigrateBasePlanPricesArgs {
	return MigrateBasePlanPricesArgs{ProductID: "premium", BasePlanID: "monthly", RegionalPriceMigrations: []RegionalPriceMigration{
		{RegionCode: "IN", OldestAllowedPriceVersionTime: "2024-01-01T00:00:00Z", PriceIncreaseType: "PRICE_INCREASE_TYPE_OPT_IN"},
		{RegionCode: "US", OldestAllowedPriceVersionTime: "2025-02-01T12:30:45Z", PriceIncreaseType: "PRICE_INCREASE_TYPE_OPT_OUT"},
	}}
}

type priceMigrationFake struct {
	pkg, parent, latestParent, quote, latestQuote string
	parentStatus, quoteStatus, actionStatus       int
	response                                      string
}

func (f priceMigrationFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.parent == "" {
		f.parent = pricedSubscription
	}
	if f.quote == "" {
		f.quote = sampleQuote
	}
	if f.parentStatus == 0 {
		f.parentStatus = 200
	}
	if f.quoteStatus == 0 {
		f.quoteStatus = 200
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	var calls atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		checkBody := func(expected string) {
			var got, want any
			if json.Unmarshal([]byte(expected), &want) != nil || json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s = %v, want %s", r.RequestURI, got, expected)
			}
		}
		switch {
		case (n == 1 || n == 3) && r.Method == "GET" && r.RequestURI == replacePkg(pricedSubscriptionPath) && r.ContentLength == 0:
			parent := f.parent
			if n == 3 && f.latestParent != "" {
				parent = f.latestParent
			}
			writeJSON(w, f.parentStatus, replacePkg(parent))
		case (n == 2 || n == 4) && r.Method == "POST" && r.RequestURI == replacePkg(migrationQuotePath):
			checkBody(`{"price":{"currencyCode":"USD","units":"1","nanos":0}}`)
			quote := f.quote
			if n == 4 && f.latestQuote != "" {
				quote = f.latestQuote
			}
			writeJSON(w, f.quoteStatus, quote)
		case n == 5 && f.actionStatus != 0 && r.Method == "POST" && r.RequestURI == replacePkg(migrationActionPath):
			checkBody(wantMigrationBody)
			if f.actionStatus == 307 {
				w.Header().Set("Location", "/other-plan")
			}
			writeJSON(w, f.actionStatus, f.response)
		default:
			t.Errorf("unexpected request %d: %s %s", n, r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stagePriceMigration(t *testing.T, c *Client, api *fakePlayAPI, pkg string) string {
	t.Helper()
	args := mixedMigrationArgs()
	args.PackageName = pkg
	first, err := runMigrateBasePlanPrices(t.Context(), c, args)
	if err != nil || first.Applied || first.ConfirmToken == "" || len(api.calls()) != 2 {
		t.Fatalf("preview = %+v, err = %v, calls = %v", first, err, api.calls())
	}
	// Later edits to the caller's input cannot change the approved cutoffs or consent.
	args.RegionalPriceMigrations[0].PriceIncreaseType = "PRICE_INCREASE_TYPE_OPT_OUT"
	args.RegionalPriceMigrations[1].OldestAllowedPriceVersionTime = "2025-06-01T00:00:00Z"
	second, err := runMigrateBasePlanPrices(t.Context(), c, MigrateBasePlanPricesArgs{Confirm: first.ConfirmToken})
	if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == first.ConfirmToken || len(api.calls()) != 2 {
		t.Fatalf("first confirmation = %+v, err = %v, calls = %v", second, err, api.calls())
	}
	if pkg == "" {
		pkg = "com.example.app"
	}
	path := strings.TrimPrefix(strings.Replace(migrationActionPath, "com.example.app", pkg, 1), "/androidpublisher/v3/")
	for _, warning := range []string{first.Preview, second.Preview} {
		for _, want := range []string{
			path, "auto-renewing P1M", "2026/01",
			"IN: INR 149, cutoff 2024-01-01T00:00:00Z, PRICE_INCREASE_TYPE_OPT_IN",
			"US: USD 3.99, cutoff 2025-02-01T12:30:45Z, PRICE_INCREASE_TYPE_OPT_OUT",
			"check whether a migration is already in progress", "cannot detect overlap",
			"subscribers in both migrations", "cancels the pending price change", "starts a new notice period",
			"strictly before", "notifies affected subscribers", "next billing", "notice period", "acceptance", "cancellation",
			"Play Console", "regional", "frequency", "amount", "fall back to opt-in", "hours",
		} {
			if !strings.Contains(strings.ToLower(warning), strings.ToLower(want)) {
				t.Fatalf("warning missing %q: %s", want, warning)
			}
		}
	}
	if _, err := runConfirm(t.Context(), c, first.ConfirmToken); err == nil {
		t.Fatal("reused first token")
	}
	return second.ConfirmToken
}

func checkPriceMigration(t *testing.T, c *Client, api *fakePlayAPI, token string, applied bool) {
	t.Helper()
	if _, err := runConfirm(t.Context(), c, token); err == nil {
		t.Fatal("reused final token")
	}
	if len(api.calls()) != 5 {
		t.Fatalf("requests = %v", api.calls())
	}
	lines, err := readAuditLog()
	if err != nil || len(lines) != 1 {
		t.Fatalf("audit = %v, err = %v", lines, err)
	}
	var item struct {
		Tool, Token, Error string
		Applied            *bool
	}
	if err := json.Unmarshal([]byte(lines[0]), &item); err != nil {
		t.Fatal(err)
	}
	if item.Tool != "migrate_base_plan_prices" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestMigrateBasePlanPrices(t *testing.T) {
	for _, tc := range []struct {
		name, pkg string
		status    int
		body      string
	}{
		{"empty response", "", 200, ""},
		{"empty object", "com.other.app", 200, "{}"},
		{"no content", "", 204, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			// US is closed to new signups but its current price still matters for renewals.
			// A listing, another plan and an unselected region can change independently.
			latest := strings.NewReplacer("Premium", "Updated", `"units":"999"`, `"units":"1099"`, `"units":"5"`, `"units":"6"`).Replace(pricedSubscription)
			api := priceMigrationFake{pkg: tc.pkg, latestParent: latest, actionStatus: tc.status, response: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stagePriceMigration(t, c, api, tc.pkg)
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "migrate_base_plan_prices" || res.EditID != "" || res.ConfirmToken != "" || !strings.Contains(res.Detail, "Play accepted") || !strings.Contains(res.Detail, "billing completion are not confirmed") {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			checkPriceMigration(t, c, api, token, true)
		})
	}
}

func TestMigrateBasePlanPricesIneligible(t *testing.T) {
	change := func(from, to string) priceMigrationFake {
		return priceMigrationFake{parent: strings.Replace(pricedSubscription, from, to, 1)}
	}
	for _, tc := range []struct {
		name string
		fake priceMigrationFake
	}{
		{"missing parent", priceMigrationFake{parentStatus: 404, parent: `{"error":{"code":404,"message":"not found"}}`}},
		{"partial parent", priceMigrationFake{parentStatus: 206}},
		{"wrong app", change("com.example.app", "com.other.app")},
		{"wrong id", change("premium", "other")},
		{"archived", change(`"basePlans":`, `"archived":true,"basePlans":`)},
		{"missing plan", change("monthly", "weekly")},
		{"duplicate plan", change("yearly", "monthly")},
		{"draft", change("ACTIVE", "DRAFT")},
		{"unknown state", change("ACTIVE", "UNKNOWN")},
		{"prepaid", change("autoRenewingBasePlanType", "prepaidBasePlanType")},
		{"ambiguous kind", change(`"autoRenewingBasePlanType":`, `"prepaidBasePlanType":{"billingPeriodDuration":"P1M"},"autoRenewingBasePlanType":`)},
		{"missing period", change("billingPeriodDuration", "omitted")},
		{"unknown region", change(`"US"`, `"CA"`)},
		{"duplicate target region", change(`"DE"`, `"US"`)},
		{"unpriced first region", change(`"price"`, `"omitted"`)},
		{"unpriced closed region", change(`"price":{"currencyCode":"USD"`, `"omitted":{"currencyCode":"USD"`)},
		{"bad currency", change("USD", "usd")},
		{"invalid nanos", change("990000000", "1000000000")},
		{"partial quote", priceMigrationFake{quoteStatus: 206}},
		{"no version", priceMigrationFake{quote: "{}"}},
		{"version denied", priceMigrationFake{quoteStatus: 403, quote: `{"error":{"code":403,"message":"permission denied"}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			res, err := runMigrateBasePlanPrices(t.Context(), newTestClient(t, api), mixedMigrationArgs())
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("preview = %+v, err = %v", res, err)
			}
		})
	}
}

func TestMigrateBasePlanPricesStale(t *testing.T) {
	change := func(from, to string) string { return strings.Replace(pricedSubscription, from, to, 1) }
	for _, tc := range []struct{ name, latest, quote string }{
		{"wrong app", change("com.example.app", "com.other.app"), ""},
		{"plan removed", change("monthly", "weekly"), ""},
		{"draft", change("ACTIVE", "DRAFT"), ""},
		{"deactivated", change("ACTIVE", "INACTIVE"), ""},
		{"type", change("autoRenewingBasePlanType", "prepaidBasePlanType"), ""},
		{"period", change("P1M", "P2M"), ""},
		{"first price", change("149", "150"), ""},
		{"one nano in second region", change("990000000", "990000001"), ""},
		{"currency", change("USD", "CAD"), ""},
		{"removed region", change(`"US"`, `"CA"`), ""},
		{"regions version", "", strings.Replace(sampleQuote, "2026/01", "2026/02", 1)},
		{"version disappeared", "", "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := priceMigrationFake{latestParent: tc.latest, latestQuote: tc.quote}.server(t)
			c := newTestClient(t, api)
			token := stagePriceMigration(t, c, api, "")
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") {
				t.Fatalf("stale confirmation = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused stale token")
			}
		})
	}
}

func TestMigrateBasePlanPricesFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"opt out refused", 400, `{"error":{"code":400,"message":"opt-out unavailable"}}`, "opt-out unavailable"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"redirect", 307, "", ""},
		{"pending", 202, "{}", ""},
		{"partial", 206, "{}", ""},
		{"null", 200, "null", ""},
		{"malformed", 200, "{", ""},
		{"ambiguous", 200, `{"errors":[{}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := priceMigrationFake{actionStatus: tc.status, response: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stagePriceMigration(t, c, api, "")
			res, err := runMigrateBasePlanPrices(t.Context(), c, MigrateBasePlanPricesArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "monthly") || !strings.Contains(err.Error(), "Play Console") {
				t.Fatalf("confirmation = %+v, err = %v", res, err)
			}
			checkPriceMigration(t, c, api, token, false)
		})
	}
}

func TestMigrateBasePlanPricesGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := priceMigrationFake{}.server(t)
	c := newTestClient(t, api)
	token := stagePriceMigration(t, c, api, "")
	t.Setenv("PLAY_BLOCKED_OPS", "migrate_base_plan_prices")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runMigrateBasePlanPrices(t.Context(), c, mixedMigrationArgs())
	if err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.ConfirmToken != "" || res.Applied {
		t.Fatalf("blocked preview = %+v, err = %v", res, err)
	}
	t.Setenv("PLAY_BLOCKED_OPS", "")
	lock, err := acquirePriceLock(t.Context(), "subscription", "com.example.app", "premium")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	before := len(api.calls())
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := runConfirm(ctx, c, token); !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != before {
		t.Fatalf("expected lock wait before reread, got %v, calls = %v", err, api.calls())
	}
}

func TestMigrateBasePlanPricesExpired(t *testing.T) {
	isolateState(t)
	api := priceMigrationFake{}.server(t)
	c := newTestClient(t, api)
	token := stagePriceMigration(t, c, api, "")
	mutation, err := peekMutation(token)
	if err != nil {
		t.Fatal(err)
	}
	mutation.CreatedAt = time.Now().Add(-confirmTTL - time.Minute)
	data, err := json.Marshal(mutation)
	if err != nil {
		t.Fatal(err)
	}
	path, err := pendingPath(token)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "expired") || len(api.calls()) != 2 {
		t.Fatalf("expired confirmation: %v, calls = %v", err, api.calls())
	}
}

func TestMigrationInput(t *testing.T) {
	isolateState(t)
	api := priceMigrationFake{}.server(t)
	c := newTestClient(t, api)
	for _, bad := range []string{"", "2024-01-01", "2024-01-01T10:00:00", "2024-02-31T00:00:00Z", "2024-01-01T00:00:00+24:00", "2024-01-01T00:00:00.1234567890Z", "0000-01-01T00:00:00Z"} {
		a := mixedMigrationArgs()
		a.RegionalPriceMigrations[1].OldestAllowedPriceVersionTime = bad
		if res, err := runMigrateBasePlanPrices(t.Context(), c, a); err == nil || res.ConfirmToken != "" {
			t.Errorf("accepted cutoff %q", bad)
		}
	}
	for _, change := range []func(*MigrateBasePlanPricesArgs){
		func(a *MigrateBasePlanPricesArgs) { a.ProductID = "../invalid" },
		func(a *MigrateBasePlanPricesArgs) { a.BasePlanID = "" },
		func(a *MigrateBasePlanPricesArgs) { a.PackageName = "bad/package" },
		func(a *MigrateBasePlanPricesArgs) { a.RegionalPriceMigrations = nil },
		func(a *MigrateBasePlanPricesArgs) { a.RegionalPriceMigrations[1].RegionCode = "IN" },
		func(a *MigrateBasePlanPricesArgs) { a.RegionalPriceMigrations[0].RegionCode = "in" },
		func(a *MigrateBasePlanPricesArgs) { a.RegionalPriceMigrations[1].PriceIncreaseType = "" },
		func(a *MigrateBasePlanPricesArgs) {
			a.RegionalPriceMigrations[1].PriceIncreaseType = "PRICE_INCREASE_TYPE_UNSPECIFIED"
		},
	} {
		a := mixedMigrationArgs()
		change(&a)
		if res, err := runMigrateBasePlanPrices(t.Context(), c, a); err == nil || res.ConfirmToken != "" {
			t.Errorf("accepted %+v", a)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatal(api.calls())
	}
	for _, bad := range []string{`{}`, `[null]`, `[] []`, `[{"productId":"other"}]`, `[{"regionsVersion":{}}]`, `[{"priceIncreaseType":"a","priceIncreaseType":"b"}]`, `[{"RegionCode":"US"}]`, `[{"regionCode":1}]`} {
		if _, err := readMigrations(writeTempJSON(t, bad)); err == nil {
			t.Errorf("accepted file %s", bad)
		}
	}
}

func TestMigrationCLIStagedFile(t *testing.T) {
	isolateState(t)
	api := priceMigrationFake{actionStatus: 204}.server(t)
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	old := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = old })
	file := writeTempJSON(t, mustJSON(t, mixedMigrationArgs().RegionalPriceMigrations))
	call := func(args ...string) WriteResult {
		cmd := newMigrationCmd()
		cmd.SetArgs(args)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		var res WriteResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := call("--id", "premium", "--base-plan", "monthly", "--from-file", file)
	if err := os.WriteFile(file, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	second := call("--confirm", first.ConfirmToken)
	if len(api.calls()) != 2 || second.Applied {
		t.Fatal(api.calls())
	}
	if !call("--confirm", second.ConfirmToken).Applied || len(api.calls()) != 5 {
		t.Fatal(api.calls())
	}
}

func TestMigrationMCP(t *testing.T) {
	isolateState(t)
	api := priceMigrationFake{parent: strings.Replace(pricedSubscription, "ACTIVE", "INACTIVE", 1)}.server(t)
	c := newTestClient(t, api)
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, c, "migrate_base_plan_prices", "migration", runMigrateBasePlanPrices)
		return nil
	})
	entry := map[string]any{"regionCode": "IN", "oldestAllowedPriceVersionTime": "2024-01-01T00:00:00.123456789+05:30", "priceIncreaseType": "PRICE_INCREASE_TYPE_OPT_IN", "basePlanId": "other"}
	args := map[string]any{"product_id": "premium", "base_plan_id": "monthly", "regionalPriceMigrations": []any{entry}}
	call := func() (*mcp.CallToolResult, error) {
		return cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_migrate_base_plan_prices", Arguments: args})
	}
	if res, err := call(); err == nil && !res.IsError {
		t.Fatal("MCP accepted conflicting ID")
	}
	delete(entry, "basePlanId")
	res, err := call()
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, ".123456789+05:30") || len(api.calls()) != 2 {
		t.Fatalf("preview %v, %v", res, err)
	}
}
