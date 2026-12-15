package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	emptySubscriptionForDelete = `{"packageName":"com.example.app","productId":"premium","listings":[{"languageCode":"en-US","title":"Premium"}]}`
	subscriptionDeleteOffers   = pricedSubscriptionPath + "/basePlans/-/offers"
	subscriptionDeleteNext     = subscriptionDeleteOffers + "?pageToken=a%2Bb"
)

func allDraftSubscription() string {
	return strings.NewReplacer("INACTIVE", "DRAFT", `"title":"Premium"`, `"title":"Premium","benefits":["Full access"]`, `"basePlans":`, `"restrictedPaymentCountries":{"regionCodes":["JP"]},"basePlans":`).Replace(draftPlanSubscription())
}

// Script the exact modern parent and wildcard requests. Any extra call,
// including a child delete, a per-plan lookup or a retry, fails the test.
type subscriptionDeleteStep struct {
	method, uri string
	status      int
	body        string
}

func subscriptionDeleteRead(body string) subscriptionDeleteStep {
	return subscriptionDeleteStep{"GET", pricedSubscriptionPath, 200, body}
}

func subscriptionDeleteInventory(body string) subscriptionDeleteStep {
	return subscriptionDeleteStep{"GET", subscriptionDeleteOffers, 200, body}
}

func subscriptionDeleteAPI(t *testing.T, pkg string, steps ...subscriptionDeleteStep) *fakePlayAPI {
	t.Helper()
	if pkg == "" {
		pkg = "com.example.app"
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", pkg) }
	var count atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		i := int(count.Add(1)) - 1
		if i >= len(steps) || r.Method != steps[i].method || r.RequestURI != replacePkg(steps[i].uri) || r.ContentLength != 0 {
			t.Errorf("unexpected request %d: %s %s, length %d", i, r.Method, r.RequestURI, r.ContentLength)
			w.WriteHeader(400)
			return
		}
		step := steps[i]
		if step.status == 307 {
			w.Header().Set("Location", "/other-subscription")
		}
		writeJSON(w, step.status, replacePkg(step.body))
	})
}

