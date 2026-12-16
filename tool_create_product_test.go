package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	newProductListings = `"listings":[{"languageCode":"en-US","title":"Gold","description":"Premium access"},{"languageCode":"fr-FR","title":"Achat","description":"Accès complet"}]`
	newProductBuy      = `{"purchaseOptionId":"permanent","buyOption":{"legacyCompatible":true},"offerTags":[{"tag":"child"}],` + initialOptionMarkets + `,"newRegionsConfig":{"availability":"AVAILABLE","usdPrice":{"currencyCode":"USD","units":"5","nanos":1},"eurPrice":{"currencyCode":"EUR","units":"4","nanos":1}}}`
	newProductRent     = `{"purchaseOptionId":"rental","rentOption":{"rentalPeriod":"P30D","expirationPeriod":"P2D"},` + initialOptionMarkets + `}`
	newProductJSON     = `{` + newProductListings + `,
 "offerTags":[{"tag":"featured"}],
 "restrictedPaymentCountries":{"regionCodes":["CA"]},
 "taxAndComplianceSettings":{"regionalTaxConfigs":[{"regionCode":"DE","taxTier":"TAX_TIER_NEWS_1"}]},
 "purchaseOptions":[` + newProductBuy + `,` + newProductRent + `]}`
	newProductMask         = "listings,offerTags,purchaseOptions,restrictedPaymentCountries,taxAndComplianceSettings"
	missingProductResponse = `{"error":{"code":404,"status":"NOT_FOUND","message":"One-time product not found"}}`
)

func newProductArgs(t *testing.T, input string) CreateProductArgs {
	t.Helper()
	var product createProductInput
	if err := json.Unmarshal([]byte(input), &product); err != nil {
		t.Fatal(err)
	}
	return CreateProductArgs{ProductID: "premium", Product: &product}
}

func createProductBody(input string) string {
	return `{"packageName":"com.example.app","productId":"premium",` + input[1:]
}

func createdProductResponse(input string) string {
	return `{"regionsVersion":{"version":"2026/01"},` + strings.ReplaceAll(createProductBody(input)[1:], `"purchaseOptionId":`, `"state":"DRAFT","purchaseOptionId":`)
}

type createProductFake struct {
	pkg, quote, latestQuote, getBody, patchBody string
	getStatus, patchStatus                      int
	appears                                     bool
}

