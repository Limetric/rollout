package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const pricedProduct = `{
	"packageName":"com.example.app","productId":"premium","regionsVersion":{"version":"2022/02"},
	"listings":[{"languageCode":"en-US","title":"Premium"}],
	"taxAndComplianceSettings":{"isTokenizedDigitalAsset":false},
	"purchaseOptions":[
		{"purchaseOptionId":"permanent","state":"ACTIVE","buyOption":{"multiQuantityEnabled":true},
		 "offerTags":[{"tag":"featured"}],
		 "taxAndComplianceSettings":{"withdrawalRightType":"WITHDRAWAL_RIGHT_DIGITAL_CONTENT"},
		 "newRegionsConfig":{"usdPrice":{"currencyCode":"USD","units":"5"},"availability":"AVAILABLE"},
		 "regionalPricingAndAvailabilityConfigs":[
			{"regionCode":"IN","availability":"AVAILABLE","price":{"currencyCode":"INR","units":"149"}},
			{"regionCode":"US","price":{"currencyCode":"USD","units":"3","nanos":990000000}},
			{"regionCode":"DE","availability":"NO_LONGER_AVAILABLE"}]},
		{"purchaseOptionId":"weekend","state":"ACTIVE","rentOption":{"rentalPeriod":"P2D","expirationPeriod":"P30D"},
		 "regionalPricingAndAvailabilityConfigs":[
			{"regionCode":"IN","price":{"currencyCode":"INR","units":"49"}},
			{"regionCode":"US","price":{"currencyCode":"USD","units":"1"}}]}
	]}`

// Return the latest resource only on confirmation so a stale whole-array
// replacement would overwrite edits made between the two requests.
func productPriceAPI(t *testing.T, initial, latest string) *fakePlayAPI {
	t.Helper()
	var reads atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/missing"):
			writeJSON(w, 404, `{"error":{"code":404,"message":"product not found"}}`)
		case r.Method == http.MethodGet && reads.Add(1) == 1:
			writeJSON(w, 200, initial)
		default:
			writeJSON(w, 200, latest)
		}
	})
}

func TestSetProductPricesPreservesLatestOptions(t *testing.T) {
	for _, tc := range []struct {
		name, pkg, option string
		prices, summary   []string
		replace           *strings.Replacer
	}{
		{"buy", "", "permanent", []string{"IN:INR:199.000000001", "US:USD:3.99"},
			[]string{"buy", "IN: INR 149 → INR 199.000000001"},
			strings.NewReplacer(`"units":"149"`, `"units":"199","nanos":1`)},
		{"rent", "com.other.app", "weekend", []string{"IN:INR:99", "US:USD:1.99"},
			[]string{"rent", "IN: INR 49 → INR 99", "US: USD 1 → USD 1.99"},
			strings.NewReplacer(`"units":"49"`, `"units":"99","nanos":0`, `"units":"1"`, `"units":"1","nanos":990000000`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			pkg := tc.pkg
			if pkg == "" {
				pkg = "com.example.app"
			}
			initial := strings.Replace(pricedProduct, "com.example.app", pkg, 1)
			latest := strings.NewReplacer("featured", "special", "P30D", "P14D", `"availability":"AVAILABLE"`, `"availability":"NO_LONGER_AVAILABLE"`).Replace(initial)
			api := productPriceAPI(t, initial, latest)
			c := newTestClient(t, api)
			ctx := t.Context()
			res, err := runSetProductPrices(ctx, c, SetProductPricesArgs{PackageName: tc.pkg, ProductID: "premium", PurchaseOptionID: tc.option, Prices: tc.prices})
			root := "/androidpublisher/v3/applications/" + pkg
			get, patch := "GET "+root+"/oneTimeProducts/premium", "PATCH "+root+"/onetimeproducts/premium"
			if err != nil || res.Applied || res.ConfirmToken == "" || !reflect.DeepEqual(api.calls(), []string{get}) {
				t.Fatalf("preview = %+v, err = %v, calls = %v", res, err, api.calls())
			}
			for _, want := range append(tc.summary, pkg, "premium", tc.option, "2022/02", "directly to Play", "few hours") {
				if !strings.Contains(res.Preview, want) {
					t.Errorf("missing %q in preview %s", want, res.Preview)
				}
			}
			if tc.name == "buy" && strings.Contains(res.Preview, "USD") {
				t.Errorf("unchanged price in preview %s", res.Preview)
			}
			applied, err := runConfirm(ctx, c, res.ConfirmToken)
			if err != nil || !applied.Applied || applied.Tool != "set_product_prices" {
				t.Fatalf("confirm = %+v, err = %v", applied, err)
			}
			if _, err := runConfirm(ctx, c, res.ConfirmToken); err == nil {
				t.Fatal("accepted reused token")
			}
			if !reflect.DeepEqual(api.calls(), []string{get, get, patch}) {
				t.Fatalf("unexpected requests %v", api.calls())
			}
			requests := api.seen()
			query, err := url.ParseQuery(requests[2].Query)
			if err != nil || requests[0].Query != "" || requests[1].Query != "" || !reflect.DeepEqual(query, url.Values{"updateMask": {"purchaseOptions"}, "regionsVersion.version": {"2022/02"}}) {
				t.Fatalf("unexpected queries %v, err = %v", requests, err)
			}
			// Compare every field in both options. Top-level settings must stay
			// outside both the body and the update mask.
			var got, want map[string]any
			if err := json.Unmarshal([]byte(tc.replace.Replace(latest)), &want); err != nil {
				t.Fatal(err)
			}
			delete(want, "regionsVersion")
			delete(want, "listings")
			delete(want, "taxAndComplianceSettings")
			if err := json.Unmarshal([]byte(requests[2].Body), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("patch = %v, want %v", got, want)
			}
			lines, err := readAuditLog()
			if err != nil || len(lines) != 1 || !strings.Contains(lines[0], `"applied":true`) || !strings.Contains(lines[0], "set_product_prices") {
				t.Errorf("audit = %v, err = %v", lines, err)
			}
		})
	}
}

