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

const editableSubscription = `{
 "packageName":"com.example.app","productId":"premium",
 "listings":[
   {"languageCode":"en-US","title":"Premium","description":"Original","benefits":["Music","Video"],"future":12},
   {"languageCode":"fr-FR","title":"Abonnement"},
   {"languageCode":"de-DE","title":"Abo"}],
 "restrictedPaymentCountries":{"regionCodes":["US","CA"]},
 "taxAndComplianceSettings":{
   "isTokenizedDigitalAsset":true,"eeaWithdrawalRightType":"WITHDRAWAL_RIGHT_SERVICE",
   "taxRateInfoByRegionCode":{"US":{"eligibleForStreamingServiceTaxRate":true,"extra":42},"DE":{"taxTier":"TAX_TIER_NEWS_1"}},
   "regionalProductAgeRatingInfos":[{"regionCode":"US","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_THIRTEEN_AND_ABOVE"}]},
 "basePlans":[{"basePlanId":"monthly","state":"ACTIVE"}],"archived":false,"unknown":123
}`
const subscriptionTitleChange = `{"listings":[{"languageCode":"en-US","title":"Gold"}]}`

func subscriptionUpdateArgs(t *testing.T, input string) UpdateSubscriptionArgs {
	t.Helper()
	var changes subscriptionChanges
	if err := json.Unmarshal([]byte(input), &changes); err != nil {
		t.Fatal(err)
	}
	return UpdateSubscriptionArgs{ProductID: "premium", Changes: &changes}
}

type subscriptionUpdateFake struct {
	pkg, latest, latestVersion, latestDefault string
	getStatus, patchStatus                    int
	afterPatch                                string
	patchBody                                 string
}

