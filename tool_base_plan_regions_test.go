package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	disableIndia       = `{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":false}]}`
	mixedRegionChanges = `{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":false},{"regionCode":"US","price":{"currencyCode":"USD","units":"3","nanos":990000000}}],"otherRegionsConfig":{"usdPrice":{"currencyCode":"USD","units":"7","nanos":1}}}`
	futurePlanRegions  = `"otherRegionsConfig":{"newSubscriberAvailability":true,"usdPrice":{"currencyCode":"USD","units":"6"},"eurPrice":{"currencyCode":"EUR","units":"5"},"futureField":42},`
)

func subscriptionWithDefaults() string {
	return strings.Replace(pricedSubscription, `"regionalConfigs":`, futurePlanRegions+`"regionalConfigs":`, 1)
}

func regionEditArgs(t *testing.T, pkg, version, changes string) SetBasePlanRegionsArgs {
	t.Helper()
	var args SetBasePlanRegionsArgs
	input := `{"package_name":"` + pkg + `","product_id":"premium","base_plan_id":"monthly","regions_version":"` + version + `","changes":` + changes + `}`
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		t.Fatal(err)
	}
	return args
}

type regionEditFake struct {
	pkg, parent, latest, quote, latestQuote string
	patchStatus                             int
	patchBody, version                      string
}

