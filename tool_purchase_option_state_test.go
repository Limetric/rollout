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

const optionStatePath = offerProductPath + "/purchaseOptions:batchUpdateStates"

func optionStateArgs(state string) SetPurchaseOptionStateArgs {
	return SetPurchaseOptionStateArgs{ProductID: "premium", PurchaseOptionID: "buy-now", State: state}
}

func optionWithState(state string) string {
	return strings.Replace(preOrderProduct, "ACTIVE", state, 1)
}

func optionStateResult(product string) string {
	return `{"oneTimeProducts":[` + product + `]}`
}

// Each product read starts a new offer walk. An empty inventory still takes
// one page, and must not trigger another read of the already verified parent.
type optionStateFake struct {
	pkg, product, latestProduct string
	pages, latestPages          []string
	action, response            string
	status                      int
}

func (f optionStateFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.product == "" {
		f.product = optionWithState("DRAFT")
	}
	if f.status == 0 {
		f.status = 200
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	var reads, page atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.ContentLength != 0 {
			t.Errorf("unexpected GET body: %d bytes", r.ContentLength)
		}
		switch {
		case r.Method == "GET" && r.RequestURI == replacePkg(offerProductPath):
			page.Store(0)
			product := f.product
			if reads.Add(1) > 1 && f.latestProduct != "" {
				product = f.latestProduct
			}
			writeJSON(w, 200, replacePkg(product))
		case r.Method == "GET" && r.URL.Path == replacePkg(productOffersPath):
			pages := f.pages
			if reads.Load() > 1 && f.latestPages != nil {
				pages = f.latestPages
			}
			i := int(page.Add(1)) - 1
			uri := replacePkg(productOffersPath)
			if i > 0 {
				uri += fmt.Sprintf("?pageToken=p%%2B%d", i)
			}
			if reads.Load() == 0 || r.RequestURI != uri || i >= max(1, len(pages)) {
				t.Errorf("unexpected offer page %s (index %d)", r.RequestURI, i)
				w.WriteHeader(400)
				return
			}
			if len(pages) == 0 {
				writeJSON(w, 200, `{}`)
				return
			}
			if pages[i] == "partial" {
				writeJSON(w, 206, `{"oneTimeProductOffers":[]}`)
				return
			}
			if pages[i] == "denied" {
				writeJSON(w, 403, `{"error":{"code":403,"message":"permission denied"}}`)
				return
			}
			next := ""
			if i+1 < len(pages) {
				next = fmt.Sprintf(`,"nextPageToken":"p+%d"`, i+1)
			}
			writeJSON(w, 200, `{"oneTimeProductOffers":[`+replacePkg(pages[i])+`]`+next+`}`)
		case f.action != "" && r.Method == "POST" && r.RequestURI == replacePkg(optionStatePath):
			expected := replacePkg(`{"requests":[{"` + f.action + `PurchaseOptionRequest":{` + offerParent + `}}]}`)
			var got, want any
			if json.Unmarshal([]byte(expected), &want) != nil || json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("batchUpdateStates = %v, want %s", got, expected)
			}
			if f.status == 307 {
				w.Header().Set("Location", "/other-option")
			}
			writeJSON(w, f.status, replacePkg(f.response))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func previewOptionState(t *testing.T, c *Client, api *fakePlayAPI, args SetPurchaseOptionStateArgs, pages int) WriteResult {
	t.Helper()
	res, err := runSetPurchaseOptionState(t.Context(), c, args)
	if err != nil || res.Applied || res.ConfirmToken == "" || len(api.calls()) != 1+pages {
		t.Fatalf("preview = %+v, err = %v, calls = %v", res, err, api.calls())
	}
	for _, req := range api.seen() {
		if req.Method != "GET" {
			t.Fatalf("write during preview: %+v", req)
		}
	}
	return res
}

func checkOptionStateAudit(t *testing.T, token string, applied bool) {
	t.Helper()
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
	if item.Tool != "set_purchase_option_state" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestSetPurchaseOptionState(t *testing.T) {
	for _, tc := range []struct {
		name, from, to, action, pkg, kind string
		legacy                            bool
	}{
		{"draft", "DRAFT", "ACTIVE", "activate", "", "buy", false},
		{"reactivate rent", "INACTIVE", "ACTIVE", "activate", "com.other.app", "rent", false},
		{"migrated", "INACTIVE_PUBLISHED", "ACTIVE", "activate", "", "buy", true},
		{"deactivate", "ACTIVE", "INACTIVE", "deactivate", "", "buy", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			product := optionWithState(tc.from)
			if tc.kind == "rent" {
				product = strings.Replace(product, `"buyOption":{}`, `"rentOption":{"rentalPeriod":"P2D","expirationPeriod":"P30D"}`, 1)
			}
			if tc.legacy {
				product = strings.Replace(product, `"buyOption":{}`, `"buyOption":{"legacyCompatible":true}`, 1)
			}
			latest := strings.NewReplacer("Premium", "Updated", `"units":"9"`, `"units":"10"`).Replace(product)
			updated := strings.Replace(latest, tc.from, tc.to, 1)
			pages := []string{draftDiscount, strings.NewReplacer("early", "bonus", "DRAFT", "INACTIVE").Replace(draftReward)}
			if tc.name == "draft" {
				pages = nil
			}
			// Reordering pages alone does not change the affected offers.
			var latestPages []string
			if len(pages) == 2 {
				latestPages = []string{pages[1], pages[0]}
			}
			api := optionStateFake{
				pkg: tc.pkg, product: product, latestProduct: latest,
				pages: pages, latestPages: latestPages,
				action: tc.action, response: optionStateResult(updated),
			}.server(t)
			c := newTestClient(t, api)
			args := optionStateArgs(strings.ToLower(tc.to))
			args.PackageName = tc.pkg
			n := max(1, len(pages))
			preview := previewOptionState(t, c, api, args, n)
			pkg := tc.pkg
			if pkg == "" {
				pkg = "com.example.app"
			}
			want := []string{"applications/" + pkg + "/oneTimeProducts/premium/purchaseOptions/buy-now", tc.kind, tc.from + " → " + tc.to, "hours"}
			if tc.kind == "buy" {
				want = append(want, fmt.Sprintf("legacyCompatible): %t", tc.legacy))
			}
			if tc.from == "INACTIVE_PUBLISHED" {
				want = append(want, "backwards compatibility")
			}
			if tc.action == "deactivate" {
				want = append(want, "Stop new purchases", "Existing purchases remain unchanged")
			}
			if len(pages) > 0 {
				want = append(want, "early: discounted DRAFT", "bonus: game_reward INACTIVE")
			}
			for _, term := range want {
				if !strings.Contains(strings.ToLower(preview.Preview), strings.ToLower(term)) {
					t.Errorf("missing %q in preview: %s", term, preview.Preview)
				}
			}
			token := preview.ConfirmToken
			if tc.action == "deactivate" {
				second, err := runSetPurchaseOptionState(t.Context(), c, SetPurchaseOptionStateArgs{Confirm: token})
				if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == token || len(api.calls()) != n+1 {
					t.Fatalf("first confirmation = %+v, err = %v, calls = %v", second, err, api.calls())
				}
				if _, err := runConfirm(t.Context(), c, token); err == nil {
					t.Fatal("reused first token")
				}
				token = second.ConfirmToken
			}
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "set_purchase_option_state" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused final token")
			}
			seen := api.seen()
			if len(seen) != 2*(1+n)+1 || seen[n+1].Path != seen[0].Path || seen[len(seen)-1].Method != "POST" {
				t.Fatalf("unexpected requests: %v", api.calls())
			}
			checkOptionStateAudit(t, token, true)
		})
	}
}

func TestSetPurchaseOptionStateInvalidArgs(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) })
	c := newTestClient(t, api)
	for _, tc := range []struct{ product, option, state string }{
		{"", "buy-now", "active"}, {"premium", "", "active"}, {"premium", "buy-now", ""},
		{"premium", "buy-now", "INACTIVE_PUBLISHED"}, {"premium", "buy-now", "draft"},
		{"../premium", "buy-now", "active"}, {"premium", "-", "inactive"}, {"premium", "foo:activate", "active"},
	} {
		res, err := runSetPurchaseOptionState(t.Context(), c, SetPurchaseOptionStateArgs{ProductID: tc.product, PurchaseOptionID: tc.option, State: tc.state})
		if err == nil || res.Applied || res.ConfirmToken != "" {
			t.Errorf("accepted %+v", tc)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatalf("invalid requests reached Play: %v", api.calls())
	}
}