func TestSetProductPricesRejectsInvalidOrUnchangedRequests(t *testing.T) {
	isolateState(t)
	api := productPriceAPI(t, pricedProduct, pricedProduct)
	c := newTestClient(t, api)
	for _, tc := range []struct {
		name, product, option string
		prices                []string
	}{
		{"missing product", "", "permanent", []string{"IN:INR:199"}},
		{"unknown product", "missing", "permanent", []string{"IN:INR:199"}},
		{"missing option", "premium", "", []string{"IN:INR:199"}},
		{"unknown option", "premium", "other", []string{"IN:INR:199"}},
		{"no prices", "premium", "permanent", nil},
		{"unknown region", "premium", "permanent", []string{"IN:INR:199", "CA:CAD:2"}},
		{"missing price", "premium", "permanent", []string{"IN:INR:199", "DE:EUR:2"}},
		{"currency mismatch", "premium", "permanent", []string{"IN:USD:199"}},
		{"duplicate", "premium", "permanent", []string{"IN:INR:199", "IN:INR:299"}},
		{"malformed", "premium", "permanent", []string{"IN:INR:1e2"}},
		{"zero", "premium", "permanent", []string{"IN:INR:0.00"}},
		{"negative", "premium", "permanent", []string{"IN:INR:-1"}},
		{"precision", "premium", "permanent", []string{"IN:INR:1.1234567890"}},
		{"overflow", "premium", "permanent", []string{"IN:INR:9223372036854775808"}},
		{"unchanged", "premium", "permanent", []string{"IN:INR:149.00", "US:USD:3.990"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := runSetProductPrices(t.Context(), c, SetProductPricesArgs{ProductID: tc.product, PurchaseOptionID: tc.option, Prices: tc.prices})
			if err == nil || res.ConfirmToken != "" || res.Applied {
				t.Fatalf("expected rejection, got %+v, err = %v", res, err)
			}
			if tc.name == "unchanged" && !strings.Contains(err.Error(), "already match") {
				t.Errorf("expected no-op, got %v", err)
			}
		})
	}
	for _, req := range api.seen() {
		if req.Method != http.MethodGet {
			t.Errorf("unexpected write %v", req)
		}
	}
}

func previewProductPrice(t *testing.T, c *Client, option string) string {
	t.Helper()
	res, err := runSetProductPrices(t.Context(), c, SetProductPricesArgs{ProductID: "premium", PurchaseOptionID: option, Prices: []string{"IN:INR:199", "US:USD:3.99"}})
	if err != nil || res.ConfirmToken == "" {
		t.Fatalf("preview = %+v, err = %v", res, err)
	}
	return res.ConfirmToken
}