func (f createProductFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	replace := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	if f.quote == "" {
		f.quote = sampleQuote
	}
	if f.getStatus == 0 {
		f.getStatus, f.getBody = 404, missingProductResponse
	}
	if f.patchStatus == 0 {
		f.patchStatus = 200
	}
	if f.patchBody == "" {
		f.patchBody = createdProductResponse(newProductJSON)
	}
	var reads, quotes atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.RequestURI == replace(migrationQuotePath):
			body, err := io.ReadAll(r.Body)
			if err != nil || strings.TrimSpace(string(body)) != `{"price":{"currencyCode":"USD","units":"1","nanos":0}}` {
				t.Errorf("quote body %s, error %v", body, err)
			}
			quote := f.quote
			if quotes.Add(1) > 1 && f.latestQuote != "" {
				quote = f.latestQuote
			}
			writeJSON(w, 200, quote)
		case r.Method == "GET" && r.RequestURI == replace(offerProductPath) && r.ContentLength == 0:
			if reads.Add(1) > 1 && f.appears {
				writeJSON(w, 200, replace(editableOneTimeProduct))
				return
			}
			writeJSON(w, f.getStatus, replace(f.getBody))
		case r.Method == "PATCH" && r.URL.Path == replace(oneTimeProductUpdatePath) && reads.Load() == 2 && quotes.Load() == 2:
			writeJSON(w, f.patchStatus, replace(f.patchBody))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageNewProduct(t *testing.T, c *Client, api *fakePlayAPI, args CreateProductArgs) WriteResult {
	t.Helper()
	pkg := args.PackageName
	if pkg == "" {
		pkg = "com.example.app"
	}
	res, err := runCreateProduct(t.Context(), c, args)
	want := []string{"POST " + migrationQuotePath, "GET " + offerProductPath}
	for i, s := range want {
		want[i] = strings.Replace(s, "com.example.app", pkg, 1)
	}
	if err != nil || res.Applied || res.ConfirmToken == "" || !reflect.DeepEqual(api.calls(), want) {
		t.Fatalf("preview = %+v, error %v, calls %v", res, err, api.calls())
	}
	return res
}

func TestCreateProduct(t *testing.T) {
	for _, tc := range []struct {
		name, pkg, input, mask string
		terms                  []string
	}{
		{"full", "com.other.app", newProductJSON, newProductMask, []string{"permanent", "child", "rental", "P30D", "P2D", "featured", "CA", "DE", "TAX_TIER_NEWS_1", "EUR"}},
		{"minimal", "", `{` + newProductListings + `,"purchaseOptions":[` + newProductRent + `]}`, "listings,purchaseOptions", []string{"rental"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := createProductFake{pkg: tc.pkg, patchBody: createdProductResponse(tc.input)}.server(t)
			c := newTestClient(t, api)
			args := newProductArgs(t, tc.input)
			args.PackageName = tc.pkg
			pkg := tc.pkg
			if pkg == "" {
				pkg = "com.example.app"
			}
			preview := stageNewProduct(t, c, api, args)
			for _, term := range append(tc.terms, pkg, "premium", "2026/01", "Gold", "Accès complet", "INR", "USD", "AVAILABLE", "hours", "external") {
				if !strings.Contains(strings.ToLower(preview.Preview), strings.ToLower(term)) {
					t.Errorf("missing %q in %s", term, preview.Preview)
				}
			}
			*args.Product = createProductInput{}
			res, err := runConfirm(t.Context(), c, preview.ConfirmToken)
			calls := api.calls()
			if len(calls) != 5 || !reflect.DeepEqual(calls[:2], calls[2:4]) {
				t.Fatalf("calls %v, error %v", calls, err)
			}
			req := api.seen()[4]
			uri := strings.Replace(oneTimeProductUpdatePath, "com.example.app", pkg, 1) + "?allowMissing=true&regionsVersion.version=2026%2F01&updateMask=" + url.QueryEscape(tc.mask)
			if req.Method != "PATCH" || req.RequestURI != uri {
				t.Fatalf("unexpected %s %s", req.Method, req.RequestURI)
			}
			got, ok := decodeRow([]byte(req.Body))
			expected, _ := decodeRow([]byte(strings.Replace(createProductBody(tc.input), "com.example.app", pkg, 1)))
			if !ok || !reflect.DeepEqual(got, expected) {
				t.Errorf("body %s, want %+v", req.Body, expected)
			}
			if err != nil || !res.Applied || res.Tool != "create_product" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, error %v", res, err)
			}
			for _, term := range []string{pkg, "premium", "rental DRAFT", "hours"} {
				if !strings.Contains(res.Detail, term) {
					t.Errorf("missing %q in %s", term, res.Detail)
				}
			}
			if tc.name == "full" && !strings.Contains(res.Detail, "permanent DRAFT") {
				t.Errorf("missing buy state in %s", res.Detail)
			}
			checkPurchaseOptionAudit(t, c, preview.ConfirmToken, "create_product", true)
		})
	}
}

