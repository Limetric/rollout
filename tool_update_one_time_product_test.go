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

const editableOneTimeProduct = `{
 "packageName":"com.example.app","productId":"premium","regionsVersion":{"version":"2026/01"},
 "listings":[
   {"languageCode":"en-US","title":"Premium","description":"Original","future":12},
   {"languageCode":"fr-FR","title":"Achat","description":"Accès complet"}],
 "offerTags":[{"tag":"vip"},{"tag":"special"}],
 "restrictedPaymentCountries":{"regionCodes":["US","CA"]},
 "taxAndComplianceSettings":{
   "isTokenizedDigitalAsset":true,"futureTaxSetting":3,
   "regionalTaxConfigs":[{"regionCode":"US","eligibleForStreamingServiceTaxRate":true,"extra":42},{"regionCode":"DE","taxTier":"TAX_TIER_NEWS_1"}],
   "regionalProductAgeRatingInfos":[{"regionCode":"US","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_THIRTEEN_AND_ABOVE"}]},
 "purchaseOptions":[{"purchaseOptionId":"buy-now","state":"ACTIVE","buyOption":{},"offerTags":[{"tag":"child"}]}],
 "unknown":123
}`
const oneTimeProductTitleChange = `{"listings":[{"languageCode":"en-US","title":"Gold"}]}`
const oneTimeProductUpdatePath = "/androidpublisher/v3/applications/com.example.app/onetimeproducts/premium"

func oneTimeProductUpdateArgs(t *testing.T, input string) UpdateOneTimeProductArgs {
	t.Helper()
	var changes oneTimeProductChanges
	if err := json.Unmarshal([]byte(input), &changes); err != nil {
		t.Fatal(err)
	}
	return UpdateOneTimeProductArgs{ProductID: "premium", Changes: &changes}
}

type oneTimeProductUpdateFake struct {
	pkg, initial, latest   string
	getStatus, patchStatus int
	afterPatch             string
	patchBody              string
}

