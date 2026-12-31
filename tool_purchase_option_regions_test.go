package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	disableOptionIndia = `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"IN","availability":"NO_LONGER_AVAILABLE"}]}`
	mixedOptionChanges = `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"IN","availability":"NO_LONGER_AVAILABLE"},{"regionCode":"US","price":{"currencyCode":"USD","units":"3","nanos":990000000}}],"newRegionsConfig":{"usdPrice":{"currencyCode":"USD","units":"7","nanos":1}}}`
	unpricedDE         = `{"regionCode":"DE","availability":"NO_LONGER_AVAILABLE"}`
	pricedDE           = `{"regionCode":"DE","availability":"AVAILABLE","price":{"currencyCode":"EUR","units":"8","nanos":1}}`
)

func productWithDefaults() string {
	return strings.NewReplacer(`"newRegionsConfig":{`, `"newRegionsConfig":{"eurPrice":{"currencyCode":"EUR","units":"4"},"futureField":42,`, `"regionCode":"US","price"`, `"regionCode":"US","availability":"AVAILABLE","price"`, `"regionCode":"IN","price"`, `"regionCode":"IN","availability":"AVAILABLE","price"`).Replace(pricedProduct)
}

func optionEditArgs(t *testing.T, pkg, option, changes string) SetPurchaseOptionRegionsArgs {
	t.Helper()
	var args SetPurchaseOptionRegionsArgs
	input := `{"package_name":"` + pkg + `","product_id":"premium","purchase_option_id":"` + option + `","changes":` + changes + `}`
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		t.Fatal(err)
	}
	return args
}

type optionEditFake struct {
	pkg, parent, latest, quote, latestQuote string
	patchStatus                             int
	patchBody                               string
}

func (f optionEditFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.parent == "" {
		f.parent = productWithDefaults()
	}
	if f.quote == "" {
		f.quote = sampleQuote
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	path := replacePkg(offerProductPath)
	patchURI := strings.Replace(path, "oneTimeProducts", "onetimeproducts", 1) + "?regionsVersion.version=2022%2F02&updateMask=purchaseOptions"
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
				w.Header().Set("Location", "/other-product")
			}
			writeJSON(w, f.patchStatus, body)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageOptionEdit(t *testing.T, c *Client, api *fakePlayAPI, args SetPurchaseOptionRegionsArgs, quote bool, terms ...string) string {
	t.Helper()
	res, err := runSetPurchaseOptionRegions(t.Context(), c, args)
	seen := api.seen()
	reads := 1
	if quote {
		reads++
	}
	if err != nil || res.Applied || res.ConfirmToken == "" || len(seen) != reads || seen[0].Method != "GET" || (quote && seen[1].Method != "POST") {
		t.Fatalf("preview = %+v, err = %v, calls = %v", res, err, api.calls())
	}
	for _, want := range append(terms, "oneTimeProducts/premium/purchaseOptions/"+args.PurchaseOptionID, "2022/02", "hours", "global purchase option state stays unchanged") {
		if !strings.Contains(strings.ToLower(res.Preview), strings.ToLower(want)) {
			t.Fatalf("preview missing %q: %s", want, res.Preview)
		}
	}
	return res.ConfirmToken
}

func checkOptionEdit(t *testing.T, c *Client, api *fakePlayAPI, token string, quote, applied bool) {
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
	if item.Tool != "set_purchase_option_regions" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestSetPurchaseOptionRegionsFailure(t *testing.T) {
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
		{"unchanged", 200, productWithDefaults(), ""},
		{"wrong product", 200, strings.Replace(productWithDefaults(), "premium", "other", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := optionEditFake{patchStatus: tc.status, patchBody: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stageOptionEdit(t, c, api, optionEditArgs(t, "", "permanent", disableOptionIndia), false)
			res, err := runSetPurchaseOptionRegions(t.Context(), c, SetPurchaseOptionRegionsArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "permanent") {
				t.Fatalf("confirmation = %+v, err = %v", res, err)
			}
			checkOptionEdit(t, c, api, token, false, false)
		})
	}
}

func TestSetPurchaseOptionRegionsGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := optionEditFake{}.server(t)
	c := newTestClient(t, api)
	args := optionEditArgs(t, "", "permanent", disableOptionIndia)
	token := stageOptionEdit(t, c, api, args, false)
	t.Setenv("PLAY_BLOCKED_OPS", "set_purchase_option_regions")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 1 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runSetPurchaseOptionRegions(t.Context(), c, args)
	if err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.ConfirmToken != "" || res.Applied {
		t.Fatalf("blocked preview = %+v, err = %v", res, err)
	}
	t.Setenv("PLAY_BLOCKED_OPS", "")
	lock, err := acquirePriceLock(t.Context(), "product", "com.example.app", "premium")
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

func TestSetPurchaseOptionRegionsPriceGuard(t *testing.T) {
	isolateState(t)
	api := optionEditFake{}.server(t)
	c := newTestClient(t, api)
	args := optionEditArgs(t, "", "permanent", mixedOptionChanges)
	token := stageOptionEdit(t, c, api, args, false)
	t.Setenv("PLAY_BLOCKED_OPS", "set_product_prices")
	if res, err := runConfirm(t.Context(), c, token); err == nil || res.Applied || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked price confirmation = %+v, err = %v", res, err)
	}
	if res, err := runSetPurchaseOptionRegions(t.Context(), c, args); err == nil || res.ConfirmToken != "" || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked price preview = %+v, err = %v", res, err)
	}
}

