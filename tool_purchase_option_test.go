package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	initialOptionMarkets = `"regionalPricingAndAvailabilityConfigs":[
 {"regionCode":"IN","availability":"AVAILABLE","price":{"currencyCode":"INR","units":"49","nanos":1}},
 {"regionCode":"US","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"2","nanos":500000000}}]`
	createBuyOptionChanges  = `{"buyOption":{"multiQuantityEnabled":true,"legacyCompatible":true},"offerTags":[{"tag":"new"}],` + initialOptionMarkets + `}`
	createRentOptionChanges = `{"rentOption":{"rentalPeriod":"P30D","expirationPeriod":"P2D"},` + initialOptionMarkets + `}`
	updateBuyOptionChanges  = `{"buyOption":{"multiQuantityEnabled":false,"legacyCompatible":true},"offerTags":[],"taxAndComplianceSettings":{"withdrawalRightType":"WITHDRAWAL_RIGHT_SERVICE"}}`
)

func purchaseOptionArgs(t *testing.T, id, input string) PurchaseOptionArgs {
	t.Helper()
	var changes purchaseOptionChanges
	if err := json.Unmarshal([]byte(input), &changes); err != nil {
		t.Fatal(err)
	}
	return PurchaseOptionArgs{ProductID: "premium", PurchaseOptionID: id, Changes: &changes}
}

func stagePurchaseOption(t *testing.T, c *Client, api *fakePlayAPI, create bool, args PurchaseOptionArgs, terms ...string) string {
	t.Helper()
	run := runUpdatePurchaseOption
	reads := []string{"GET"}
	if create {
		run = runCreatePurchaseOption
		reads = append(reads, "POST")
	}
	res, err := run(t.Context(), c, args)
	seen := api.seen()
	if err != nil || res.Applied || res.ConfirmToken == "" || len(seen) != len(reads) {
		t.Fatalf("preview = %+v, error %v, requests %v", res, err, api.calls())
	}
	for i, method := range reads {
		if seen[i].Method != method {
			t.Fatal(api.calls())
		}
	}
	for _, want := range append(terms, "premium", args.PurchaseOptionID, "2022/02", "hours") {
		if !strings.Contains(strings.ToLower(res.Preview), strings.ToLower(want)) {
			t.Errorf("missing %q in preview %s", want, res.Preview)
		}
	}
	return res.ConfirmToken
}

func checkPurchaseOptionAudit(t *testing.T, c *Client, token, tool string, success bool) {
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
	if item.Tool != tool || item.Token != token || item.Applied == nil || *item.Applied != success || (item.Error == "") != success {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

// Compare the complete ordered array while excluding parent-only fields.
func purchaseOptionPatch(t *testing.T, parent, extra string) string {
	t.Helper()
	var patch struct {
		PackageName string            `json:"packageName"`
		ProductID   string            `json:"productId"`
		Options     []json.RawMessage `json:"purchaseOptions"`
	}
	if err := json.Unmarshal([]byte(parent), &patch); err != nil {
		t.Fatal(err)
	}
	if extra != "" {
		patch.Options = append(patch.Options, json.RawMessage(extra))
	}
	return string(jsonRow(patch))
}

func TestCreatePurchaseOption(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		terms       []string
	}{
		{"buy", createBuyOptionChanges, []string{"buy", "multiQuantityEnabled", "legacyCompatible", "new"}},
		{"rent", createRentOptionChanges, []string{"rent", "P30D", "P2D"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			const pkg = "com.other.app"
			latest := strings.NewReplacer("featured", "special", "P30D", "P1D", "com.example.app", pkg).Replace(productWithDefaults())
			extra := `{"purchaseOptionId":"intro",` + tc.input[1:]
			response := purchaseOptionPatch(t, latest, `{"state":"DRAFT",`+extra[1:])
			api := optionEditFake{pkg: pkg, latest: latest, patchStatus: 200, patchBody: response}.server(t)
			c := newTestClient(t, api)
			args := purchaseOptionArgs(t, "intro", tc.input)
			args.PackageName = pkg
			token := stagePurchaseOption(t, c, api, true, args, append(tc.terms, "DRAFT", pkg, "INR", "49", "USD", "AVAILABLE")...)
			res, err := runConfirm(t.Context(), c, token)
			seen := api.seen()
			if len(seen) != 5 || seen[2].Method != "GET" || seen[3].Method != "POST" {
				t.Fatal(api.calls())
			}
			checkCataloguePatch(t, seen[4], strings.Replace(oneTimeProductUpdatePath, "com.example.app", pkg, 1), "2022/02", "purchaseOptions", purchaseOptionPatch(t, latest, extra))
			if err != nil || !res.Applied || res.Tool != "create_purchase_option" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, error %v", res, err)
			}
			checkPurchaseOptionAudit(t, c, token, "create_purchase_option", true)
		})
	}
}