func TestCreateProductRejectsUnsafePreview(t *testing.T) {
	for _, tc := range []struct {
		name string
		fake createProductFake
	}{
		{"exists", createProductFake{getStatus: 200, getBody: editableOneTimeProduct}},
		{"permission", createProductFake{getStatus: 403, getBody: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"permission denied"}}`}},
		{"wrong resource", createProductFake{getStatus: 404, getBody: strings.Replace(missingProductResponse, "One-time product", "Application", 1)}},
		{"malformed", createProductFake{getStatus: 404, getBody: "not found"}},
		{"ambiguous", createProductFake{getStatus: 404, getBody: `{}`}},
		{"wrong status", createProductFake{getStatus: 404, getBody: strings.Replace(missingProductResponse, "NOT_FOUND", "PERMISSION_DENIED", 1)}},
		{"missing version", createProductFake{quote: strings.Replace(sampleQuote, `"version":"2026/01"`, "", 1)}},
		{"wrong currency", createProductFake{quote: strings.ReplaceAll(sampleQuote, "INR", "USD")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			res, err := runCreateProduct(t.Context(), newTestClient(t, api), newProductArgs(t, newProductJSON))
			if err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) > 2 {
				t.Fatalf("preview = %+v, error %v, calls %v", res, err, api.calls())
			}
		})
	}
}

func TestCreateProductDrift(t *testing.T) {
	for _, tc := range []struct {
		name string
		fake createProductFake
	}{
		{"appeared", createProductFake{appears: true}},
		{"version", createProductFake{latestQuote: strings.Replace(sampleQuote, "2026/01", "2026/02", 1)}},
		{"currency", createProductFake{latestQuote: strings.ReplaceAll(sampleQuote, "INR", "USD")}},
		{"region", createProductFake{latestQuote: strings.Replace(sampleQuote, `"IN":`, `"NZ":`, 1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			c := newTestClient(t, api)
			token := stageNewProduct(t, c, api, newProductArgs(t, newProductJSON)).ConfirmToken
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || res.Applied || len(api.calls()) < 3 || api.sawCall("PATCH", oneTimeProductUpdatePath) {
				t.Fatalf("confirm = %+v, error %v, calls %v", res, err, api.calls())
			}
			checkPurchaseOptionAudit(t, c, token, "create_product", false)
		})
	}
}

func TestCreateProductSubmissionFailures(t *testing.T) {
	response := createdProductResponse(newProductJSON)
	changed := func(old, new string) string {
		t.Helper()
		if !strings.Contains(response, old) {
			t.Fatal(old)
		}
		return strings.Replace(response, old, new, 1)
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"unavailable", 503, `{"error":{"code":503,"message":"try again later"}}`},
		{"conflict", 409, `{"error":{"code":409,"message":"already exists"}}`},
		{"empty", 200, `{}`},
		{"wrong product", 200, changed("premium", "other")},
		{"wrong package", 200, changed("com.example.app", "com.other.app")},
		{"wrong version", 200, changed("2026/01", "2026/02")},
		{"missing version", 200, changed(`"regionsVersion":{"version":"2026/01"},`, "")},
		{"missing option", 200, createdProductResponse(strings.Replace(newProductJSON, ","+newProductRent, "", 1))},
		{"active option", 200, changed("DRAFT", "ACTIVE")},
		{"missing state", 200, changed(`"state":"DRAFT",`, "")},
		{"wrong price", 200, changed(`"units":"49"`, `"units":"50"`)},
		{"wrong title", 200, changed("Gold", "Bronze")},
		{"wrong tags", 200, changed("featured", "discount")},
		{"wrong payment countries", 200, changed(`"CA"`, `"NZ"`)},
		{"wrong tax", 200, changed("TAX_TIER_NEWS_1", "TAX_TIER_NEWS_2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := createProductFake{patchStatus: tc.status, patchBody: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stageNewProduct(t, c, api, newProductArgs(t, newProductJSON)).ConfirmToken
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || res.Applied || len(api.calls()) != 5 || !api.sawCall("PATCH", oneTimeProductUpdatePath) || !strings.Contains(err.Error(), "premium") {
				t.Fatalf("confirm = %+v, error %v, calls %v", res, err, api.calls())
			}
			checkPurchaseOptionAudit(t, c, token, "create_product", false)
		})
	}
}

func TestCreateProductGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := createProductFake{}.server(t)
	c := newTestClient(t, api)
	args := newProductArgs(t, newProductJSON)
	token := stageNewProduct(t, c, api, args).ConfirmToken
	for _, conflict := range []CreateProductArgs{{Confirm: token, ProductID: "other"}, {Confirm: token, PackageName: "com.other.app"}} {
		if res, err := runCreateProduct(t.Context(), c, conflict); err == nil || res.Applied || len(api.calls()) != 2 {
			t.Fatalf("conflicting target = %+v, error %v", res, err)
		}
	}
	t.Setenv("PLAY_BLOCKED_OPS", "create_product")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls %v", err, api.calls())
	}
	if res, err := runCreateProduct(t.Context(), c, args); err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.Applied || res.ConfirmToken != "" {
		t.Fatalf("blocked preview = %+v, error %v", res, err)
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
		t.Fatalf("expected lock wait before reread, got %v, calls %v", err, api.calls())
	}
}

func TestCreateProductRejectsInvalidTargetsLocally(t *testing.T) {
	isolateState(t)
	api := createProductFake{}.server(t)
	c := newTestClient(t, api)
	valid := newProductArgs(t, newProductJSON)
	for _, args := range []CreateProductArgs{
		{ProductID: "premium"},
		{Product: valid.Product},
		{Product: valid.Product, ProductID: "bad/path"},
		{Product: valid.Product, ProductID: "android.test.sku"},
		{Product: valid.Product, ProductID: "premium", PackageName: "bad/path"},
		newProductArgs(t, strings.Replace(newProductJSON, `"rental"`, `"permanent"`, 1)),
	} {
		if res, err := runCreateProduct(t.Context(), c, args); err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) != 0 {
			t.Fatalf("invalid target preview = %+v, error %v, calls %v", res, err, api.calls())
		}
	}
}

func TestCreateProductLegacyDefault(t *testing.T) {
	const buy = `{"purchaseOptionId":"permanent","buyOption":{"multiQuantityEnabled":false},"regionalPricingAndAvailabilityConfigs":[{"regionCode":"DE","availability":"AVAILABLE","price":{"currencyCode":"EUR","units":"4","nanos":490000000}}]}`
	withLegacy := func(option, flag string) string {
		if flag == "" {
			return option
		}
		return strings.Replace(option, `"buyOption":{`, `"buyOption":{"legacyCompatible":`+flag+",", 1)
	}
	other := strings.Replace(buy, "permanent", "second", 1)
	product := func(options string) string { return "{" + newProductListings + `,"purchaseOptions":[` + options + "]}" }
	for _, tc := range []struct{ name, input, returned, detail string }{
		{"unset returned false", buy, withLegacy(buy, "false"), "permanent DRAFT (legacyCompatible=false)"},
		{"unset omitted", buy, buy, "permanent DRAFT (legacyCompatible=false)"},
		{"unset returned true", buy, withLegacy(buy, "true"), "permanent DRAFT (legacyCompatible=true)"},
		{"rental first", newProductRent + "," + buy, withLegacy(buy, "true") + "," + newProductRent, "permanent DRAFT (legacyCompatible=true)"},
		{"explicit false", withLegacy(buy, "false"), withLegacy(buy, "true"), ""},
		{"explicit true", withLegacy(buy, "true"), buy, ""},
		{"false omitted", withLegacy(buy, "false"), buy, "permanent DRAFT (legacyCompatible=false)"},
		{"wrong option", buy + "," + other, buy + "," + withLegacy(other, "true"), ""},
		{"two legacy options", buy + "," + withLegacy(other, "true"), withLegacy(buy, "true") + "," + withLegacy(other, "true"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := createProductFake{patchBody: createdProductResponse(product(tc.returned))}.server(t)
			c := newTestClient(t, api)
			preview := stageNewProduct(t, c, api, newProductArgs(t, product(tc.input)))
			if strings.HasPrefix(tc.name, "unset") && (!strings.Contains(preview.Preview, "legacyCompatible is unset for the first buy option (permanent)") || !strings.Contains(preview.Preview, "Set legacyCompatible=true explicitly")) {
				t.Fatal(preview.Preview)
			}
			res, err := runConfirm(t.Context(), c, preview.ConfirmToken)
			if strings.HasPrefix(tc.name, "unset") && strings.Contains(api.seen()[4].Body, "legacyCompatible") {
				t.Fatal("PATCH supplied an omitted legacy flag")
			}
			success := tc.detail != ""
			if (err == nil) != success || res.Applied != success || !strings.Contains(res.Detail, tc.detail) {
				t.Fatalf("confirmation = %+v, error %v", res, err)
			}
			checkPurchaseOptionAudit(t, c, preview.ConfirmToken, "create_product", success)
		})
	}
}
