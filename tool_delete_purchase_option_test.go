package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const optionDeletePath = offerProductPath + "/purchaseOptions:batchDelete"

func deleteOptionArgs(cascade bool) DeletePurchaseOptionArgs {
	return DeletePurchaseOptionArgs{ProductID: "premium", PurchaseOptionID: "buy-now", Cascade: cascade}
}

// Verify the exact single-target body, including an explicit false when
// the cascade switch was supplied but the inventory was empty.
func optionDeleteAPI(t *testing.T, pkg, product string, force bool, status int, body string) *fakePlayAPI {
	t.Helper()
	if pkg == "" {
		pkg = "com.example.app"
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", pkg) }
	var reads atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.ContentLength != 0 {
			t.Errorf("unexpected GET body: %d bytes", r.ContentLength)
		}
		switch {
		case r.Method == "GET" && r.RequestURI == replacePkg(offerProductPath):
			latest := product
			if reads.Add(1) > 1 {
				latest = strings.NewReplacer("Premium", "Updated", `"units":"9"`, `"units":"10"`).Replace(product)
			}
			writeJSON(w, 200, replacePkg(latest))
		case r.Method == "GET" && r.RequestURI == replacePkg(productOffersPath):
			if !force {
				writeJSON(w, 200, `{}`)
				return
			}
			writeJSON(w, 200, replacePkg(`{"oneTimeProductOffers":[`+draftDiscount+`],"nextPageToken":"a+b"}`))
		case force && r.Method == "GET" && r.RequestURI == replacePkg(productOffersPath+"?pageToken=a%2Bb"):
			reward := strings.Replace(draftReward, "early", "bonus", 1)
			writeJSON(w, 200, replacePkg(`{"oneTimeProductOffers":[`+reward+`]}`))
		case r.Method == "POST" && r.RequestURI == replacePkg(optionDeletePath):
			expected := replacePkg(fmt.Sprintf(`{"requests":[{%s,"force":%t}]}`, offerParent, force))
			var got, want any
			if json.Unmarshal([]byte(expected), &want) != nil || json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("batchDelete = %v, want %s", got, expected)
			}
			if status == 307 {
				w.Header().Set("Location", "/other-option")
			}
			writeJSON(w, status, body)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageOptionDeletion(t *testing.T, c *Client, api *fakePlayAPI, args DeletePurchaseOptionArgs, pages int, terms ...string) string {
	t.Helper()
	first, err := runDeletePurchaseOption(t.Context(), c, args)
	seen := api.seen()
	if err != nil || first.Applied || first.ConfirmToken == "" || len(seen) != 1+pages || !strings.HasSuffix(seen[0].RequestURI, "/oneTimeProducts/premium") {
		t.Fatalf("preview = %+v, err = %v, calls = %v", first, err, api.calls())
	}
	for _, req := range seen {
		if req.Method != "GET" {
			t.Fatalf("write during preview: %+v", req)
		}
	}
	second, err := runConfirm(t.Context(), c, first.ConfirmToken)
	if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == first.ConfirmToken || len(api.calls()) != len(seen) {
		t.Fatalf("first confirmation = %+v, err = %v, calls = %v", second, err, api.calls())
	}
	pkg := args.PackageName
	if pkg == "" {
		pkg = "com.example.app"
	}
	path := strings.TrimPrefix(strings.Replace(productOffersPath, "com.example.app", pkg, 1), "/androidpublisher/v3/")
	path = strings.TrimSuffix(path, "/offers")
	for _, warning := range []string{first.Preview, second.Preview} {
		for _, want := range append(terms, path, "DRAFT", "irreversible", "hours", "US: USD 5.000000001", "sibling", "No pending orders will be cancelled") {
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

func checkOptionDeletion(t *testing.T, api *fakePlayAPI, token string, pages int, applied bool) {
	t.Helper()
	seen := api.seen()
	if len(seen) != 2*(1+pages)+1 || seen[len(seen)-1].Method != "POST" {
		t.Fatalf("requests = %v", api.calls())
	}
	for i := 0; i <= pages; i++ {
		if seen[i+pages+1].Method != "GET" || seen[i+pages+1].RequestURI != seen[i].RequestURI {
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
	if item.Tool != "delete_purchase_option" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestDeletePurchaseOption(t *testing.T) {
	draft := optionWithState("DRAFT")
	rent := strings.Replace(draft, `"buyOption":{}`, `"rentOption":{"rentalPeriod":"P2D","expirationPeriod":"P30D"}`, 1)
	for _, tc := range []struct {
		name, pkg, product string
		cascade, force     bool
		status             int
		body               string
		terms              []string
	}{
		{"no offers", "", draft, false, false, 200, "{}", []string{"DRAFT buy", "No dependent offers"}},
		{"cascade without offers", "", rent, true, false, 204, "", []string{"DRAFT rent", "No dependent offers"}},
		{"two dependent offers", "com.other.app", draft, true, true, 200, "{}", []string{"every dependent offer (2 total)", "DRAFT discounted offer early", "0.2", "DRAFT game_reward offer bonus", "free", "after the final check"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionDeleteAPI(t, tc.pkg, tc.product, tc.force, tc.status, tc.body)
			c := newTestClient(t, api)
			args := deleteOptionArgs(tc.cascade)
			args.PackageName = tc.pkg
			pages := 1
			if tc.force {
				pages = 2
			}
			token := stageOptionDeletion(t, c, api, args, pages, tc.terms...)
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "delete_purchase_option" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused final token")
			}
			checkOptionDeletion(t, api, token, pages, true)
		})
	}
}

func TestDeletePurchaseOptionInvalidArgs(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) })
	c := newTestClient(t, api)
	for _, tc := range []struct{ product, option string }{
		{"", "buy-now"}, {"premium", ""}, {"../premium", "buy-now"}, {"premium", "-"}, {"premium", "foo:delete"},
	} {
		res, err := runDeletePurchaseOption(t.Context(), c, DeletePurchaseOptionArgs{ProductID: tc.product, PurchaseOptionID: tc.option})
		if err == nil || res.Applied || res.ConfirmToken != "" {
			t.Errorf("accepted %+v", tc)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatalf("invalid requests reached Play: %v", api.calls())
	}
}

func lastDraftOption() string {
	prefix, _, _ := strings.Cut(optionWithState("DRAFT"), ",\n {\"purchaseOptionId\":\"sibling\"")
	return prefix + "]}"
}

func TestDeletePurchaseOptionIneligible(t *testing.T) {
	draft := optionWithState("DRAFT")
	for _, tc := range []struct {
		name, product string
		pages         []string
		cascade       bool
	}{
		{"active", preOrderProduct, nil, false},
		{"inactive", optionWithState("INACTIVE"), nil, false},
		{"published", optionWithState("INACTIVE_PUBLISHED"), nil, false},
		{"unknown state", optionWithState("UNKNOWN"), nil, false},
		{"last option", lastDraftOption(), nil, true},
		{"missing", strings.Replace(draft, "buy-now", "other", 1), nil, false},
		{"duplicate", strings.Replace(draft, "sibling", "buy-now", 1), nil, false},
		{"wrong app", strings.Replace(draft, "com.example.app", "com.other.app", 1), nil, false},
		{"invalid price", strings.Replace(draft, `"units":"5"`, `"units":"oops"`, 1), nil, false},
		{"no explicit cascade", "", []string{draftDiscount}, false},
		{"active preorder on later page", "", []string{draftDiscount, strings.Replace(activePreOrder, "early", "launch", 1)}, true},
		{"inactive offer", "", []string{strings.Replace(draftDiscount, "DRAFT", "INACTIVE", 1)}, true},
		{"wrong parent", "", []string{strings.Replace(draftDiscount, "buy-now", "sibling", 1)}, true},
		{"duplicate offer", "", []string{draftDiscount, draftReward}, true},
		{"unknown kind", "", []string{strings.Replace(draftReward, "gameRewardOffer", "futureOffer", 1)}, true},
		{"denied page", "", []string{draftDiscount, "denied"}, true},
		{"partial page", "", []string{"partial"}, true},
		{"truncated", "", make([]string, maxPages+1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionStateFake{product: tc.product, pages: tc.pages}.server(t)
			res, err := runDeletePurchaseOption(t.Context(), newTestClient(t, api), deleteOptionArgs(tc.cascade))
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("ineligible preview = %+v, err = %v", res, err)
			}
			if tc.name == "no explicit cascade" && !strings.Contains(err.Error(), "cascade") {
				t.Errorf("missing remediation: %v", err)
			}
		})
	}
}

func TestDeletePurchaseOptionStale(t *testing.T) {
	draft := optionWithState("DRAFT")
	parent := func(from, to string) string { return strings.Replace(draft, from, to, 1) }
	change := func(from, to string) []string { return []string{strings.Replace(draftDiscount, from, to, 1)} }
	for _, tc := range []struct {
		name, product string
		pages         []string
	}{
		{"activated", preOrderProduct, nil},
		{"now last", lastDraftOption(), nil},
		{"price", parent(`"nanos":1`, `"nanos":2`), nil},
		{"region version", parent("2022/02", "2026/01"), nil},
		{"availability", parent("AVAILABLE", "NO_LONGER_AVAILABLE"), nil},
		{"legacy", parent(`"buyOption":{}`, `"buyOption":{"legacyCompatible":true}`), nil},
		{"offer removed", "", []string{}},
		{"offer added", "", []string{draftDiscount, strings.Replace(draftReward, "early", "bonus", 1)}},
		{"offer replaced", "", change("early", "other")},
		{"offer activated", "", change("DRAFT", "ACTIVE")},
		{"offer terms", "", change("0.2", "0.3")},
		{"offer version", "", change("2022/02", "2026/01")},
		{"failed page", "", []string{draftDiscount, "denied"}},
		{"truncated", "", make([]string, maxPages+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionStateFake{latestProduct: tc.product, pages: []string{draftDiscount}, latestPages: tc.pages}.server(t)
			c := newTestClient(t, api)
			token := stageOptionDeletion(t, c, api, deleteOptionArgs(true), 1)
			res, err := runDeletePurchaseOption(t.Context(), c, DeletePurchaseOptionArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") {
				t.Fatalf("stale confirmation = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused stale token")
			}
		})
	}
	for _, cascade := range []bool{false, true} {
		t.Run(fmt.Sprintf("first offer appears cascade=%t", cascade), func(t *testing.T) {
			isolateState(t)
			api := optionStateFake{latestPages: []string{draftDiscount}}.server(t)
			c := newTestClient(t, api)
			token := stageOptionDeletion(t, c, api, deleteOptionArgs(cascade), 1)
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") || len(api.calls()) != 4 {
				t.Fatalf("confirmation = %+v, err = %v, calls = %v", res, err, api.calls())
			}
		})
	}
}

func TestDeletePurchaseOptionFailure(t *testing.T) {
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
			api := optionDeleteAPI(t, "", optionWithState("DRAFT"), false, tc.status, tc.body)
			c := newTestClient(t, api)
			token := stageOptionDeletion(t, c, api, deleteOptionArgs(false), 1)
			res, err := runDeletePurchaseOption(t.Context(), c, DeletePurchaseOptionArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "buy-now") {
				t.Fatalf("confirmation = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused token after failed submission")
			}
			checkOptionDeletion(t, api, token, 1, false)
		})
	}
}

func TestDeletePurchaseOptionGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := optionStateFake{}.server(t)
	c := newTestClient(t, api)
	args := deleteOptionArgs(false)
	token := stageOptionDeletion(t, c, api, args, 1)
	t.Setenv("PLAY_BLOCKED_OPS", "delete_purchase_option")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runDeletePurchaseOption(t.Context(), c, args)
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

func TestDeletePurchaseOptionCascadeRespectsOfferGuard(t *testing.T) {
	isolateState(t)
	api := optionStateFake{pages: []string{draftDiscount}}.server(t)
	c := newTestClient(t, api)
	args := deleteOptionArgs(true)
	token := stageOptionDeletion(t, c, api, args, 1)
	t.Setenv("PLAY_BLOCKED_OPS", "delete_product_offer")
	if res, err := runConfirm(t.Context(), c, token); err == nil || res.Applied || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked cascade confirmation = %+v, err = %v", res, err)
	}
	if res, err := runDeletePurchaseOption(t.Context(), c, args); err == nil || res.ConfirmToken != "" || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked cascade preview = %+v, err = %v", res, err)
	}
}

func TestDeletePurchaseOptionBlockedCascade(t *testing.T) {
	isolateState(t)
	api := optionStateFake{pages: []string{draftDiscount}}.server(t)
	c := newTestClient(t, api)
	args := deleteOptionArgs(true)
	token := stageOptionDeletion(t, c, api, args, 1)
	t.Setenv("PLAY_BLOCKED_OPS", "delete_product_offer")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "delete_product_offer") {
		t.Fatalf("blocked offer deletion: %v", err)
	}
	if result, err := runDeletePurchaseOption(t.Context(), c, args); err == nil || result.ConfirmToken != "" || !strings.Contains(err.Error(), "delete_product_offer") {
		t.Fatalf("blocked preview: %+v, %v", result, err)
	}
}

func TestDeletePurchaseOptionAmbiguousInventory(t *testing.T) {
	for _, body := range []string{`{"oneTimeProductOffers":null}`, `{"error":"unavailable"}`, `{"oneTimeProductOffers":[` + draftDiscount + `],"partial":true}`} {
		isolateState(t)
		api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.RequestURI == offerProductPath {
				writeJSON(w, 200, optionWithState("DRAFT"))
				return
			}
			writeJSON(w, 200, body)
		})
		if result, err := runDeletePurchaseOption(t.Context(), newTestClient(t, api), deleteOptionArgs(true)); err == nil || result.ConfirmToken != "" {
			t.Fatalf("accepted inventory %s", body)
		}
	}
}
