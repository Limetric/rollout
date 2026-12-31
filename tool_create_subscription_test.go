package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"

	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const missingSubscriptionResponse = `{"error":{"code":404,"status":"NOT_FOUND","errors":[{"reason":"subscriptionNotFound"}],"message":"Subscription not found"}}`

func initialSubscriptionJSON() string {
	plan := func(id, body string) string { return `{"basePlanId":"` + id + `",` + body[1:] }
	return `{"listings":[{"languageCode":"en-US","title":"Premium","description":"Listen","benefits":["Music"]},{"languageCode":"fr-FR","title":"Abonnement"}],
 "taxAndComplianceSettings":{"taxRateInfoByRegionCode":{"DE":{"taxTier":"TAX_TIER_NEWS_1"}}},
 "restrictedPaymentCountries":{"regionCodes":["CA"]},
 "basePlans":[` + plan("monthly", newAutoPlan) + "," + plan("annual", newPrepaidPlan) + "," + plan("commitment", newInstallmentsPlan) + "]}"
}

func newSubscriptionArgs(t *testing.T, input string) CreateSubscriptionArgs {
	t.Helper()
	var s createSubscriptionInput
	if err := json.Unmarshal([]byte(input), &s); err != nil {
		t.Fatal(err)
	}
	return CreateSubscriptionArgs{ProductID: "premium", Subscription: &s}
}

type createSubscriptionFake struct {
	pkg, getBody, postBody, latestDefault, latestQuote string
	getStatus, postStatus                              int
	appears                                            bool
}

func createSubscriptionAPI(t *testing.T) *fakePlayAPI {
	t.Helper()
	return createSubscriptionFake{}.server(t)
}