func stageSubscriptionDelete(t *testing.T, c *Client, api *fakePlayAPI, pkg string, reads int, terms ...string) string {
	t.Helper()
	first, err := runDeleteSubscription(t.Context(), c, DeleteSubscriptionArgs{PackageName: pkg, ProductID: "premium"})
	if err != nil || first.Applied || first.ConfirmToken == "" || len(api.calls()) != reads {
		t.Fatalf("preview = %+v, err = %v, calls = %v", first, err, api.calls())
	}
	second, err := runDeleteSubscription(t.Context(), c, DeleteSubscriptionArgs{Confirm: first.ConfirmToken})
	if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == first.ConfirmToken || len(api.calls()) != reads {
		t.Fatalf("first confirmation = %+v, err = %v, calls = %v", second, err, api.calls())
	}
	if pkg == "" {
		pkg = "com.example.app"
	}
	path := strings.TrimPrefix(strings.Replace(pricedSubscriptionPath, "com.example.app", pkg, 1), "/androidpublisher/v3/")
	for _, warning := range []string{first.Preview, second.Preview} {
		for _, want := range append(terms, path, "en-US", `"title":"Premium"`, "irreversible", "cannot be reused", "hours", "ever published", "No dependent offers") {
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

func checkSubscriptionDelete(t *testing.T, c *Client, api *fakePlayAPI, token string, reads int, applied bool) {
	t.Helper()
	if _, err := runConfirm(t.Context(), c, token); err == nil {
		t.Fatal("reused final token")
	}
	seen := api.seen()
	if len(seen) != 2*reads+1 || seen[2*reads].Method != "DELETE" || seen[2*reads].Body != "" {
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
	if item.Tool != "delete_subscription" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestDeleteSubscription(t *testing.T) {
	for _, tc := range []struct {
		name, pkg string
		snapshot  []subscriptionDeleteStep
		status    int
		body      string
		terms     []string
	}{
		{"omitted plans still check offers", "", []subscriptionDeleteStep{subscriptionDeleteRead(emptySubscriptionForDelete), subscriptionDeleteInventory("{}")}, 204, "", nil},
		{"all draft", "com.other.app", []subscriptionDeleteStep{subscriptionDeleteRead(allDraftSubscription()), subscriptionDeleteInventory(`{"nextPageToken":"a+b"}`), {"GET", subscriptionDeleteNext, 200, `{"subscriptionOffers":[]}`}}, 200, "{}", []string{"Full access", "restrictedPaymentCountries", "JP", "DRAFT monthly (1/3 regions available)", "DRAFT yearly (0/1 regions available)", "P1M", "P3D", "P1Y", "featured", "IN: INR 149", "US: USD 3.99", "DE: EUR 5", "IN: INR 999"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			steps := append(tc.snapshot, tc.snapshot...)
			steps = append(steps, subscriptionDeleteStep{"DELETE", pricedSubscriptionPath, tc.status, tc.body})
			api := subscriptionDeleteAPI(t, tc.pkg, steps...)
			c := newTestClient(t, api)
			token := stageSubscriptionDelete(t, c, api, tc.pkg, len(tc.snapshot), tc.terms...)
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "delete_subscription" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			checkSubscriptionDelete(t, c, api, token, len(tc.snapshot), true)
		})
	}
}

func TestDeleteSubscriptionDependentOffers(t *testing.T) {
	isolateState(t)
	yearly := strings.NewReplacer("monthly", "yearly", "intro", "spring", "DRAFT", "ACTIVE", "P1M", "P2M").Replace(draftSubscriptionOffer)
	api := subscriptionDeleteAPI(t, "", subscriptionDeleteRead(allDraftSubscription()), subscriptionDeleteInventory(`{"subscriptionOffers":[`+draftSubscriptionOffer+`],"nextPageToken":"a+b"}`), subscriptionDeleteStep{"GET", subscriptionDeleteNext, 200, `{"subscriptionOffers":[` + yearly + `]}`})
	res, err := runDeleteSubscription(t.Context(), newTestClient(t, api), DeleteSubscriptionArgs{ProductID: "premium"})
	if err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) != 3 {
		t.Fatalf("preview = %+v, err = %v, calls = %v", res, err, api.calls())
	}
	for _, want := range []string{"monthly/intro (DRAFT) 2xP1M", "INR", "49", "yearly/spring (ACTIVE) 2xP2M", "separately"} {
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
			t.Errorf("missing %q: %v", want, err)
		}
	}
}

func TestDeleteSubscriptionInvalidIDs(t *testing.T) {
	isolateState(t)
	api := subscriptionDeleteAPI(t, "")
	c := newTestClient(t, api)
	for _, id := range []string{"", "../premium", "premium?force=true", strings.Repeat("x", 41)} {
		if res, err := runDeleteSubscription(t.Context(), c, DeleteSubscriptionArgs{ProductID: id}); err == nil || res.Applied || res.ConfirmToken != "" {
			t.Errorf("accepted %q", id)
		}
	}
}

func TestDeleteSubscriptionIneligible(t *testing.T) {
	draft := allDraftSubscription()
	change := func(from, to string) string { return strings.Replace(draft, from, to, 1) }
	for _, tc := range []struct{ name, body string }{
		{"archived", change(`"basePlans":`, `"archived":true,"basePlans":`)},
		{"wrong app", change("com.example.app", "com.other.app")},
		{"missing package", change("packageName", "omitted")},
		{"wrong id", change("premium", "other")},
		{"missing id", change("productId", "omitted")},
		{"missing listings", change("listings", "omitted")},
		{"missing title", change("title", "omitted")},
		{"duplicate locale", change(`"listings":[`, `"listings":[{"languageCode":"en-US","title":"Other"},`)},
		{"null plans", strings.Replace(emptySubscriptionForDelete, `"listings":`, `"basePlans":null,"listings":`, 1)},
		{"active", change("DRAFT", "ACTIVE")},
		{"inactive second plan", draftPlanSubscription()},
		{"unknown state", change("DRAFT", "UNKNOWN")},
		{"duplicate plan", change("monthly", "yearly")},
		{"missing period", change("billingPeriodDuration", "omitted")},
		{"unknown type", change("prepaidBasePlanType", "unknownType")},
		{"missing coverage", change("regionalConfigs", "omitted")},
		{"duplicate region", change(`"US"`, `"IN"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := subscriptionDeleteAPI(t, "", subscriptionDeleteRead(tc.body), subscriptionDeleteInventory("{}"))
			res, err := runDeleteSubscription(t.Context(), newTestClient(t, api), DeleteSubscriptionArgs{ProductID: "premium"})
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("preview = %+v, err = %v", res, err)
			}
		})
	}
}

func TestDeleteSubscriptionIncompleteInventory(t *testing.T) {
	parent := subscriptionDeleteRead(emptySubscriptionForDelete)
	next := subscriptionDeleteInventory(`{"nextPageToken":"a+b"}`)
	capped := []subscriptionDeleteStep{parent, next}
	for i := 1; i < maxPages; i++ {
		capped = append(capped, subscriptionDeleteStep{"GET", subscriptionDeleteNext, 200, next.body})
	}
	for _, tc := range []struct {
		name  string
		steps []subscriptionDeleteStep
	}{
		{"not found", []subscriptionDeleteStep{{"GET", pricedSubscriptionPath, 404, `{"error":{"code":404,"message":"not found"}}`}}},
		{"partial parent", []subscriptionDeleteStep{{"GET", pricedSubscriptionPath, 206, emptySubscriptionForDelete}}},
		{"denied second page", []subscriptionDeleteStep{parent, next, {"GET", subscriptionDeleteNext, 403, `{"error":{"code":403,"message":"permission denied"}}`}}},
		{"partial page", []subscriptionDeleteStep{parent, {"GET", subscriptionDeleteOffers, 206, `{}`}}},
		{"null offers", []subscriptionDeleteStep{parent, subscriptionDeleteInventory(`{"subscriptionOffers":null}`)}},
		{"unexpected field", []subscriptionDeleteStep{parent, subscriptionDeleteInventory(`{"offers":[]}`)}},
		{"truncated", capped},
		{"orphan offer despite omitted plans", []subscriptionDeleteStep{parent, subscriptionDeleteInventory(`{"subscriptionOffers":[` + draftSubscriptionOffer + `]}`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := subscriptionDeleteAPI(t, "", tc.steps...)
			res, err := runDeleteSubscription(t.Context(), newTestClient(t, api), DeleteSubscriptionArgs{ProductID: "premium"})
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("preview = %+v, err = %v", res, err)
			}
		})
	}
}

func TestDeleteSubscriptionStale(t *testing.T) {
	draft := allDraftSubscription()
	change := func(from, to string) string { return strings.Replace(draft, from, to, 1) }
	for _, tc := range []struct{ name, latest, offers string }{
		{"listed benefit", change("Full access", "Updated"), "{}"},
		{"settings", change("JP", "GB"), "{}"},
		{"region version", change("2026/01", "2026/02"), "{}"},
		{"plans removed", emptySubscriptionForDelete, "{}"},
		{"plan published", draftPlanSubscription(), "{}"},
		{"second plan price", change("999", "1099"), "{}"},
		{"terms", change("P3D", "P4D"), "{}"},
		{"availability", change("true", "false"), "{}"},
		{"new offer", draft, `{"subscriptionOffers":[` + draftSubscriptionOffer + `]}`},
		{"failed inventory", draft, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := subscriptionDeleteAPI(t, "", subscriptionDeleteRead(draft), subscriptionDeleteInventory("{}"), subscriptionDeleteRead(tc.latest), subscriptionDeleteInventory(tc.offers))
			c := newTestClient(t, api)
			token := stageSubscriptionDelete(t, c, api, "", 2)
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

func TestDeleteSubscriptionFailure(t *testing.T) {
	parent := subscriptionDeleteRead(allDraftSubscription())
	offers := subscriptionDeleteInventory("{}")
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"published history", 400, `{"error":{"code":400,"message":"base plan previously published"}}`, "previously published"},
		{"denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"redirect", 307, "", ""},
		{"pending", 202, "{}", ""},
		{"ambiguous", 200, `{"errors":[{}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := subscriptionDeleteAPI(t, "", parent, offers, parent, offers, subscriptionDeleteStep{"DELETE", pricedSubscriptionPath, tc.status, tc.body})
			c := newTestClient(t, api)
			token := stageSubscriptionDelete(t, c, api, "", 2)
			res, err := runDeleteSubscription(t.Context(), c, DeleteSubscriptionArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "premium") {
				t.Fatalf("confirmation = %+v, err = %v", res, err)
			}
			checkSubscriptionDelete(t, c, api, token, 2, false)
		})
	}
}

func TestDeleteSubscriptionRespectsPlanGuard(t *testing.T) {
	isolateState(t)
	parent := subscriptionDeleteRead(allDraftSubscription())
	offers := subscriptionDeleteInventory("{}")
	api := subscriptionDeleteAPI(t, "", parent, offers, parent, offers)
	c := newTestClient(t, api)
	token := stageSubscriptionDelete(t, c, api, "", 2)
	t.Setenv("PLAY_BLOCKED_OPS", "delete_base_plan")
	if res, err := runConfirm(t.Context(), c, token); err == nil || res.Applied || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked parent confirmation = %+v, err = %v", res, err)
	}
	previewClient := newTestClient(t, subscriptionDeleteAPI(t, "", parent, offers))
	t.Setenv("PLAY_BLOCKED_OPS", "delete_base_plan")
	if res, err := runDeleteSubscription(t.Context(), previewClient, DeleteSubscriptionArgs{ProductID: "premium"}); err == nil || res.ConfirmToken != "" || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked parent preview = %+v, err = %v", res, err)
	}
}

func TestDeleteSubscriptionGuardsAndLock(t *testing.T) {
	isolateState(t)
	parent := subscriptionDeleteRead(allDraftSubscription())
	offers := subscriptionDeleteInventory("{}")
	api := subscriptionDeleteAPI(t, "", parent, offers, parent, offers)
	c := newTestClient(t, api)
	token := stageSubscriptionDelete(t, c, api, "", 2)
	t.Setenv("PLAY_BLOCKED_OPS", "delete_subscription")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runDeleteSubscription(t.Context(), c, DeleteSubscriptionArgs{ProductID: "premium"})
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

func TestDeleteSubscriptionLargeCoverage(t *testing.T) {
	isolateState(t)
	var regions []string
	for n := range 110 {
		code := string([]byte{'K' + byte(n/26), 'A' + byte(n%26)})
		regions = append(regions, `{"regionCode":"`+code+`","price":{"currencyCode":"USD","units":"5"}}`)
	}
	parent := strings.ReplaceAll(allDraftSubscription(), `"regionalConfigs":[`, `"regionalConfigs":[`+strings.Join(regions, ",")+",")
	changed := strings.Replace(parent, `"units":"5"`, `"units":"7"`, 1)
	api := subscriptionDeleteAPI(t, "", subscriptionDeleteRead(parent), subscriptionDeleteInventory("{}"), subscriptionDeleteRead(changed), subscriptionDeleteInventory("{}"))
	c := newTestClient(t, api)
	token := stageSubscriptionDelete(t, c, api, "", 2, "monthly", "yearly", "Available: IN", "KA,KB", "OF", "play_subscription")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "changed") || len(api.calls()) != 4 {
		t.Fatalf("expected hidden price drift to block DELETE, got %v, %v", err, api.calls())
	}
}