func TestUpdatePurchaseOption(t *testing.T) {
	parent := strings.Replace(strings.Replace(productWithDefaults(), "P30D", "P1D", 1), `"multiQuantityEnabled":true`, `"multiQuantityEnabled":true,"unmodeled":42`, 1)
	for _, tc := range []struct {
		id, input        string
		latest, expected *strings.Replacer
		terms            []string
	}{
		{"permanent", updateBuyOptionChanges,
			strings.NewReplacer("P2D", "P3D", `"units":"149"`, `"units":"150"`, `"unmodeled":42`, `"unmodeled":43`),
			strings.NewReplacer(`"multiQuantityEnabled":true`, `"multiQuantityEnabled":false,"legacyCompatible":true`, `[{"tag":"featured"}]`, `[]`, "WITHDRAWAL_RIGHT_DIGITAL_CONTENT", "WITHDRAWAL_RIGHT_SERVICE"),
			[]string{"multiQuantityEnabled", "false", "legacyCompatible", "featured", "WITHDRAWAL_RIGHT_SERVICE"}},
		{"weekend", `{"rentOption":{"rentalPeriod":"P30D"}}`,
			strings.NewReplacer("featured", "special"),
			strings.NewReplacer("P2D", "P30D"), []string{"P2D", "P30D"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			isolateState(t)
			latest := tc.latest.Replace(parent)
			api := optionEditFake{parent: parent, latest: latest, patchStatus: 200, patchBody: "echo"}.server(t)
			c := newTestClient(t, api)
			token := stagePurchaseOption(t, c, api, false, purchaseOptionArgs(t, tc.id, tc.input), append(tc.terms, "ACTIVE")...)
			res, err := runUpdatePurchaseOption(t.Context(), c, PurchaseOptionArgs{Confirm: token})
			if err != nil || !res.Applied || res.ConfirmToken != "" || res.EditID != "" {
				t.Fatalf("confirm = %+v, error %v", res, err)
			}
			checkPurchaseOptionAudit(t, c, token, "update_purchase_option", true)
			seen := api.seen()
			if len(seen) != 3 || seen[1].Method != "GET" {
				t.Fatal(api.calls())
			}
			checkCataloguePatch(t, seen[2], oneTimeProductUpdatePath, "2022/02", "purchaseOptions", purchaseOptionPatch(t, tc.expected.Replace(latest), ""))
		})
	}
}

func TestPurchaseOptionRejectsInvalidTargets(t *testing.T) {
	for _, tc := range []struct {
		name, id, input string
		create          bool
	}{
		{"existing", "permanent", createBuyOptionChanges, true},
		{"missing", "unknown", updateBuyOptionChanges, false},
		{"unchanged", "permanent", `{"buyOption":{"multiQuantityEnabled":true}}`, false},
		{"type change", "weekend", `{"buyOption":{"multiQuantityEnabled":true}}`, false},
		{"wrong currency", "intro", strings.Replace(createBuyOptionChanges, "INR", "EUR", 1), true},
		{"no initial terms", "intro", `{"buyOption":{}}`, true},
		{"wrong market", "intro", strings.Replace(createBuyOptionChanges, `"IN"`, `"ZZ"`, 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := optionEditFake{}.server(t)
			run := runUpdatePurchaseOption
			if tc.create {
				run = runCreatePurchaseOption
			}
			res, err := run(t.Context(), newTestClient(t, api), purchaseOptionArgs(t, tc.id, tc.input))
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("preview = %+v, error %v", res, err)
			}
		})
	}
	t.Run("missing product", func(t *testing.T) {
		isolateState(t)
		api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 404, `{"error":{"code":404,"message":"product not found"}}`)
		})
		res, err := runCreatePurchaseOption(t.Context(), newTestClient(t, api), purchaseOptionArgs(t, "intro", createBuyOptionChanges))
		if err == nil || !strings.Contains(err.Error(), "premium") || res.Applied || res.ConfirmToken != "" || !reflect.DeepEqual(api.calls(), []string{"GET " + offerProductPath}) {
			t.Fatalf("preview = %+v, error %v, requests %v", res, err, api.calls())
		}
	})
}