func TestSetPurchaseOptionStateRejectsTargets(t *testing.T) {
	for _, tc := range []struct {
		name, product, state string
		pages                []string
	}{
		{"already active", preOrderProduct, "active", nil},
		{"already inactive", optionWithState("INACTIVE"), "inactive", nil},
		{"migrated deactivation", optionWithState("INACTIVE_PUBLISHED"), "inactive", nil},
		{"draft deactivation", optionWithState("DRAFT"), "inactive", nil},
		{"unknown state", optionWithState("FUTURE"), "active", nil},
		{"missing option", strings.Replace(preOrderProduct, "buy-now", "other", 1), "inactive", nil},
		{"ambiguous option", strings.Replace(preOrderProduct, "sibling", "buy-now", 1), "inactive", nil},
		{"wrong product", strings.Replace(preOrderProduct, "premium", "other", 1), "inactive", nil},
		{"malformed legacy flag", strings.Replace(preOrderProduct, `"buyOption":{}`, `"buyOption":{"legacyCompatible":"yes"}`, 1), "inactive", nil},
		{"unknown offer kind", preOrderProduct, "inactive", []string{strings.Replace(draftDiscount, "discountedOffer", "unknownOffer", 1)}},
		{"unknown offer state", preOrderProduct, "inactive", []string{strings.Replace(draftDiscount, "DRAFT", "UNKNOWN", 1)}},
		{"unknown kind", strings.Replace(preOrderProduct, "buyOption", "unknown", 1), "inactive", nil},
		{"active pre-order", preOrderProduct, "inactive", []string{activePreOrder}},
		{"wrong offer parent", preOrderProduct, "inactive", []string{strings.Replace(draftDiscount, "buy-now", "sibling", 1)}},
		{"partial page", preOrderProduct, "inactive", []string{draftDiscount, "partial"}},
		{"failed page", preOrderProduct, "inactive", []string{draftDiscount, "denied"}},
		{"page limit", preOrderProduct, "inactive", make([]string, maxPages+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionStateFake{product: tc.product, pages: tc.pages}.server(t)
			res, err := runSetPurchaseOptionState(t.Context(), newTestClient(t, api), optionStateArgs(tc.state))
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("invalid preview = %+v, err = %v", res, err)
			}
			if tc.name == "page limit" && len(api.calls()) != 1+maxPages {
				t.Fatalf("unexpected page count: %v", api.calls())
			}
		})
	}
}