func (f createSubscriptionFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.getStatus == 0 {
		f.getStatus, f.getBody = 404, missingSubscriptionResponse
	}
	if f.postStatus == 0 {
		f.postStatus = 200
	}
	path := "/androidpublisher/v3/applications/" + f.pkg
	var reads, quotes, details atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.RequestURI == path+"/subscriptions/premium" && r.ContentLength == 0:
			if reads.Add(1) > 1 && f.appears {
				writeJSON(w, 200, editableSubscription)
				return
			}
			writeJSON(w, f.getStatus, f.getBody)
		case r.Method == "POST" && r.RequestURI == path+"/edits" && r.ContentLength == 0:
			writeJSON(w, 200, `{"id":"edit-1"}`)
		case r.Method == "GET" && r.RequestURI == path+"/edits/edit-1/details":
			lang := "en-US"
			if details.Add(1) > 1 && f.latestDefault != "" {
				lang = f.latestDefault
			}
			writeJSON(w, 200, `{"defaultLanguage":"`+lang+`"}`)
		case r.Method == "DELETE" && r.RequestURI == path+"/edits/edit-1":
			w.WriteHeader(204)
		case r.Method == "POST" && r.RequestURI == path+"/pricing:convertRegionPrices":
			body, err := io.ReadAll(r.Body)
			if err != nil || strings.TrimSpace(string(body)) != `{"price":{"currencyCode":"USD","units":"1","nanos":0}}` {
				t.Errorf("quote %s: %v", body, err)
			}
			quote := strings.Replace(sampleQuote, `"DE":`, `"FR":`, 1)
			if quotes.Add(1) > 1 && f.latestQuote != "" {
				quote = f.latestQuote
			}
			writeJSON(w, 200, quote)
		case r.Method == "POST" && r.URL.Path == path+"/subscriptions":
			if f.postBody != "" {
				writeJSON(w, f.postStatus, f.postBody)
				return
			}
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			writeJSON(w, f.postStatus, strings.ReplaceAll(string(b), `"basePlanId":`, `"state":"DRAFT","basePlanId":`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageNewSubscription(t *testing.T, c *Client, a CreateSubscriptionArgs) WriteResult {
	t.Helper()
	res, err := runCreateSubscription(t.Context(), c, a)
	if err != nil || res.Applied || res.ConfirmToken == "" {
		t.Fatalf("preview %+v: %v", res, err)
	}
	return res
}

func TestCreateSubscription(t *testing.T) {
	for _, tc := range []struct {
		name, pkg, version, input string
		quote                     bool
	}{
		{"zero", "", "", subscriptionTitleChange, true},
		{"zero pinned", "", "2024/01", subscriptionTitleChange, false},
		{"three plans", "com.other.app", "2024/01", initialSubscriptionJSON(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := createSubscriptionFake{pkg: tc.pkg}.server(t)
			c := newTestClient(t, api)
			args := newSubscriptionArgs(t, tc.input)
			args.PackageName, args.RegionsVersion = tc.pkg, tc.version
			pkg := tc.pkg
			if pkg == "" {
				pkg = "com.example.app"
			}
			version := tc.version
			if version == "" {
				version = "2026/01"
			}
			preview := stageNewSubscription(t, c, args)
			root := "/androidpublisher/v3/applications/" + pkg
			preflight := []string{"GET " + root + "/subscriptions/premium", "POST " + root + "/edits", "GET " + root + "/edits/edit-1/details", "DELETE " + root + "/edits/edit-1"}
			if tc.quote {
				preflight = append(preflight, "POST "+root+"/pricing:convertRegionPrices")
			}
			if !reflect.DeepEqual(api.calls(), preflight) {
				t.Fatalf("preview calls %v", api.calls())
			}
			terms := []string{pkg, "premium", version, "en-US"}
			if tc.name == "three plans" {
				terms = append(terms, "Listen", "Music", "Abonnement", "TAX_TIER_NEWS_1", "CA", "monthly", "annual", "commitment", "P1Y", "FR", "INR", "USD", "EUR", "special")
			}
			for _, term := range terms {
				if !strings.Contains(preview.Preview, term) {
					t.Errorf("missing %s in %s", term, preview.Preview)
				}
			}
			*args.Subscription = createSubscriptionInput{}
			res, err := runConfirm(t.Context(), c, preview.ConfirmToken)
			calls := api.calls()
			if err != nil || !res.Applied || res.Tool != "create_subscription" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm %+v: %v, %v", res, err, calls)
			}
			n := len(preflight)
			if len(calls) != 2*n+1 || !reflect.DeepEqual(calls[n:2*n], preflight) {
				t.Fatalf("calls %v", calls)
			}
			req := api.seen()[2*n]
			if req.Method != "POST" || req.RequestURI != root+"/subscriptions?productId=premium&regionsVersion.version="+url.QueryEscape(version) {
				t.Fatalf("unexpected %s %s", req.Method, req.RequestURI)
			}
			got, ok := decodeRow([]byte(req.Body))
			expected, _ := decodeRow([]byte(`{"packageName":"` + pkg + `","productId":"premium",` + tc.input[1:]))
			if !ok || !reflect.DeepEqual(got, expected) {
				t.Errorf("got %s, want %+v", req.Body, expected)
			}
			details := []string{pkg, "premium", "hours"}
			if tc.name == "three plans" {
				details = append(details, "monthly", "annual", "commitment", "DRAFT")
			}
			for _, term := range details {
				if !strings.Contains(res.Detail, term) {
					t.Errorf("missing %s in %s", term, res.Detail)
				}
			}
			checkPurchaseOptionAudit(t, c, preview.ConfirmToken, "create_subscription", true)
		})
	}
}

func TestCreateSubscriptionRejectsUnsafePreview(t *testing.T) {
	for _, tc := range []struct {
		name  string
		f     createSubscriptionFake
		input string
	}{
		{"existing", createSubscriptionFake{getStatus: 200, getBody: editableSubscription}, ""},
		{"forbidden", createSubscriptionFake{getStatus: 403, getBody: missingSubscriptionResponse}, ""},
		{"different subscription", createSubscriptionFake{getStatus: 404, getBody: `{"error":{"code":404,"status":"NOT_FOUND","message":"Subscription other not found"}}`}, ""},
		{"not a Play response", createSubscriptionFake{getStatus: 404, getBody: "not found"}, ""},
		{"package missing", createSubscriptionFake{getStatus: 404, getBody: `{"error":{"code":404,"status":"NOT_FOUND","message":"Application not found"}}`}, ""},
		{"ambiguous", createSubscriptionFake{getStatus: 404, getBody: `{"error":{"code":404,"status":"NOT_FOUND","message":"Requested entity was not found."}}`}, ""},
		{"missing default", createSubscriptionFake{}, strings.Replace(subscriptionTitleChange, "en-US", "fr-FR", 1)},
		{"wrong currency", createSubscriptionFake{}, strings.Replace(initialSubscriptionJSON(), "INR", "USD", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.f.server(t)
			input := tc.input
			if input == "" {
				input = subscriptionTitleChange
			}
			res, err := runCreateSubscription(t.Context(), newTestClient(t, api), newSubscriptionArgs(t, input))
			if err == nil || res.Applied || res.ConfirmToken != "" || api.sawCall("POST", strings.TrimSuffix(pricedSubscriptionPath, "/premium")) {
				t.Fatalf("preview %+v: %v, %v", res, err, api.calls())
			}
		})
	}
}

func TestCreateSubscriptionConfirmationFailures(t *testing.T) {
	quote := strings.Replace(sampleQuote, `"DE":`, `"FR":`, 1)
	response := `{"packageName":"com.example.app","productId":"premium",` + strings.ReplaceAll(initialSubscriptionJSON()[1:], `"basePlanId":`, `"state":"DRAFT","basePlanId":`)
	withoutPlans, _ := decodeRow([]byte(response))
	delete(withoutPlans.(map[string]any), "basePlans")
	altered := func(old, new string) createSubscriptionFake {
		if !strings.Contains(response, old) {
			t.Fatal(old)
		}
		return createSubscriptionFake{postBody: strings.Replace(response, old, new, 1)}
	}
	for _, tc := range []struct {
		name  string
		f     createSubscriptionFake
		posts int
	}{
		{"appeared", createSubscriptionFake{appears: true}, 0},
		{"default changed to another included language", createSubscriptionFake{latestDefault: "fr-FR"}, 0},
		{"version drift", createSubscriptionFake{latestQuote: strings.Replace(quote, "2026/01", "2026/02", 1)}, 0},
		{"currency drift", createSubscriptionFake{latestQuote: strings.ReplaceAll(quote, "INR", "USD")}, 0},
		{"submission failure", createSubscriptionFake{postStatus: 503, postBody: `{"error":{"code":503,"message":"try again later"}}`}, 1},
		{"concurrent creation", createSubscriptionFake{postStatus: 409, postBody: `{"error":{"code":409,"message":"already exists"}}`}, 1},
		{"empty", createSubscriptionFake{postBody: "{}"}, 1},
		{"missing plans", createSubscriptionFake{postBody: string(jsonRow(withoutPlans))}, 1},
		{"wrong package", altered("com.example.app", "com.other.app"), 1},
		{"wrong product", altered("premium", "other"), 1},
		{"wrong plan", altered("monthly", "monthly-other"), 1},
		{"missing state", altered(`"state":"DRAFT",`, ""), 1},
		{"activated", altered("DRAFT", "ACTIVE"), 1},
		{"price changed", altered(`"units":"49"`, `"units":"50"`), 1},
		{"title changed", altered("Premium", "Bronze"), 1},
		{"tax changed", altered("TAX_TIER_NEWS_1", "TAX_TIER_NEWS_2"), 1},
		{"restrictions changed", altered(`"CA"`, `"NZ"`), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.f.server(t)
			c := newTestClient(t, api)
			token := stageNewSubscription(t, c, newSubscriptionArgs(t, initialSubscriptionJSON())).ConfirmToken
			res, err := runConfirm(t.Context(), c, token)
			posts := 0
			for _, req := range api.seen() {
				if req.Method == "POST" && strings.HasSuffix(req.Path, "/subscriptions") {
					posts++
				}
			}
			if err == nil || res.Applied || posts != tc.posts || !strings.Contains(err.Error(), "premium") {
				t.Fatalf("confirm %+v: %v, %v", res, err, api.calls())
			}
			checkPurchaseOptionAudit(t, c, token, "create_subscription", false)
		})
	}
}

func TestCreateSubscriptionGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := createSubscriptionAPI(t)
	c := newTestClient(t, api)
	a := newSubscriptionArgs(t, subscriptionTitleChange)
	for _, bad := range []CreateSubscriptionArgs{
		{ProductID: "premium"},
		{Subscription: a.Subscription},
		{Subscription: a.Subscription, ProductID: "bad/path"},
		{Subscription: a.Subscription, ProductID: "android.test.sku"},
		{Subscription: a.Subscription, ProductID: "premium", PackageName: "bad/path"},
		{Subscription: a.Subscription, ProductID: "premium", RegionsVersion: "2026/13"},
	} {
		if res, err := runCreateSubscription(t.Context(), c, bad); err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) != 0 {
			t.Fatalf("invalid input %+v: %v, %v", res, err, api.calls())
		}
	}
	token := stageNewSubscription(t, c, a).ConfirmToken
	before := len(api.calls())
	for _, conflict := range []CreateSubscriptionArgs{{Confirm: token, ProductID: "other"}, {Confirm: token, PackageName: "com.other.app"}, {Confirm: token, RegionsVersion: "2024/01"}} {
		if res, err := runCreateSubscription(t.Context(), c, conflict); err == nil || res.Applied || len(api.calls()) != before {
			t.Fatalf("conflict %+v: %v", res, err)
		}
	}
	t.Setenv("PLAY_BLOCKED_OPS", "create_subscription")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != before {
		t.Fatalf("blocked confirmation: %v, %v", err, api.calls())
	}
	if res, err := runCreateSubscription(t.Context(), c, a); err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.Applied || res.ConfirmToken != "" || len(api.calls()) != before {
		t.Fatalf("blocked preview %+v: %v, new requests %v", res, err, api.calls()[before:])
	}
	t.Setenv("PLAY_BLOCKED_OPS", "")
	lock, err := acquirePriceLock(t.Context(), "subscription", "com.example.app", "premium")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	before = len(api.calls())
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := runConfirm(ctx, c, token); !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != before {
		t.Fatalf("expected lock wait before reread: %v, %v", err, api.calls())
	}
}

func TestCreateSubscriptionExpired(t *testing.T) {
	isolateState(t)
	api := createSubscriptionAPI(t)
	c := newTestClient(t, api)
	token := stageNewSubscription(t, c, newSubscriptionArgs(t, subscriptionTitleChange)).ConfirmToken
	p, err := peekMutation(token)
	if err != nil {
		t.Fatal(err)
	}
	p.CreatedAt = time.Now().Add(-confirmTTL - time.Minute)
	path, err := pendingPath(token)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, jsonRow(p), 0600); err != nil {
		t.Fatal(err)
	}
	before := len(api.calls())
	if res, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "expired") || res.Applied || len(api.calls()) != before {
		t.Fatalf("expired %+v: %v, %v", res, err, api.calls())
	}
}