func (f oneTimeProductUpdateFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.initial == "" {
		f.initial = editableOneTimeProduct
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	var reads atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.RequestURI == replacePkg(offerProductPath) && r.ContentLength == 0:
			if f.getStatus != 0 {
				writeJSON(w, f.getStatus, `{"error":{"code":404,"message":"product not found"}}`)
				return
			}
			body := f.initial
			if reads.Add(1) > 1 && f.latest != "" {
				body = f.latest
			}
			if reads.Load() == 3 && f.afterPatch != "" {
				body = f.afterPatch
			}
			writeJSON(w, 200, replacePkg(body))
		case r.Method == "PATCH" && r.URL.Path == replacePkg(oneTimeProductUpdatePath) && reads.Load() == 2:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			if f.patchBody != "" {
				body = []byte(f.patchBody)
			}
			status := f.patchStatus
			if status == 0 {
				status = 200
			}
			writeJSON(w, status, string(body))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageOneTimeProductUpdate(t *testing.T, c *Client, args UpdateOneTimeProductArgs, terms ...string) string {
	t.Helper()
	res, err := runUpdateOneTimeProduct(t.Context(), c, args)
	if err != nil || res.Applied || res.ConfirmToken == "" {
		t.Fatalf("preview = %+v, error %v", res, err)
	}
	for _, term := range append(terms, "onetimeproducts/premium", "hours") {
		if !strings.Contains(strings.ToLower(res.Preview), strings.ToLower(term)) {
			t.Errorf("missing %q in preview %s", term, res.Preview)
		}
	}
	return res.ConfirmToken
}

func checkOneTimeProductUpdateAudit(t *testing.T, c *Client, token string, success bool) {
	t.Helper()
	if _, err := runConfirm(t.Context(), c, token); err == nil {
		t.Fatal("reused token accepted")
	}
	lines, err := readAuditLog()
	if err != nil || len(lines) != 1 {
		t.Fatalf("audit %v, error %v", lines, err)
	}
	var item struct {
		Tool, Token, Error string
		Applied            *bool
	}
	if err := json.Unmarshal([]byte(lines[0]), &item); err != nil {
		t.Fatal(err)
	}
	if item.Tool != "update_one_time_product" || item.Token != token || item.Applied == nil || *item.Applied != success || (item.Error == "") != success {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestUpdateOneTimeProductPreservesLatestFields(t *testing.T) {
	isolateState(t)
	latest := strings.NewReplacer("Original", "Edited separately", "Achat", "Nouveau", "ACTIVE", "INACTIVE", `"extra":42`, `"extra":43`).Replace(editableOneTimeProduct)
	api := oneTimeProductUpdateFake{latest: latest}.server(t)
	c := newTestClient(t, api)
	args := oneTimeProductUpdateArgs(t, `{
 "listings":[{"languageCode":"en-US","title":"Gold"}],
 "offerTags":[{"tag":"summer"}],
 "restrictedPaymentCountries":{"regionCodes":[]},
 "taxAndComplianceSettings":{
 "isTokenizedDigitalAsset":false,
 "regionalTaxConfigs":[{"regionCode":"US","eligibleForStreamingServiceTaxRate":false}],
 "regionalProductAgeRatingInfos":[{"regionCode":"US","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_EVERYONE"}]}}`)
	token := stageOneTimeProductUpdate(t, c, args, "en-US", "Premium", "Gold", "vip", "special", "summer", "US", "CA", "false", "PRODUCT_AGE_RATING_TIER_EVERYONE")
	if !reflect.DeepEqual(api.calls(), []string{"GET " + offerProductPath}) {
		t.Fatal(api.calls())
	}
	res, err := runConfirm(t.Context(), c, token)
	if err != nil || !res.Applied || res.Tool != "update_one_time_product" || res.EditID != "" || res.ConfirmToken != "" {
		t.Fatalf("confirm = %+v, error %v", res, err)
	}
	checkOneTimeProductUpdateAudit(t, c, token, true)
	if !reflect.DeepEqual(api.calls(), []string{"GET " + offerProductPath, "GET " + offerProductPath, "PATCH " + oneTimeProductUpdatePath}) {
		t.Fatal(api.calls())
	}
	checkCataloguePatch(t, api.seen()[2], oneTimeProductUpdatePath, "2026/01", "listings,offerTags,restrictedPaymentCountries,taxAndComplianceSettings", `{
 "packageName":"com.example.app","productId":"premium",
 "listings":[
 {"languageCode":"en-US","title":"Gold","description":"Edited separately","future":12},
 {"languageCode":"fr-FR","title":"Nouveau","description":"Accès complet"}],
 "offerTags":[{"tag":"summer"}],
 "restrictedPaymentCountries":{"regionCodes":[]},
 "taxAndComplianceSettings":{
 "isTokenizedDigitalAsset":false,"futureTaxSetting":3,
 "regionalTaxConfigs":[{"regionCode":"US","eligibleForStreamingServiceTaxRate":false,"extra":43},{"regionCode":"DE","taxTier":"TAX_TIER_NEWS_1"}],
 "regionalProductAgeRatingInfos":[{"regionCode":"US","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_EVERYONE"}]}}`)
}

func TestUpdateOneTimeProductClearsTagsAndReplacesLocale(t *testing.T) {
	isolateState(t)
	const pkg = "com.other.app"
	// Play may omit cleared tags and reorder localized listings.
	after := strings.NewReplacer(`{"languageCode":"fr-FR","title":"Achat","description":"Accès complet"}`, `{"languageCode":"it-IT","title":"Acquisto","description":"Accesso completo"}`, `"offerTags":[{"tag":"vip"},{"tag":"special"}],`, "").Replace(editableOneTimeProduct)
	api := oneTimeProductUpdateFake{pkg: pkg, afterPatch: after, patchBody: `{
 "packageName":"com.other.app","productId":"premium",
 "regionsVersion":{"version":"2026/01"},
 "purchaseOptions":[{"purchaseOptionId":"buy-now","state":"ACTIVE","buyOption":{},"offerTags":[{"tag":"child"}]}],
 "listings":[{"languageCode":"it-IT","title":"Acquisto","description":"Accesso completo"},
 {"languageCode":"en-US","title":"Premium","description":"Original","future":12}]}`}.server(t)
	c := newTestClient(t, api)
	args := oneTimeProductUpdateArgs(t, `{"removeListings":["fr-FR"],"listings":[{"languageCode":"it-IT","title":"Acquisto","description":"Accesso completo"}],"offerTags":[],"taxAndComplianceSettings":{"isTokenizedDigitalAsset":true}}`)
	args.PackageName = pkg
	token := stageOneTimeProductUpdate(t, c, args, pkg, "fr-FR", "Achat", "it-IT", "Acquisto", "vip", "special")
	res, err := runUpdateOneTimeProduct(t.Context(), c, UpdateOneTimeProductArgs{Confirm: token})
	get := "GET " + strings.Replace(offerProductPath, "com.example.app", pkg, 1)
	patch := strings.Replace(oneTimeProductUpdatePath, "com.example.app", pkg, 1)
	if err != nil || !res.Applied || !reflect.DeepEqual(api.calls(), []string{get, get, "PATCH " + patch, get}) {
		t.Fatalf("confirm = %+v, error %v, requests %v", res, err, api.calls())
	}
	checkCataloguePatch(t, api.seen()[2], patch, "2026/01", "listings,offerTags", `{
 "packageName":"com.other.app","productId":"premium",
 "listings":[{"languageCode":"en-US","title":"Premium","description":"Original","future":12},
 {"languageCode":"it-IT","title":"Acquisto","description":"Accesso completo"}],
 "offerTags":[]}`)
}

func TestUpdateOneTimeProductRejectsUnusableTargets(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		status      int
	}{
		{"not found", oneTimeProductTitleChange, 404},
		{"unchanged", `{"listings":[{"languageCode":"en-US","title":"Premium"}]}`, 0},
		{"same country set", `{"restrictedPaymentCountries":{"regionCodes":["CA","US"]}}`, 0},
		{"remove all listings", `{"removeListings":["en-US","fr-FR"]}`, 0},
		{"new locale missing description", `{"listings":[{"languageCode":"it-IT","title":"Acquisto"}]}`, 0},
		{"same tags", `{"offerTags":[{"tag":"special"},{"tag":"vip"}]}`, 0},
		{"remove missing locale", `{"removeListings":["it-IT"]}`, 0},
		{"new locale missing title", `{"listings":[{"languageCode":"it-IT","description":"Test"}]}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := oneTimeProductUpdateFake{getStatus: tc.status}.server(t)
			c := newTestClient(t, api)
			res, err := runUpdateOneTimeProduct(t.Context(), c, oneTimeProductUpdateArgs(t, tc.input))
			if err == nil || res.Applied || res.ConfirmToken != "" || api.sawCall("PATCH", oneTimeProductUpdatePath) {
				t.Fatalf("preview = %+v, error %v, requests %v", res, err, api.calls())
			}
			if tc.status == 404 && (!strings.Contains(err.Error(), "premium") || !strings.Contains(err.Error(), "not found")) {
				t.Error(err)
			}
		})
	}
}

func TestUpdateOneTimeProductRejectsDrift(t *testing.T) {
	const removeFR = `{"removeListings":["fr-FR"]}`
	changed := func(old, new string) oneTimeProductUpdateFake {
		return oneTimeProductUpdateFake{latest: strings.Replace(editableOneTimeProduct, old, new, 1)}
	}
	for _, tc := range []struct {
		name, input string
		fake        oneTimeProductUpdateFake
	}{
		{"edited field", oneTimeProductTitleChange, changed("Premium", "Silver")},
		{"previously matching field", `{"listings":[{"languageCode":"en-US","title":"Gold","description":"Original"}]}`, changed("Original", "Edited separately")},
		{"previously matching group", `{"listings":[{"languageCode":"en-US","title":"Gold"}],"taxAndComplianceSettings":{"isTokenizedDigitalAsset":true}}`, changed(`"isTokenizedDigitalAsset":true`, `"isTokenizedDigitalAsset":false`)},
		{"removed locale", removeFR, changed("Achat", "Nouveau")},
		{"tags changed", `{"offerTags":[]}`, changed("special", "new")},
		{"regional tax changed", `{"taxAndComplianceSettings":{"regionalTaxConfigs":[{"regionCode":"DE","taxTier":"TAX_TIER_BOOKS_1"}]}}`, changed("TAX_TIER_NEWS_1", "TAX_TIER_NEWS_2")},
		{"regions version", oneTimeProductTitleChange, changed("2026/01", "2026/02")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			c := newTestClient(t, api)
			token := stageOneTimeProductUpdate(t, c, oneTimeProductUpdateArgs(t, tc.input))
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || !strings.Contains(err.Error(), "preview") || res.Applied || res.ConfirmToken != "" || api.sawCall("PATCH", oneTimeProductUpdatePath) {
				t.Fatalf("confirm = %+v, error %v, requests %v", res, err, api.calls())
			}
			checkOneTimeProductUpdateAudit(t, c, token, false)
		})
	}
}

func TestUpdateOneTimeProductPatchErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"unavailable", 503, `{"error":{"code":503,"message":"server unavailable"}}`},
		{"denied", 403, `{"error":{"code":403,"message":"permission denied"}}`},
		{"missing identity", 200, `{}`},
		{"wrong identity", 200, strings.NewReplacer("premium", "other", "Premium", "Gold").Replace(editableOneTimeProduct)},
		{"unchanged response", 200, editableOneTimeProduct},
		{"dropped locale", 200, `{"packageName":"com.example.app","productId":"premium","listings":[{"languageCode":"en-US","title":"Gold"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := oneTimeProductUpdateFake{patchStatus: tc.status, patchBody: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stageOneTimeProductUpdate(t, c, oneTimeProductUpdateArgs(t, oneTimeProductTitleChange))
			res, err := runUpdateOneTimeProduct(t.Context(), c, UpdateOneTimeProductArgs{Confirm: token})
			if err == nil || !strings.Contains(err.Error(), "premium") || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, error %v", res, err)
			}
			checkOneTimeProductUpdateAudit(t, c, token, false)
			if seen := api.seen(); len(seen) != 3 || seen[2].Method != "PATCH" {
				t.Fatalf("expected one submission without retry, got %v", api.calls())
			}
		})
	}
}

func TestUpdateOneTimeProductGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := oneTimeProductUpdateFake{}.server(t)
	c := newTestClient(t, api)
	args := oneTimeProductUpdateArgs(t, oneTimeProductTitleChange)
	token := stageOneTimeProductUpdate(t, c, args)
	t.Setenv("PLAY_BLOCKED_OPS", "update_one_time_product")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 1 {
		t.Fatalf("blocked confirmation: %v, calls %v", err, api.calls())
	}
	if res, err := runUpdateOneTimeProduct(t.Context(), c, args); err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.ConfirmToken != "" || res.Applied {
		t.Fatalf("blocked preview = %+v, err %v", res, err)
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
		t.Fatalf("expected lock wait before reread, got %v, requests %v", err, api.calls())
	}
}

func TestUpdateOneTimeProductRequiresCurrentVersion(t *testing.T) {
	isolateState(t)
	api := oneTimeProductUpdateFake{initial: strings.Replace(editableOneTimeProduct, `"regionsVersion":{"version":"2026/01"},`, "", 1)}.server(t)
	res, err := runUpdateOneTimeProduct(t.Context(), newTestClient(t, api), oneTimeProductUpdateArgs(t, oneTimeProductTitleChange))
	if err == nil || res.Applied || res.ConfirmToken != "" || !reflect.DeepEqual(api.calls(), []string{"GET " + offerProductPath}) {
		t.Fatalf("missing version: %+v, error %v, calls %v", res, err, api.calls())
	}
}

func TestUpdateOneTimeProductTagVerification(t *testing.T) {
	for _, tc := range []struct {
		name, input, reply string
		success            bool
	}{
		{"identity only", `[]`, `{"packageName":"com.example.app","productId":"premium"}`, false},
		{"reordered", `[{"tag":"vip"},{"tag":"new"}]`, `{"packageName":"com.example.app","productId":"premium","offerTags":[{"tag":"vip","extra":3},{"tag":"new"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			product := strings.Replace(editableOneTimeProduct, `"tag":"vip"`, `"tag":"vip","extra":3`, 1)
			api := oneTimeProductUpdateFake{initial: product, latest: product, patchBody: tc.reply}.server(t)
			c := newTestClient(t, api)
			token := stageOneTimeProductUpdate(t, c, oneTimeProductUpdateArgs(t, `{"offerTags":`+tc.input+`}`))
			res, err := runConfirm(t.Context(), c, token)
			if (err == nil) != tc.success || res.Applied != tc.success {
				t.Fatalf("%v %v", res, err)
			}
		})
	}
}