func (f regionEditFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.parent == "" {
		f.parent = subscriptionWithDefaults()
	}
	if f.quote == "" {
		f.quote = sampleQuote
	}
	if f.version == "" {
		f.version = "2026/01"
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	path := replacePkg(pricedSubscriptionPath)
	patchURI := path + "?regionsVersion.version=" + strings.ReplaceAll(f.version, "/", "%2F") + "&updateMask=basePlans"
	var reads atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.RequestURI == path && r.ContentLength == 0:
			parent := f.parent
			if reads.Add(1) > 1 && f.latest != "" {
				parent = f.latest
			}
			writeJSON(w, 200, replacePkg(parent))
		case r.Method == "POST" && r.RequestURI == replacePkg(migrationQuotePath):
			body, err := io.ReadAll(r.Body)
			if err != nil || strings.TrimSpace(string(body)) != `{"price":{"currencyCode":"USD","units":"1","nanos":0}}` {
				t.Errorf("quote body = %s, err = %v", body, err)
			}
			quote := f.quote
			if reads.Load() > 1 && f.latestQuote != "" {
				quote = f.latestQuote
			}
			writeJSON(w, 200, quote)
		case r.Method == "PATCH" && r.RequestURI == patchURI && f.patchStatus != 0 && reads.Load() == 2:
			body := f.patchBody
			if body == "echo" {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				body = string(data)
			}
			if f.patchStatus == 307 {
				w.Header().Set("Location", "/other-subscription")
			}
			writeJSON(w, f.patchStatus, body)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageRegionEdit(t *testing.T, c *Client, api *fakePlayAPI, args SetBasePlanRegionsArgs, quote bool, terms ...string) string {
	t.Helper()
	res, err := runSetBasePlanRegions(t.Context(), c, args)
	seen := api.seen()
	reads := 1
	if quote {
		reads++
	}
	if err != nil || res.Applied || res.ConfirmToken == "" || len(seen) != reads || seen[0].Method != "GET" || (quote && seen[1].Method != "POST") {
		t.Fatalf("preview = %+v, err = %v, calls = %v", res, err, api.calls())
	}
	for _, want := range append(terms, "subscriptions/premium/basePlans/monthly", "new signups", "Existing subscribers are not canceled or migrated", "hours") {
		if !strings.Contains(strings.ToLower(res.Preview), strings.ToLower(want)) {
			t.Fatalf("preview missing %q: %s", want, res.Preview)
		}
	}
	return res.ConfirmToken
}

func checkRegionEdit(t *testing.T, c *Client, api *fakePlayAPI, token string, quote, applied bool) {
	t.Helper()
	if _, err := runConfirm(t.Context(), c, token); err == nil {
		t.Fatal("reused token")
	}
	seen := api.seen()
	reads := 1
	if quote {
		reads++
	}
	if len(seen) != 2*reads+1 || seen[2*reads].Method != "PATCH" {
		t.Fatalf("requests = %v", api.calls())
	}
	for i := range reads {
		if seen[i+reads].Method != seen[i].Method || seen[i+reads].RequestURI != seen[i].RequestURI {
			t.Fatalf("changed reads: %+v", seen)
		}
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
	if item.Tool != "set_base_plan_regions" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestSetBasePlanRegions(t *testing.T) {
	parent := subscriptionWithDefaults()
	latest := strings.NewReplacer("Premium", "Updated", `"units":"999"`, `"units":"1099"`, `"currencyCode":"EUR","units":"5"}}]}`, `"currencyCode":"EUR","units":"8"}}]}`, "featured", "updated-tag").Replace(parent)
	expected := strings.NewReplacer(`"regionCode":"IN","newSubscriberAvailability":true`, `"regionCode":"IN","newSubscriberAvailability":false`, `"currencyCode":"USD","units":"6"`, `"currencyCode":"USD","units":"7","nanos":1`).Replace(latest)
	withoutDE := strings.Replace(pricedSubscription, ",\n\t\t\t"+`{"regionCode":"DE","price":{"currencyCode":"EUR","units":"5"}}`, "", 1)
	addDE := `{"regionCode":"DE","newSubscriberAvailability":true,"price":{"currencyCode":"EUR","units":"8","nanos":1}}`
	unpriced := strings.Replace(pricedSubscription, `,"price":{"currencyCode":"EUR","units":"5"}`, "", 1)
	withDE := strings.Replace(pricedSubscription, `{"regionCode":"DE","price":{"currencyCode":"EUR","units":"5"}}`, addDE, 1)
	for _, tc := range []struct {
		name, pkg, version, parent, latest, changes, want string
		quote                                             bool
		terms                                             []string
	}{
		{"merge latest", "com.other.app", "", parent, latest, mixedRegionChanges, expected, true, []string{"com.other.app", "2026/01", "IN: INR 149, new subscribers: true → INR 149, new subscribers: false", "US: USD 3.99", "future regions: USD 6 / EUR 5", "USD 7.000000001"}},
		{"atomic price clears old nanos", "", "2023/12", parent, "", `{"regionalConfigs":[{"regionCode":"US","price":{"currencyCode":"USD","units":"4"}}]}`, strings.Replace(parent, `"units":"3","nanos":990000000`, `"units":"4","nanos":0`, 1), false, []string{"USD 3.99", "USD 4"}},
		{"preserve unrelated defaults", "", "2023/12", parent, strings.Replace(parent, `"units":"6"`, `"units":"12"`, 1), disableIndia, strings.NewReplacer(`"units":"6"`, `"units":"12"`, `"regionCode":"IN","newSubscriberAvailability":true`, `"regionCode":"IN","newSubscriberAvailability":false`).Replace(parent), false, nil},
		{"defaults only", "", "2023/12", parent, "", `{"otherRegionsConfig":{"newSubscriberAvailability":false}}`, strings.Replace(parent, `"newSubscriberAvailability":true`, `"newSubscriberAvailability":false`, 1), false, []string{"2023/12"}},
		{"new market", "", "", withoutDE, "", `{"regionalConfigs":[` + addDE + `]}`, withDE, true, []string{"DE", "EUR 8.000000001"}},
		{"unpriced market", "", "2023/12", unpriced, "", `{"regionalConfigs":[` + addDE + `]}`, withDE, true, []string{"DE", "EUR 8.000000001"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := regionEditFake{pkg: tc.pkg, parent: tc.parent, latest: tc.latest, version: tc.version, patchStatus: 200, patchBody: "echo"}.server(t)
			c := newTestClient(t, api)
			token := stageRegionEdit(t, c, api, regionEditArgs(t, tc.pkg, tc.version, tc.changes), tc.quote, tc.terms...)
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "set_base_plan_regions" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			checkRegionEdit(t, c, api, token, tc.quote, true)
			want := tc.want
			if tc.pkg != "" {
				want = strings.Replace(want, "com.example.app", tc.pkg, 1)
			}
			seen := api.seen()
			assertPlanPricePatch(t, seen[len(seen)-1].Body, want)
		})
	}
}

func TestSetBasePlanRegionsRejectsTarget(t *testing.T) {
	parent := subscriptionWithDefaults()
	change := func(from, to string) string { return strings.Replace(parent, from, to, 1) }
	for _, tc := range []struct{ name, parent, changes, quote string }{
		{"no change", parent, `{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":true}]}`, ""},
		{"defaults match", parent, `{"otherRegionsConfig":{"newSubscriberAvailability":true}}`, ""},
		{"missing plan", change("monthly", "weekly"), disableIndia, ""},
		{"duplicate plan", change("yearly", "monthly"), disableIndia, ""},
		{"wrong app", change("com.example.app", "com.other.app"), disableIndia, ""},
		{"duplicate region", change(`"DE"`, `"IN"`), disableIndia, ""},
		{"unknown market", parent, `{"regionalConfigs":[{"regionCode":"ZZ","newSubscriberAvailability":true,"price":{"currencyCode":"USD","units":"5","nanos":0}}]}`, ""},
		{"invalid second currency", parent, strings.Replace(mixedRegionChanges, "USD", "EUR", 1), ""},
		{"unpriced activation", change(`,"price":{"currencyCode":"EUR","units":"5"}`, ""), `{"regionalConfigs":[{"regionCode":"DE","newSubscriberAvailability":true}]}`, ""},
		{"wrong quote currency", change(`,"price":{"currencyCode":"EUR","units":"5"}`, ""), `{"regionalConfigs":[{"regionCode":"DE","newSubscriberAvailability":true,"price":{"currencyCode":"USD","units":"9","nanos":0}}]}`, ""},
		{"incomplete new defaults", pricedSubscription, `{"otherRegionsConfig":{"newSubscriberAvailability":true}}`, ""},
		{"missing version", parent, disableIndia, "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := regionEditFake{parent: tc.parent, quote: tc.quote}.server(t)
			res, err := runSetBasePlanRegions(t.Context(), newTestClient(t, api), regionEditArgs(t, "", "", tc.changes))
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("invalid preview = %+v, err = %v", res, err)
			}
		})
	}
}

func TestSetBasePlanRegionsStale(t *testing.T) {
	parent := subscriptionWithDefaults()
	change := func(from, to string) string { return strings.Replace(parent, from, to, 1) }
	for _, tc := range []struct{ name, latest, quote string }{
		{"plan removed", change("monthly", "weekly"), ""},
		{"kind", change("autoRenewingBasePlanType", "prepaidBasePlanType"), ""},
		{"state", change("ACTIVE", "INACTIVE"), ""},
		{"billing period", change("P1M", "P2M"), ""},
		{"now matching", change(`"regionCode":"IN","newSubscriberAvailability":true`, `"regionCode":"IN","newSubscriberAvailability":false`), ""},
		{"target price", change("149", "150"), ""},
		{"previously matching price", change("990000000", "990000001"), ""},
		{"matching region removed", change(`"US"`, `"CA"`), ""},
		{"default EUR drift", change(`"units":"5"`, `"units":"10"`), ""},
		{"default price", change(`"units":"6"`, `"units":"8"`), ""},
		{"removed defaults", pricedSubscription, ""},
		{"version", "", strings.Replace(sampleQuote, "2026/01", "2026/02", 1)},
		{"version disappeared", "", "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := regionEditFake{latest: tc.latest, latestQuote: tc.quote}.server(t)
			c := newTestClient(t, api)
			token := stageRegionEdit(t, c, api, regionEditArgs(t, "", "", mixedRegionChanges), true)
			res, err := runSetBasePlanRegions(t.Context(), c, SetBasePlanRegionsArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") {
				t.Fatalf("stale confirmation = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused stale token")
			}
		})
	}
}

func TestSetBasePlanRegionsFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"redirect", 307, "", ""},
		{"pending", 202, "echo", ""},
		{"partial", 206, "echo", ""},
		{"empty", 204, "", ""},
		{"ambiguous", 200, "{}", ""},
		{"unchanged", 200, subscriptionWithDefaults(), ""},
		{"wrong subscription", 200, strings.Replace(subscriptionWithDefaults(), "premium", "other", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := regionEditFake{patchStatus: tc.status, patchBody: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stageRegionEdit(t, c, api, regionEditArgs(t, "", "", disableIndia), true)
			res, err := runSetBasePlanRegions(t.Context(), c, SetBasePlanRegionsArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "monthly") {
				t.Fatalf("confirmation = %+v, err = %v", res, err)
			}
			checkRegionEdit(t, c, api, token, true, false)
		})
	}
}

func TestSetBasePlanRegionsGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := regionEditFake{}.server(t)
	c := newTestClient(t, api)
	args := regionEditArgs(t, "", "", disableIndia)
	token := stageRegionEdit(t, c, api, args, true)
	t.Setenv("PLAY_BLOCKED_OPS", "set_base_plan_regions")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runSetBasePlanRegions(t.Context(), c, args)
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

func TestSetBasePlanRegionsPriceGuard(t *testing.T) {
	isolateState(t)
	api := regionEditFake{}.server(t)
	c := newTestClient(t, api)
	args := regionEditArgs(t, "", "", mixedRegionChanges)
	token := stageRegionEdit(t, c, api, args, true)
	t.Setenv("PLAY_BLOCKED_OPS", "set_base_plan_prices")
	if res, err := runConfirm(t.Context(), c, token); err == nil || res.Applied || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked price confirmation = %+v, err = %v", res, err)
	}
	if res, err := runSetBasePlanRegions(t.Context(), c, args); err == nil || res.ConfirmToken != "" || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked price preview = %+v, err = %v", res, err)
	}
}