func TestSetPurchaseOptionRegions(t *testing.T) {
	parent := productWithDefaults()
	latest := strings.NewReplacer("Premium", "Updated", "P30D", "P14D", "featured", "special", unpricedDE, pricedDE).Replace(parent)
	closeIndia := func(s string) string {
		return strings.Replace(s, `"regionCode":"IN","availability":"AVAILABLE"`, `"regionCode":"IN","availability":"NO_LONGER_AVAILABLE"`, 1)
	}
	expected := strings.Replace(closeIndia(latest), `"units":"5"`, `"units":"7","nanos":1`, 1)
	withoutDE := strings.Replace(parent, ",\n\t\t\t"+unpricedDE, "", 1)
	addDE := `{"regionalPricingAndAvailabilityConfigs":[` + pricedDE + `]}`
	withDE := strings.Replace(parent, unpricedDE, pricedDE, 1)
	closedUS := strings.Replace(parent, `"regionCode":"US","availability":"AVAILABLE"`, `"regionCode":"US","availability":"NO_LONGER_AVAILABLE"`, 1)
	updatedDefaults := strings.Replace(parent, `"units":"5"`, `"units":"12"`, 1)
	for _, tc := range []struct {
		name, pkg, option, parent, latest, changes, want string
		quote                                            bool
		terms                                            []string
	}{
		{"merge latest", "com.other.app", "permanent", parent, latest, mixedOptionChanges, expected, false, []string{"com.other.app", "IN: INR 149, AVAILABLE → INR 149, NO_LONGER_AVAILABLE", "USD 5 / EUR 4", "USD 7.000000001 / EUR 4"}},
		{"atomic price clears old nanos", "", "permanent", parent, "", `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","price":{"currencyCode":"USD","units":"4"}}]}`, strings.Replace(parent, `"units":"3","nanos":990000000`, `"units":"4","nanos":0`, 1), false, []string{"USD 3.99", "USD 4"}},
		{"preserve unrelated defaults", "", "permanent", parent, updatedDefaults, disableOptionIndia, closeIndia(updatedDefaults), false, nil},
		{"rent", "", "weekend", parent, "", disableOptionIndia, strings.Replace(parent, `"availability":"AVAILABLE","price":{"currencyCode":"INR","units":"49"`, `"availability":"NO_LONGER_AVAILABLE","price":{"currencyCode":"INR","units":"49"`, 1), false, []string{"rent", "INR 49"}},
		{"disable future markets", "", "permanent", parent, "", `{"newRegionsConfig":{"availability":"NO_LONGER_AVAILABLE"}}`, strings.Replace(parent, `"availability":"AVAILABLE"`, `"availability":"NO_LONGER_AVAILABLE"`, 1), false, []string{"USD 5", "EUR 4", "NO_LONGER_AVAILABLE"}},
		{"matching closed unpriced market", "", "permanent", parent, "", `{"regionalPricingAndAvailabilityConfigs":[` + unpricedDE + `,{"regionCode":"IN","availability":"NO_LONGER_AVAILABLE"}]}`, closeIndia(parent), false, []string{"DE: unpriced, NO_LONGER_AVAILABLE", "INR 149"}},
		{"already closed market", "", "permanent", closedUS, "", `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"NO_LONGER_AVAILABLE"},{"regionCode":"IN","availability":"NO_LONGER_AVAILABLE"}]}`, closeIndia(closedUS), false, []string{"INR 149", "USD 3.99"}},
		{"offers only", "", "permanent", parent, "", `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"IN","availability":"AVAILABLE_FOR_OFFERS_ONLY"}]}`, strings.Replace(parent, `"regionCode":"IN","availability":"AVAILABLE"`, `"regionCode":"IN","availability":"AVAILABLE_FOR_OFFERS_ONLY"`, 1), false, []string{"AVAILABLE_FOR_OFFERS_ONLY"}},
		{"defaults only", "", "permanent", parent, "", `{"newRegionsConfig":{"eurPrice":{"currencyCode":"EUR","units":"9","nanos":1}}}`, strings.Replace(parent, `"units":"4"`, `"units":"9","nanos":1`, 1), false, []string{"EUR 4", "EUR 9.000000001"}},
		{"new market", "", "permanent", withoutDE, "", addDE, withDE, true, []string{"DE", "EUR 8.000000001"}},
		{"unpriced market", "", "permanent", parent, "", addDE, withDE, true, []string{"DE", "EUR 8.000000001"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionEditFake{pkg: tc.pkg, parent: tc.parent, latest: tc.latest, patchStatus: 200, patchBody: "echo"}.server(t)
			c := newTestClient(t, api)
			token := stageOptionEdit(t, c, api, optionEditArgs(t, tc.pkg, tc.option, tc.changes), tc.quote, tc.terms...)
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "set_purchase_option_regions" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			checkOptionEdit(t, c, api, token, tc.quote, true)
			expected := tc.want
			if tc.pkg != "" {
				expected = strings.Replace(expected, "com.example.app", tc.pkg, 1)
			}
			seen := api.seen()
			var got, want map[string]any
			if err := json.Unmarshal([]byte(expected), &want); err != nil {
				t.Fatal(err)
			}
			delete(want, "listings")
			delete(want, "regionsVersion")
			delete(want, "taxAndComplianceSettings")
			if err := json.Unmarshal([]byte(seen[len(seen)-1].Body), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("patch = %v, want %v", got, want)
			}
		})
	}
}