func (f subscriptionUpdateFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	path := replacePkg(pricedSubscriptionPath)
	edits := "/androidpublisher/v3/applications/" + f.pkg + "/edits"
	var reads, quotes, details atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.RequestURI == path && r.ContentLength == 0:
			if f.getStatus != 0 {
				writeJSON(w, f.getStatus, `{"error":{"code":404,"message":"subscription not found"}}`)
				return
			}
			body := editableSubscription
			if reads.Add(1) > 1 && f.latest != "" {
				body = f.latest
			}
			if reads.Load() == 3 && f.afterPatch != "" {
				body = f.afterPatch
			}
			writeJSON(w, 200, replacePkg(body))
		case r.Method == "POST" && r.RequestURI == replacePkg(migrationQuotePath):
			b, err := io.ReadAll(r.Body)
			if err != nil || strings.TrimSpace(string(b)) != `{"price":{"currencyCode":"USD","units":"1","nanos":0}}` {
				t.Errorf("quote body %s, error %v", b, err)
			}
			version := "2026/01"
			if quotes.Add(1) > 1 && f.latestVersion != "" {
				version = f.latestVersion
			}
			writeJSON(w, 200, `{"regionVersion":{"version":"`+version+`"}}`)
		case r.Method == "POST" && r.RequestURI == edits && r.ContentLength == 0:
			writeJSON(w, 200, `{"id":"edit-1"}`)
		case r.Method == "GET" && r.RequestURI == edits+"/edit-1/details" && r.ContentLength == 0:
			lang := "en-US"
			if details.Add(1) > 1 && f.latestDefault != "" {
				lang = f.latestDefault
			}
			writeJSON(w, 200, `{"defaultLanguage":"`+lang+`"}`)
		case r.Method == "DELETE" && r.RequestURI == edits+"/edit-1" && r.ContentLength == 0:
			w.WriteHeader(204)
		case r.Method == "PATCH" && r.URL.Path == path && reads.Load() == 2:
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

func stageSubscriptionUpdate(t *testing.T, c *Client, args UpdateSubscriptionArgs, terms ...string) string {
	t.Helper()
	res, err := runUpdateSubscription(t.Context(), c, args)
	if err != nil || res.Applied || res.ConfirmToken == "" {
		t.Fatalf("preview = %+v, error %v", res, err)
	}
	for _, term := range append(terms, "subscriptions/premium", "hours") {
		if !strings.Contains(res.Preview, term) {
			t.Errorf("missing %q in preview %s", term, res.Preview)
		}
	}
	return res.ConfirmToken
}

func checkSubscriptionUpdateAudit(t *testing.T, c *Client, token string, success bool) {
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
	if item.Tool != "update_subscription" || item.Token != token || item.Applied == nil || *item.Applied != success || (item.Error == "") != success {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func checkCataloguePatch(t *testing.T, req recordedRequest, path, version, mask, expected string) {
	t.Helper()
	wantURI := path + "?regionsVersion.version=" + url.QueryEscape(version) + "&updateMask=" + url.QueryEscape(mask)
	if req.Method != "PATCH" || req.RequestURI != wantURI {
		t.Fatalf("expected PATCH %s, got %+v", wantURI, req)
	}
	var got, want any
	if err := json.Unmarshal([]byte(req.Body), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("patch body = %s, want %s", req.Body, expected)
	}
}

func TestUpdateSubscriptionPreservesLatestFields(t *testing.T) {
	isolateState(t)
	latest := strings.NewReplacer("Original", "Edited separately", "Abonnement", "Nouveau", "ACTIVE", "INACTIVE", `"extra":42`, `"extra":43`).Replace(editableSubscription)
	api := subscriptionUpdateFake{latest: latest}.server(t)
	c := newTestClient(t, api)
	args := subscriptionUpdateArgs(t, `{
 "listings":[{"languageCode":"en-US","title":"Gold","benefits":["Downloads","Music"]}],
 "restrictedPaymentCountries":{"regionCodes":[]},
 "taxAndComplianceSettings":{
 "isTokenizedDigitalAsset":false,
 "taxRateInfoByRegionCode":{"US":{"eligibleForStreamingServiceTaxRate":false}},
 "regionalProductAgeRatingInfos":[{"regionCode":"US","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_EVERYONE"}]}}`)
	token := stageSubscriptionUpdate(t, c, args, "en-US", "Premium", "Gold", "Video", "Downloads", "Music", "US", "CA", "false", "PRODUCT_AGE_RATING_TIER_EVERYONE")
	reads := []string{"GET " + pricedSubscriptionPath, "POST " + migrationQuotePath}
	if !reflect.DeepEqual(api.calls(), reads) {
		t.Fatal(api.calls())
	}
	res, err := runConfirm(t.Context(), c, token)
	if err != nil || !res.Applied || res.Tool != "update_subscription" || res.EditID != "" || res.ConfirmToken != "" {
		t.Fatalf("confirm = %+v, error %v", res, err)
	}
	checkSubscriptionUpdateAudit(t, c, token, true)
	if !reflect.DeepEqual(api.calls(), append(append(reads, reads...), "PATCH "+pricedSubscriptionPath)) {
		t.Fatal(api.calls())
	}
	checkCataloguePatch(t, api.seen()[4], pricedSubscriptionPath, "2026/01", "listings,restrictedPaymentCountries,taxAndComplianceSettings", `{
 "packageName":"com.example.app","productId":"premium",
 "listings":[
 {"languageCode":"en-US","title":"Gold","description":"Edited separately","benefits":["Downloads","Music"],"future":12},
 {"languageCode":"fr-FR","title":"Nouveau"},
 {"languageCode":"de-DE","title":"Abo"}],
 "restrictedPaymentCountries":{"regionCodes":[]},
 "taxAndComplianceSettings":{
 "isTokenizedDigitalAsset":false,"eeaWithdrawalRightType":"WITHDRAWAL_RIGHT_SERVICE",
 "taxRateInfoByRegionCode":{"US":{"eligibleForStreamingServiceTaxRate":false,"extra":43},"DE":{"taxTier":"TAX_TIER_NEWS_1"}},
 "regionalProductAgeRatingInfos":[{"regionCode":"US","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_EVERYONE"}]}}`)
}

func TestUpdateSubscriptionLocaleRemoval(t *testing.T) {
	isolateState(t)
	const pkg = "com.other.app"
	api := subscriptionUpdateFake{pkg: pkg}.server(t)
	c := newTestClient(t, api)
	args := subscriptionUpdateArgs(t, `{"removeListings":["fr-FR"],"taxAndComplianceSettings":{"isTokenizedDigitalAsset":true}}`)
	args.PackageName = pkg
	args.RegionsVersion = "2022/02"
	token := stageSubscriptionUpdate(t, c, args, pkg, "fr-FR", "Abonnement")
	path := strings.Replace(pricedSubscriptionPath, "com.example.app", pkg, 1)
	edits := "/androidpublisher/v3/applications/" + pkg + "/edits"
	reads := []string{"GET " + path, "POST " + edits, "GET " + edits + "/edit-1/details", "DELETE " + edits + "/edit-1"}
	if !reflect.DeepEqual(api.calls(), reads) {
		t.Fatal(api.calls())
	}
	res, err := runUpdateSubscription(t.Context(), c, UpdateSubscriptionArgs{Confirm: token})
	if err != nil || !res.Applied || !reflect.DeepEqual(api.calls(), append(append(reads, reads...), "PATCH "+path)) {
		t.Fatalf("confirm = %+v, error %v, requests %v", res, err, api.calls())
	}
	checkCataloguePatch(t, api.seen()[8], path, "2022/02", "listings", `{
 "packageName":"com.other.app","productId":"premium",
 "listings":[{"languageCode":"en-US","title":"Premium","description":"Original","benefits":["Music","Video"],"future":12},
 {"languageCode":"de-DE","title":"Abo"}]}`)
}

func TestUpdateSubscriptionRejectsUnusableTargets(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		status      int
	}{
		{"not found", subscriptionTitleChange, 404},
		{"unchanged", `{"listings":[{"languageCode":"en-US","title":"Premium"}]}`, 0},
		{"same country set", `{"restrictedPaymentCountries":{"regionCodes":["CA","US"]}}`, 0},
		{"remove app default", `{"removeListings":["en-US"]}`, 0},
		{"remove missing locale", `{"removeListings":["it-IT"]}`, 0},
		{"new locale missing title", `{"listings":[{"languageCode":"it-IT","description":"Test"}]}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := subscriptionUpdateFake{getStatus: tc.status}.server(t)
			c := newTestClient(t, api)
			res, err := runUpdateSubscription(t.Context(), c, subscriptionUpdateArgs(t, tc.input))
			if err == nil || res.Applied || res.ConfirmToken != "" || api.sawCall("PATCH", pricedSubscriptionPath) {
				t.Fatalf("preview = %+v, error %v, requests %v", res, err, api.calls())
			}
			if tc.status == 404 && (!strings.Contains(err.Error(), "premium") || !strings.Contains(err.Error(), "not found")) {
				t.Error(err)
			}
			if strings.Contains(tc.input, "removeListings") {
				assertEditDeleted(t, api)
			}
		})
	}
}

func TestUpdateSubscriptionRejectsDrift(t *testing.T) {
	const removeFR = `{"removeListings":["fr-FR"]}`
	changed := func(old, new string) subscriptionUpdateFake {
		return subscriptionUpdateFake{latest: strings.Replace(editableSubscription, old, new, 1)}
	}
	for _, tc := range []struct {
		name, input string
		fake        subscriptionUpdateFake
	}{
		{"edited field", subscriptionTitleChange, changed("Premium", "Silver")},
		{"previously matching field", `{"listings":[{"languageCode":"en-US","title":"Gold","description":"Original"}]}`, changed("Original", "Edited separately")},
		{"previously matching group", `{"listings":[{"languageCode":"en-US","title":"Gold"}],"taxAndComplianceSettings":{"isTokenizedDigitalAsset":true}}`, changed(`"isTokenizedDigitalAsset":true`, `"isTokenizedDigitalAsset":false`)},
		{"removed locale", removeFR, changed("Abonnement", "Nouveau")},
		{"new default", removeFR, subscriptionUpdateFake{latestDefault: "fr-FR"}},
		{"regions version", subscriptionTitleChange, subscriptionUpdateFake{latestVersion: "2026/02"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			c := newTestClient(t, api)
			token := stageSubscriptionUpdate(t, c, subscriptionUpdateArgs(t, tc.input))
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || !strings.Contains(err.Error(), "preview") || res.Applied || res.ConfirmToken != "" || api.sawCall("PATCH", pricedSubscriptionPath) {
				t.Fatalf("confirm = %+v, error %v, requests %v", res, err, api.calls())
			}
			checkSubscriptionUpdateAudit(t, c, token, false)
		})
	}
}

func TestUpdateSubscriptionPatchErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"unavailable", 503, `{"error":{"code":503,"message":"server unavailable"}}`},
		{"denied", 403, `{"error":{"code":403,"message":"permission denied"}}`},
		{"missing identity", 200, `{}`},
		{"wrong identity", 200, strings.NewReplacer("premium", "other", "Premium", "Gold").Replace(editableSubscription)},
		{"unchanged response", 200, editableSubscription},
		{"dropped locale", 200, `{"packageName":"com.example.app","productId":"premium","listings":[{"languageCode":"en-US","title":"Gold"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := subscriptionUpdateFake{patchStatus: tc.status, patchBody: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stageSubscriptionUpdate(t, c, subscriptionUpdateArgs(t, subscriptionTitleChange))
			res, err := runUpdateSubscription(t.Context(), c, UpdateSubscriptionArgs{Confirm: token})
			if err == nil || !strings.Contains(err.Error(), "premium") || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, error %v", res, err)
			}
			checkSubscriptionUpdateAudit(t, c, token, false)
			if seen := api.seen(); len(seen) != 5 || seen[4].Method != "PATCH" {
				t.Fatalf("expected one submission without retry, got %v", api.calls())
			}
		})
	}
}

func TestUpdateSubscriptionGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := subscriptionUpdateFake{}.server(t)
	c := newTestClient(t, api)
	args := subscriptionUpdateArgs(t, subscriptionTitleChange)
	token := stageSubscriptionUpdate(t, c, args)
	t.Setenv("PLAY_BLOCKED_OPS", "update_subscription")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls %v", err, api.calls())
	}
	if res, err := runUpdateSubscription(t.Context(), c, args); err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.ConfirmToken != "" || res.Applied {
		t.Fatalf("blocked preview = %+v, err %v", res, err)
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
		t.Fatalf("expected lock wait before reread, got %v, requests %v", err, api.calls())
	}
}

// A successful Play response can omit cleared values and reorder locales.
func TestUpdateSubscriptionClearsAndCreatesListing(t *testing.T) {
	isolateState(t)
	after := strings.NewReplacer(`"description":"Original","benefits":["Music","Video"],`, "", `"listings":[`, `"listings":[{"languageCode":"it-IT","title":"Abbonamento"},`, `"restrictedPaymentCountries":{"regionCodes":["US","CA"]},`, "").Replace(editableSubscription)
	api := subscriptionUpdateFake{afterPatch: after, patchBody: `{
 "packageName":"com.example.app","productId":"premium",
 "listings":[{"languageCode":"it-IT","title":"Abbonamento"},
 {"languageCode":"en-US","title":"Premium","future":12},
 {"languageCode":"fr-FR","title":"Abonnement"},{"languageCode":"de-DE","title":"Abo"}]}`}.server(t)
	c := newTestClient(t, api)
	args := subscriptionUpdateArgs(t, `{"listings":[{"languageCode":"en-US","description":"","benefits":[]},{"languageCode":"it-IT","title":"Abbonamento"}],"restrictedPaymentCountries":{"regionCodes":[]}}`)
	token := stageSubscriptionUpdate(t, c, args, "Original", "Music", "Video", "it-IT", "Abbonamento")
	res, err := runConfirm(t.Context(), c, token)
	if err != nil || !res.Applied {
		t.Fatalf("confirmation = %+v, error %v", res, err)
	}
	seen := api.seen()
	if len(seen) != 6 || seen[5].Method != "GET" {
		t.Fatal(api.calls())
	}
	checkCataloguePatch(t, seen[4], pricedSubscriptionPath, "2026/01", "listings,restrictedPaymentCountries", `{
 "packageName":"com.example.app","productId":"premium",
 "listings":[{"languageCode":"en-US","title":"Premium","description":"","benefits":[],"future":12},
 {"languageCode":"fr-FR","title":"Abonnement"},{"languageCode":"de-DE","title":"Abo"},
 {"languageCode":"it-IT","title":"Abbonamento"}],
 "restrictedPaymentCountries":{"regionCodes":[]}}`)
}
