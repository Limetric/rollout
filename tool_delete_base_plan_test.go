package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const deleteBasePlanPath = pricedSubscriptionPath + "/basePlans/monthly"

func draftPlanSubscription() string {
	return strings.NewReplacer(`"basePlans":`, `"regionsVersion":{"version":"2026/01"},"basePlans":`, `"state":"ACTIVE"`, `"state":"DRAFT"`).Replace(pricedSubscription)
}

type planDeletionFake struct {
	pkg, parent, latestParent string
	parentStatus              int
	pages, latestPages        []string
	deleteStatus              int
	deleteBody                string
}

func (f planDeletionFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.parent == "" {
		f.parent = draftPlanSubscription()
	}
	if f.parentStatus == 0 {
		f.parentStatus = 200
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	path := replacePkg(deleteBasePlanPath)
	var reads, page atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			t.Errorf("%s %s has a body", r.Method, r.RequestURI)
		}
		switch {
		case r.Method == "GET" && r.RequestURI == replacePkg(pricedSubscriptionPath):
			page.Store(0)
			parent := f.parent
			if reads.Add(1) > 1 && f.latestParent != "" {
				parent = f.latestParent
			}
			writeJSON(w, f.parentStatus, replacePkg(parent))
		case r.Method == "GET" && r.URL.Path == path+"/offers":
			pages := f.pages
			if reads.Load() > 1 && f.latestPages != nil {
				pages = f.latestPages
			}
			i := int(page.Add(1)) - 1
			want := path + "/offers"
			if i > 0 {
				want += fmt.Sprintf("?pageToken=p%%2B%d", i)
			}
			if reads.Load() == 0 || i >= max(1, len(pages)) || r.RequestURI != want {
				t.Errorf("unexpected offer page %s (index %d)", r.RequestURI, i)
				w.WriteHeader(400)
				return
			}
			if len(pages) == 0 {
				writeJSON(w, 200, `{}`)
				return
			}
			switch pages[i] {
			case "denied":
				writeJSON(w, 403, `{"error":{"code":403,"message":"permission denied"}}`)
			case "partial":
				writeJSON(w, 206, `{"subscriptionOffers":[]}`)
			case "null offers":
				writeJSON(w, 200, `{"subscriptionOffers":null}`)
			case "unexpected field":
				writeJSON(w, 200, `{"offers":[]}`)
			case "null":
				writeJSON(w, 200, `null`)
			case "malformed":
				writeJSON(w, 200, `{"subscriptionOffers":{}}`)
			default:
				next := ""
				if i+1 < len(pages) {
					next = fmt.Sprintf(`,"nextPageToken":"p+%d"`, i+1)
				}
				writeJSON(w, 200, `{"subscriptionOffers":[`+replacePkg(pages[i])+`]`+next+`}`)
			}
		case r.Method == "DELETE" && r.RequestURI == path && f.deleteStatus != 0:
			if f.deleteStatus == 307 {
				w.Header().Set("Location", "/other-plan")
			}
			writeJSON(w, f.deleteStatus, f.deleteBody)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageBasePlanDeletion(t *testing.T, c *Client, api *fakePlayAPI, pkg string, pages int) string {
	t.Helper()
	first, err := runDeleteBasePlan(t.Context(), c, DeleteBasePlanArgs{PackageName: pkg, ProductID: "premium", BasePlanID: "monthly"})
	seen := api.seen()
	if err != nil || first.Applied || first.ConfirmToken == "" || len(seen) != 1+pages {
		t.Fatalf("preview = %+v, err = %v, calls = %v", first, err, api.calls())
	}
	for _, req := range seen {
		if req.Method != "GET" || req.Body != "" {
			t.Fatalf("invalid preview call: %+v", req)
		}
	}
	second, err := runDeleteBasePlan(t.Context(), c, DeleteBasePlanArgs{Confirm: first.ConfirmToken})
	if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == first.ConfirmToken || len(api.calls()) != len(seen) {
		t.Fatalf("first confirmation = %+v, err = %v, calls = %v", second, err, api.calls())
	}
	if pkg == "" {
		pkg = "com.example.app"
	}
	path := strings.TrimPrefix(strings.Replace(deleteBasePlanPath, "com.example.app", pkg, 1), "/androidpublisher/v3/")
	for _, warning := range []string{first.Preview, second.Preview} {
		for _, want := range []string{path, "DRAFT", "P1M", "P3D", "featured", "IN: INR 149, new subscribers: true", "US: USD 3.99, new subscribers: false", "DE: EUR 5", "No dependent offers", "irreversible", "hours", "sibling"} {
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

func checkPlanDeletion(t *testing.T, api *fakePlayAPI, token string, pages int, applied bool) {
	t.Helper()
	seen := api.seen()
	reads := 1 + pages
	if len(seen) != 2*reads+1 || seen[2*reads].Method != "DELETE" || seen[2*reads].Body != "" {
		t.Fatalf("requests = %v", api.calls())
	}
	for i := range reads {
		if seen[i+reads].Method != "GET" || seen[i+reads].RequestURI != seen[i].RequestURI {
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
	if item.Tool != "delete_base_plan" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestDeleteBasePlan(t *testing.T) {
	for _, tc := range []struct {
		name, pkg string
		pages     []string
		status    int
		body      string
	}{
		{"configured package", "", nil, 200, "{}"},
		{"override with two empty pages", "com.other.app", []string{"", ""}, 204, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			// Listing and sibling plan edits must survive a targeted delete.
			latest := strings.NewReplacer("Premium", "Updated", `"units":"999"`, `"units":"1099"`).Replace(draftPlanSubscription())
			api := planDeletionFake{pkg: tc.pkg, latestParent: latest, pages: tc.pages, deleteStatus: tc.status, deleteBody: tc.body}.server(t)
			c := newTestClient(t, api)
			pages := max(1, len(tc.pages))
			token := stageBasePlanDeletion(t, c, api, tc.pkg, pages)
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "delete_base_plan" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused final token")
			}
			checkPlanDeletion(t, api, token, pages, true)
		})
	}
}

func TestDeleteBasePlanNoCascadeFlags(t *testing.T) {
	cmd, _, err := basePlanCmd.Find([]string{"delete"})
	if err != nil || cmd.Name() != "delete" {
		t.Fatalf("missing base-plan delete: %v", err)
	}
	for _, name := range []string{"cascade", "force"} {
		if cmd.Flags().Lookup(name) != nil {
			t.Errorf("unexpected --%s on base-plan delete", name)
		}
	}
}

func TestDeleteBasePlanInvalidIDs(t *testing.T) {
	isolateState(t)
	api := planDeletionFake{}.server(t)
	c := newTestClient(t, api)
	for _, tc := range []struct{ product, plan string }{
		{"", "monthly"}, {"premium", ""}, {strings.Repeat("x", 41), "monthly"}, {"premium", strings.Repeat("x", 64)},
		{"../premium", "monthly"}, {"premium", "-"}, {"premium", "monthly/other"}, {"premium", "monthly?force=true"},
	} {
		res, err := runDeleteBasePlan(t.Context(), c, DeleteBasePlanArgs{ProductID: tc.product, BasePlanID: tc.plan})
		if err == nil || res.Applied || res.ConfirmToken != "" {
			t.Errorf("accepted %+v", tc)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatalf("invalid requests reached Play: %v", api.calls())
	}
}

func TestDeleteBasePlanDependentOffers(t *testing.T) {
	isolateState(t)
	active := strings.NewReplacer("intro", "spring", "DRAFT", "ACTIVE", "P1M", "P2M").Replace(draftSubscriptionOffer)
	api := planDeletionFake{pages: []string{draftSubscriptionOffer, active}}.server(t)
	res, err := runDeleteBasePlan(t.Context(), newTestClient(t, api), DeleteBasePlanArgs{ProductID: "premium", BasePlanID: "monthly"})
	if err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) != 3 {
		t.Fatalf("preview = %+v, err = %v, calls = %v", res, err, api.calls())
	}
	for _, want := range []string{"intro", "DRAFT", "P1M", "INR", "49", "spring", "ACTIVE", "P2M", "separately"} {
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
			t.Errorf("missing %q: %v", want, err)
		}
	}
}

func TestDeleteBasePlanIneligible(t *testing.T) {
	change := func(from, to string) planDeletionFake {
		return planDeletionFake{parent: strings.Replace(draftPlanSubscription(), from, to, 1)}
	}
	for _, tc := range []struct {
		name string
		fake planDeletionFake
	}{
		{"not found", planDeletionFake{parentStatus: 404, parent: `{"error":{"code":404,"message":"not found"}}`}},
		{"denied", planDeletionFake{parentStatus: 403, parent: `{"error":{"code":403,"message":"permission denied"}}`}},
		{"partial parent", planDeletionFake{parentStatus: 206}},
		{"missing package", change(`"packageName":"com.example.app",`, "")},
		{"missing id", change(`"productId":"premium",`, "")},
		{"wrong id", change("premium", "other")},
		{"archived", change(`"basePlans":`, `"archived":true,"basePlans":`)},
		{"missing plan", change("monthly", "weekly")},
		{"duplicate plan", change("yearly", "monthly")},
		{"active", change("DRAFT", "ACTIVE")},
		{"inactive", change("DRAFT", "INACTIVE")},
		{"unknown state", change("DRAFT", "UNKNOWN")},
		{"unknown kind", change("autoRenewingBasePlanType", "unknownType")},
		{"ambiguous kind", change(`"autoRenewingBasePlanType":`, `"prepaidBasePlanType":{"billingPeriodDuration":"P1M"},"autoRenewingBasePlanType":`)},
		{"missing period", change("billingPeriodDuration", "omitted")},
		{"duplicate region", change(`"US"`, `"IN"`)},
		{"missing prices", change("regionalConfigs", "omitted")},
		{"missing price", change(`"price"`, `"omitted"`)},
		{"denied later page", planDeletionFake{pages: []string{"", "denied"}}},
		{"partial page", planDeletionFake{pages: []string{"partial"}}},
		{"null page", planDeletionFake{pages: []string{"null"}}},
		{"null offers", planDeletionFake{pages: []string{"null offers"}}},
		{"unexpected field", planDeletionFake{pages: []string{"unexpected field"}}},
		{"malformed page", planDeletionFake{pages: []string{"malformed"}}},
		{"capped pages", planDeletionFake{pages: make([]string, maxPages+1)}},
		{"draft only", planDeletionFake{pages: []string{draftSubscriptionOffer}}},
		{"wrong plan offer", planDeletionFake{pages: []string{strings.Replace(draftSubscriptionOffer, "monthly", "yearly", 1)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			res, err := runDeleteBasePlan(t.Context(), newTestClient(t, api), DeleteBasePlanArgs{ProductID: "premium", BasePlanID: "monthly"})
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("preview = %+v, err = %v", res, err)
			}
		})
	}
}

func TestDeleteBasePlanStale(t *testing.T) {
	change := func(from, to string) string { return strings.Replace(draftPlanSubscription(), from, to, 1) }
	for _, tc := range []struct {
		name, latest string
		pages        []string
	}{
		{"activated", change("DRAFT", "ACTIVE"), nil},
		{"removed", change("monthly", "weekly"), nil},
		{"price", change("990000000", "990000001"), nil},
		{"region version", change("2026/01", "2026/02"), nil},
		{"availability", change("true", "false"), nil},
		{"terms", change("P3D", "P4D"), nil},
		{"tags", change("featured", "new"), nil},
		{"unmodeled setting", change(`"state":"DRAFT"`, `"state":"DRAFT","futureSetting":true`), nil},
		{"new offer on second page", "", []string{"", draftSubscriptionOffer}},
		{"failed page", "", []string{"", "denied"}},
		{"truncated", "", make([]string, maxPages+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := planDeletionFake{latestParent: tc.latest, latestPages: tc.pages}.server(t)
			c := newTestClient(t, api)
			token := stageBasePlanDeletion(t, c, api, "", 1)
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

func TestDeleteBasePlanFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"redirect", 307, "", ""},
		{"pending", 202, "{}", ""},
		{"empty", 200, "", ""},
		{"null", 200, "null", ""},
		{"malformed", 200, "{", ""},
		{"unexpected", 200, `{"errors":[{}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := planDeletionFake{deleteStatus: tc.status, deleteBody: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stageBasePlanDeletion(t, c, api, "", 1)
			res, err := runDeleteBasePlan(t.Context(), c, DeleteBasePlanArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "monthly") {
				t.Fatalf("confirmation = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused token after failed submission")
			}
			checkPlanDeletion(t, api, token, 1, false)
		})
	}
}

func TestDeleteBasePlanGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := planDeletionFake{}.server(t)
	c := newTestClient(t, api)
	token := stageBasePlanDeletion(t, c, api, "", 1)
	t.Setenv("PLAY_BLOCKED_OPS", "delete_base_plan")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runDeleteBasePlan(t.Context(), c, DeleteBasePlanArgs{ProductID: "premium", BasePlanID: "monthly"})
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

func TestDeleteBasePlanLargeInventory(t *testing.T) {
	isolateState(t)
	var offers []string
	for n := range 40 {
		offers = append(offers, strings.Replace(draftSubscriptionOffer, "intro", fmt.Sprintf("sale-%02d", n), 1))
	}
	api := planDeletionFake{pages: offers}.server(t)
	res, err := runDeleteBasePlan(t.Context(), newTestClient(t, api), DeleteBasePlanArgs{ProductID: "premium", BasePlanID: "monthly"})
	if err == nil || res.Applied || res.ConfirmToken != "" || len(err.Error()) > 2000 || !strings.Contains(err.Error(), "play_subscription") {
		t.Fatalf("expected compact blocker report, got %v", err)
	}
	for n := range offers {
		if !strings.Contains(err.Error(), fmt.Sprintf("sale-%02d (DRAFT) 2xP1M", n)) {
			t.Errorf("missing offer %d", n)
		}
	}
}