func TestSetPurchaseOptionStateStale(t *testing.T) {
	product := optionWithState("DRAFT")
	parent := func(from, to string) string { return strings.Replace(product, from, to, 1) }
	change := func(from, to string) []string { return []string{strings.Replace(draftDiscount, from, to, 1)} }
	for _, tc := range []struct {
		name, product string
		pages         []string
	}{
		{"state", parent("DRAFT", "INACTIVE"), nil},
		{"no-op", preOrderProduct, nil},
		{"kind", parent("buyOption", "rentOption"), nil},
		{"legacy", parent(`"buyOption":{}`, `"buyOption":{"legacyCompatible":true}`), nil},
		{"price", parent(`"nanos":1`, `"nanos":2`), nil},
		{"region version", parent("2022/02", "2026/01"), nil},
		{"availability", parent("AVAILABLE", "NO_LONGER_AVAILABLE"), nil},
		{"offer removed", "", []string{}},
		{"offer added", "", []string{draftDiscount, strings.Replace(draftReward, "early", "bonus", 1)}},
		{"offer changed", "", change("early", "other")},
		{"offer state", "", change("DRAFT", "INACTIVE")},
		{"offer kind", "", []string{draftReward}},
		{"offer terms", "", change("0.2", "0.3")},
		{"offer version", "", change("2022/02", "2026/01")},
		{"failed page", "", []string{draftDiscount, "denied"}},
		{"truncated", "", make([]string, maxPages+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionStateFake{product: product, latestProduct: tc.product, pages: []string{draftDiscount}, latestPages: tc.pages}.server(t)
			c := newTestClient(t, api)
			preview := previewOptionState(t, c, api, optionStateArgs("active"), 1)
			res, err := runSetPurchaseOptionState(t.Context(), c, SetPurchaseOptionStateArgs{Confirm: preview.ConfirmToken})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") {
				t.Fatalf("stale confirmation = %+v, err = %v", res, err)
			}
		})
	}
}