func TestSetPurchaseOptionRegionsRejectsTarget(t *testing.T) {
	parent := productWithDefaults()
	change := func(from, to string) string { return strings.Replace(parent, from, to, 1) }
	for _, tc := range []struct{ name, parent, changes string }{
		{"no change", parent, `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"IN","availability":"AVAILABLE"}]}`},
		{"defaults match", parent, `{"newRegionsConfig":{"availability":"AVAILABLE"}}`},
		{"missing option", change("permanent", "weekly"), disableOptionIndia},
		{"duplicate option", change("weekend", "permanent"), disableOptionIndia},
		{"wrong app", change("com.example.app", "com.other.app"), disableOptionIndia},
		{"duplicate region", change(`"DE"`, `"IN"`), disableOptionIndia},
		{"unknown market", parent, `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"ZZ","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"5","nanos":0}}]}`},
		{"invalid second currency", parent, strings.Replace(mixedOptionChanges, "USD", "EUR", 1)},
		{"unpriced activation", parent, `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"DE","availability":"AVAILABLE"}]}`},
		{"wrong quote currency", parent, `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"DE","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"9","nanos":0}}]}`},
		{"incomplete new defaults", change("newRegionsConfig", "omitted"), `{"newRegionsConfig":{"availability":"AVAILABLE"}}`},
		{"missing version", change("regionsVersion", "missing"), disableOptionIndia},
		{"unreleased cannot be retired", change(`"regionCode":"IN","availability":"AVAILABLE"`, `"regionCode":"IN","availability":"AVAILABLE_IF_RELEASED"`), disableOptionIndia},
		{"new market cannot be retired", change(unpricedDE, `{"regionCode":"FR","availability":"AVAILABLE"}`), `{"regionalPricingAndAvailabilityConfigs":[` + unpricedDE + `]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionEditFake{parent: tc.parent}.server(t)
			res, err := runSetPurchaseOptionRegions(t.Context(), newTestClient(t, api), optionEditArgs(t, "", "permanent", tc.changes))
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("invalid preview = %+v, err = %v", res, err)
			}
		})
	}
}

func TestSetPurchaseOptionRegionsStale(t *testing.T) {
	parent := productWithDefaults()
	change := func(from, to string) string { return strings.Replace(parent, from, to, 1) }
	for _, tc := range []struct{ name, latest string }{
		{"option removed", change("permanent", "weekly")},
		{"kind", change("buyOption", "rentOption")},
		{"state", change("ACTIVE", "INACTIVE")},
		{"now matching", change(`"regionCode":"IN","availability":"AVAILABLE"`, `"regionCode":"IN","availability":"NO_LONGER_AVAILABLE"`)},
		{"target price", change("149", "150")},
		{"previously matching price", change("990000000", "990000001")},
		{"matching region removed", change(`"US"`, `"CA"`)},
		{"default EUR drift", change(`"units":"4"`, `"units":"10"`)},
		{"default price", change(`"units":"5"`, `"units":"8"`)},
		{"removed defaults", change("newRegionsConfig", "omitted")},
		{"version", change("2022/02", "2026/02")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionEditFake{latest: tc.latest}.server(t)
			c := newTestClient(t, api)
			token := stageOptionEdit(t, c, api, optionEditArgs(t, "", "permanent", mixedOptionChanges), false)
			res, err := runSetPurchaseOptionRegions(t.Context(), c, SetPurchaseOptionRegionsArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") {
				t.Fatalf("stale confirmation = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused stale token")
			}
		})
	}
}

func TestSetPurchaseOptionRegionsCurrencyRecheck(t *testing.T) {
	isolateState(t)
	api := optionEditFake{latestQuote: strings.Replace(sampleQuote, "EUR", "USD", 1)}.server(t)
	c := newTestClient(t, api)
	args := optionEditArgs(t, "", "permanent", `{"regionalPricingAndAvailabilityConfigs":[`+pricedDE+`]}`)
	token := stageOptionEdit(t, c, api, args, true)
	res, err := runConfirm(t.Context(), c, token)
	if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") || len(api.calls()) != 4 {
		t.Fatalf("currency changed: %+v, err = %v, calls = %v", res, err, api.calls())
	}
}