func TestPurchaseOptionDrift(t *testing.T) {
	changed := func(old, new string) optionEditFake {
		return optionEditFake{latest: strings.Replace(productWithDefaults(), old, new, 1)}
	}
	for _, tc := range []struct {
		name, id, input string
		create          bool
		fake            optionEditFake
	}{
		{"now exists", "intro", createRentOptionChanges, true, changed("weekend", "intro")},
		{"create version", "intro", createBuyOptionChanges, true, changed("2022/02", "2026/01")},
		{"currency", "intro", createRentOptionChanges, true, optionEditFake{latestQuote: strings.ReplaceAll(sampleQuote, "INR", "USD")}},
		{"disappeared", "permanent", updateBuyOptionChanges, false, changed("permanent", "other")},
		{"duplicate", "permanent", updateBuyOptionChanges, false, changed("weekend", "permanent")},
		{"state", "permanent", updateBuyOptionChanges, false, changed("ACTIVE", "INACTIVE")},
		{"changed tags", "permanent", updateBuyOptionChanges, false, changed("featured", "special")},
		{"previously matching", "permanent", `{"buyOption":{"multiQuantityEnabled":true},"offerTags":[]}`, false, changed(`"multiQuantityEnabled":true`, `"multiQuantityEnabled":false`)},
		{"version", "permanent", updateBuyOptionChanges, false, changed("2022/02", "2026/01")},
		{"legacy compatibility taken", "intro", createBuyOptionChanges, true, changed(`"multiQuantityEnabled":true`, `"multiQuantityEnabled":true,"legacyCompatible":true`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			c := newTestClient(t, api)
			token := stagePurchaseOption(t, c, api, tc.create, purchaseOptionArgs(t, tc.id, tc.input))
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || !strings.Contains(err.Error(), "preview") || res.Applied || res.ConfirmToken != "" || api.sawCall("PATCH", oneTimeProductUpdatePath) {
				t.Fatalf("confirm = %+v, error %v, requests %v", res, err, api.calls())
			}
			tool := "update_purchase_option"
			if tc.create {
				tool = "create_purchase_option"
			}
			checkPurchaseOptionAudit(t, c, token, tool, false)
		})
	}
}