func TestSetProductPricesStale(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"option disappeared", "permanent", "another"},
		{"kind changed", "buyOption", "rentOption"},
		{"kind missing", "buyOption", "unknownOption"},
		{"price removed", `"price":`, `"missing":`},
		{"price changed", `"149"`, `"150"`},
		{"currency changed", "INR", "CAD"},
		{"previously matching price changed", "990000000", "980000000"},
		{"region disappeared", `"US"`, `"CA"`},
		{"version changed", "2022/02", "2026/01"},
		{"version unavailable", "regionsVersion", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := productPriceAPI(t, pricedProduct, strings.Replace(pricedProduct, tc.from, tc.to, 1))
			c := newTestClient(t, api)
			token := previewProductPrice(t, c, "permanent")
			res, err := runSetProductPrices(t.Context(), c, SetProductPricesArgs{Confirm: token})
			if err == nil || !strings.Contains(err.Error(), "preview") || res.Applied || len(api.calls()) != 2 || api.seen()[1].Method != http.MethodGet {
				t.Fatalf("expected stale rejection before PATCH, got %+v, err = %v, calls = %v", res, err, api.calls())
			}
		})
	}
}

func TestSetProductPricesRequiresProductVersion(t *testing.T) {
	isolateState(t)
	api := productPriceAPI(t, strings.Replace(pricedProduct, "regionsVersion", "missing", 1), pricedProduct)
	c := newTestClient(t, api)
	res, err := runSetProductPrices(t.Context(), c, SetProductPricesArgs{ProductID: "premium", PurchaseOptionID: "permanent", Prices: []string{"IN:INR:199"}})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "version") || res.ConfirmToken != "" || len(api.calls()) != 1 {
		t.Fatalf("expected missing version rejection, got %+v, err = %v, calls = %v", res, err, api.calls())
	}
}

func TestSetProductPricesBlockedThenRejectedByPlay(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, 200, pricedProduct)
			return
		}
		writeJSON(w, 400, `{"error":{"code":400,"message":"invalid local price"}}`)
	})
	c := newTestClient(t, api)
	token := previewProductPrice(t, c, "permanent")
	t.Setenv("PLAY_BLOCKED_OPS", "set_product_prices")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 1 {
		t.Fatalf("expected blocked confirm, got %v, calls = %v", err, api.calls())
	}
	t.Setenv("PLAY_BLOCKED_OPS", "")
	res, err := runSetProductPrices(t.Context(), c, SetProductPricesArgs{Confirm: token})
	if err == nil || !strings.Contains(err.Error(), "invalid local price") || res.Applied || len(api.calls()) != 3 || api.seen()[2].Method != http.MethodPatch {
		t.Fatalf("expected failed PATCH, got %+v, err = %v, calls = %v", res, err, api.calls())
	}
	lines, err := readAuditLog()
	if err != nil || len(lines) != 1 || !strings.Contains(lines[0], `"applied":false`) || !strings.Contains(lines[0], "invalid local price") {
		t.Errorf("audit = %v, err = %v", lines, err)
	}
}

func TestSetProductPricesSerializesDifferentOptions(t *testing.T) {
	isolateState(t)
	started, release := make(chan struct{}, 1), make(chan struct{})
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			started <- struct{}{}
			<-release
		}
		writeJSON(w, 200, pricedProduct)
	})
	buy, rent := newTestClient(t, api), newTestClient(t, api)
	buyToken := previewProductPrice(t, buy, "permanent")
	rentToken := previewProductPrice(t, rent, "weekend")
	done := make(chan error, 1)
	go func() {
		_, err := runConfirm(t.Context(), buy, buyToken)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		close(release)
		t.Fatalf("buy exited before PATCH: %v", err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("buy never reached PATCH")
	}
	// The buy PATCH replaces both options. A concurrent rent confirmation
	// must wait before its GET, otherwise it could undo the buy price.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := runConfirm(ctx, rent, rentToken)
	close(release)
	if buyErr := <-done; buyErr != nil {
		t.Fatal(buyErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != 4 {
		t.Fatalf("expected rent to wait before GET, got %v, calls = %v", err, api.calls())
	}
}