func TestSetPurchaseOptionStateFailure(t *testing.T) {
	success := optionStateResult(preOrderProduct)
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"permission denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"redirect", 307, "", ""},
		{"pending", 202, success, ""},
		{"empty", 204, "", ""},
		{"malformed", 200, `{`, ""},
		{"missing", 200, `{}`, ""},
		{"ambiguous", 200, optionStateResult(preOrderProduct + "," + preOrderProduct), ""},
		{"partial result", 200, strings.Replace(success, "{", `{"failedRequests":[0],`, 1), ""},
		{"unchanged", 200, optionStateResult(optionWithState("DRAFT")), ""},
		{"wrong product", 200, strings.Replace(success, "premium", "other", 1), ""},
		{"wrong app", 200, strings.Replace(success, "com.example.app", "com.other.app", 1), ""},
		{"wrong option", 200, strings.Replace(success, "buy-now", "other", 1), ""},
		{"wrong kind", 200, strings.Replace(success, "buyOption", "rentOption", 1), ""},
		{"changed legacy flag", 200, strings.Replace(success, `"buyOption":{}`, `"buyOption":{"legacyCompatible":true}`, 1), ""},
		{"partial", 200, strings.Replace(success, `"oneTimeProducts":`, `"errors":[{}],"oneTimeProducts":`, 1), ""},
		{"duplicate option", 200, strings.Replace(success, "sibling", "buy-now", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := optionStateFake{action: "activate", status: tc.status, response: tc.body}.server(t)
			c := newTestClient(t, api)
			preview := previewOptionState(t, c, api, optionStateArgs("active"), 1)
			res, err := runSetPurchaseOptionState(t.Context(), c, SetPurchaseOptionStateArgs{Confirm: preview.ConfirmToken})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "buy-now") {
				t.Fatalf("confirmation = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, preview.ConfirmToken); err == nil {
				t.Fatal("reused token after failed submission")
			}
			if len(api.calls()) != 5 || !api.sawCall("POST", optionStatePath) {
				t.Fatalf("requests = %v", api.calls())
			}
			checkOptionStateAudit(t, preview.ConfirmToken, false)
		})
	}
}

func TestSetPurchaseOptionStateGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := optionStateFake{}.server(t)
	c := newTestClient(t, api)
	args := optionStateArgs("active")
	preview := previewOptionState(t, c, api, args, 1)
	t.Setenv("PLAY_BLOCKED_OPS", "set_purchase_option_state")
	if _, err := runConfirm(t.Context(), c, preview.ConfirmToken); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runSetPurchaseOptionState(t.Context(), c, args)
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
	if _, err := runConfirm(ctx, c, preview.ConfirmToken); !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != before {
		t.Fatalf("expected lock wait before reread, got %v, calls = %v", err, api.calls())
	}
}

func TestSetPurchaseOptionStatePreOrderAtFinalConfirmation(t *testing.T) {
	isolateState(t)
	api := optionStateFake{product: preOrderProduct, pages: []string{futurePreOrderDraft()}, latestPages: []string{activePreOrder}}.server(t)
	c := newTestClient(t, api)
	preview := previewOptionState(t, c, api, optionStateArgs("inactive"), 1)
	second, err := runConfirm(t.Context(), c, preview.ConfirmToken)
	if err != nil || second.Applied || second.ConfirmToken == "" || len(api.calls()) != 2 {
		t.Fatalf("first confirmation = %+v, err = %v, calls = %v", second, err, api.calls())
	}
	res, err := runConfirm(t.Context(), c, second.ConfirmToken)
	if err == nil || res.Applied || !strings.Contains(err.Error(), "pre-order") || len(api.calls()) != 4 {
		t.Fatalf("final confirmation = %+v, err = %v, calls = %v", res, err, api.calls())
	}
}

func TestSetPurchaseOptionStatePreOrderWarning(t *testing.T) {
	draft := optionWithState("DRAFT")
	rent := strings.Replace(draft, `"buyOption":{}`, `"rentOption":{"rentalPeriod":"P2D"}`, 1)
	preorder := strings.Replace(futurePreOrderDraft(), "early", "launch", 1)
	for _, tc := range []struct {
		name, product, state string
		pages                []string
		warn                 bool
	}{
		{"empty", draft, "active", nil, true},
		{"discount only", draft, "active", []string{draftDiscount}, true},
		{"pre-order on second page", draft, "active", []string{draftDiscount, preorder}, false},
		{"rent", rent, "active", nil, false},
		{"reactivation", optionWithState("INACTIVE"), "active", nil, false},
		{"deactivation", preOrderProduct, "inactive", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionStateFake{product: tc.product, pages: tc.pages}.server(t)
			result := previewOptionState(t, newTestClient(t, api), api, optionStateArgs(tc.state), max(1, len(tc.pages)))
			for _, term := range []string{"permanently prevents", "even after deactivation", "Configure the pre-order first", "new one-time product and purchase option"} {
				if strings.Contains(result.Preview, term) != tc.warn {
					t.Fatalf("expected %q present=%v in %s", term, tc.warn, result.Preview)
				}
			}
		})
	}
}