func TestPurchaseOptionSubmissionFailures(t *testing.T) {
	extra := `{"purchaseOptionId":"intro",` + createRentOptionChanges[1:]
	draft := `{"state":"DRAFT",` + extra[1:]
	for _, tc := range []struct {
		name   string
		status int
		body   string
		create bool
	}{
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, false},
		{"denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, true},
		{"redirect", 307, "", false},
		{"partial", 206, "echo", false},
		{"ambiguous", 200, "{}", false},
		{"unchanged", 200, productWithDefaults(), false},
		{"missing new state", 200, purchaseOptionPatch(t, productWithDefaults(), extra), true},
		{"wrong new state", 200, purchaseOptionPatch(t, productWithDefaults(), strings.Replace(draft, "DRAFT", "ACTIVE", 1)), true},
		{"missing siblings", 200, `{"packageName":"com.example.app","productId":"premium","purchaseOptions":[` + draft + `]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := optionEditFake{patchStatus: tc.status, patchBody: tc.body}.server(t)
			c := newTestClient(t, api)
			tool, id, input, n := "update_purchase_option", "permanent", updateBuyOptionChanges, 3
			if tc.create {
				tool, id, input, n = "create_purchase_option", "intro", createRentOptionChanges, 5
			}
			token := stagePurchaseOption(t, c, api, tc.create, purchaseOptionArgs(t, id, input))
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || !strings.Contains(err.Error(), id) || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, error %v", res, err)
			}
			checkPurchaseOptionAudit(t, c, token, tool, false)
			if seen := api.seen(); len(seen) != n || seen[n-1].Method != "PATCH" {
				t.Fatalf("expected one submission, requests %v", api.calls())
			}
		})
	}
}

func TestPurchaseOptionGuardsAndLock(t *testing.T) {
	for _, create := range []bool{false, true} {
		run, tool, id, input := runUpdatePurchaseOption, "update_purchase_option", "permanent", updateBuyOptionChanges
		if create {
			run, tool, id, input = runCreatePurchaseOption, "create_purchase_option", "intro", createRentOptionChanges
		}
		t.Run(tool, func(t *testing.T) {
			isolateState(t)
			api := optionEditFake{}.server(t)
			c := newTestClient(t, api)
			args := purchaseOptionArgs(t, id, input)
			token := stagePurchaseOption(t, c, api, create, args)
			before := len(api.calls())
			t.Setenv("PLAY_BLOCKED_OPS", tool)
			if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != before {
				t.Fatalf("blocked confirmation: %v, calls %v", err, api.calls())
			}
			if res, err := run(t.Context(), c, args); err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("blocked preview = %+v, err %v", res, err)
			}
			t.Setenv("PLAY_BLOCKED_OPS", "")
			lock, err := acquirePriceLock(t.Context(), "product", "com.example.app", "premium")
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			before = len(api.calls())
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if _, err := runConfirm(ctx, c, token); !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != before {
				t.Fatalf("expected lock wait before reread, got %v, requests %v", err, api.calls())
			}
		})
	}
}

func TestPurchaseOptionResponseOmitsDefaults(t *testing.T) {
	isolateState(t)
	// The Play response can omit cleared tags and a false multi-quantity flag.
	response := strings.NewReplacer(`"multiQuantityEnabled":true`, `"legacyCompatible":true`, `"offerTags":[{"tag":"featured"}],`, "", "WITHDRAWAL_RIGHT_DIGITAL_CONTENT", "WITHDRAWAL_RIGHT_SERVICE").Replace(productWithDefaults())
	for _, tc := range []struct {
		name, readback string
		applied        bool
	}{
		{"cleared", response, true},
		{"stale", productWithDefaults(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := purchaseOptionReadbackFake(t, productWithDefaults(), response, tc.readback)
			c := newTestClient(t, api)
			token := stagePurchaseOption(t, c, api, false, purchaseOptionArgs(t, "permanent", updateBuyOptionChanges))
			res, err := runConfirm(t.Context(), c, token)
			if (err == nil) != tc.applied || res.Applied != tc.applied || len(api.calls()) != 4 || api.calls()[3] != "GET "+offerProductPath {
				t.Fatalf("confirm = %+v, error %v, requests %v", res, err, api.calls())
			}
		})
	}
}

func TestPurchaseOptionLegacyConflict(t *testing.T) {
	isolateState(t)
	parent := strings.Replace(productWithDefaults(), `"multiQuantityEnabled":true`, `"multiQuantityEnabled":true,"legacyCompatible":true`, 1)
	api := optionEditFake{parent: parent}.server(t)
	res, err := runCreatePurchaseOption(t.Context(), newTestClient(t, api), purchaseOptionArgs(t, "intro", createBuyOptionChanges))
	if err == nil || !strings.Contains(err.Error(), "legacy") || res.Applied || res.ConfirmToken != "" {
		t.Fatalf("second legacy option preview = %+v, error %v", res, err)
	}
}

func purchaseOptionReadbackFake(t *testing.T, parent, response, readback string) *fakePlayAPI {
	t.Helper()
	var patched atomic.Bool
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.RequestURI == offerProductPath:
			if patched.Load() {
				writeJSON(w, 200, readback)
				return
			}
			writeJSON(w, 200, parent)
		case r.Method == "PATCH" && r.RequestURI == oneTimeProductUpdatePath+"?regionsVersion.version=2022%2F02&updateMask=purchaseOptions" && !patched.Swap(true):
			writeJSON(w, 200, response)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}
