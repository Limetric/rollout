package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	newPlanRegions = `"regionalConfigs":[
 {"regionCode":"IN","newSubscriberAvailability":true,"price":{"currencyCode":"INR","units":"49","nanos":1}},
 {"regionCode":"US","newSubscriberAvailability":true,"price":{"currencyCode":"USD","units":"3","nanos":990000000}}]`
	newAutoPlan         = `{"autoRenewingBasePlanType":{"billingPeriodDuration":"P1M","gracePeriodDuration":"P3D","accountHoldDuration":"P30D","resubscribeState":"RESUBSCRIBE_STATE_INACTIVE"},"offerTags":[{"tag":"special"}],` + newPlanRegions + `,"otherRegionsConfig":{"newSubscriberAvailability":true,"usdPrice":{"currencyCode":"USD","units":"6","nanos":1},"eurPrice":{"currencyCode":"EUR","units":"5","nanos":1}}}`
	newPrepaidPlan      = `{"prepaidBasePlanType":{"billingPeriodDuration":"P1Y","timeExtension":"TIME_EXTENSION_INACTIVE"},` + newPlanRegions + `}`
	newInstallmentsPlan = `{"installmentsBasePlanType":{"billingPeriodDuration":"P1M","committedPaymentsCount":12,"renewalType":"RENEWAL_TYPE_RENEWS_WITH_COMMITMENT"},"regionalConfigs":[{"regionCode":"FR","newSubscriberAvailability":true,"price":{"currencyCode":"EUR","units":"5","nanos":1}}]}`
	updateMonthlyPlan   = `{"autoRenewingBasePlanType":{"gracePeriodDuration":"P7D"},"offerTags":[{"tag":"special"}]}`
)

func planEditArgs(t *testing.T, id, input string) BasePlanArgs {
	t.Helper()
	var changes basePlanChanges
	if err := json.Unmarshal([]byte(input), &changes); err != nil {
		t.Fatal(err)
	}
	return BasePlanArgs{ProductID: "premium", BasePlanID: id, Changes: &changes}
}

// The API replaces basePlans as a unit. Compare the entire ordered array,
// including fields unknown to rollout, without sending parent-only fields.
func basePlanPatch(t *testing.T, parent, extra string) string {
	t.Helper()
	var body struct {
		PackageName string            `json:"packageName"`
		ProductID   string            `json:"productId"`
		Plans       []json.RawMessage `json:"basePlans"`
	}
	if err := json.Unmarshal([]byte(parent), &body); err != nil {
		t.Fatal(err)
	}
	if extra != "" {
		body.Plans = append(body.Plans, json.RawMessage(`{"basePlanId":"intro","state":"DRAFT",`+extra[1:]))
	}
	return string(jsonRow(body))
}

func stageBasePlanEdit(t *testing.T, c *Client, api *fakePlayAPI, create bool, args BasePlanArgs, terms ...string) string {
	t.Helper()
	run := runUpdateBasePlan
	if create {
		run = runCreateBasePlan
	}
	pkg := args.PackageName
	if pkg == "" {
		pkg = "com.example.app"
	}
	replace := func(s string) string { return strings.Replace(s, "com.example.app", pkg, 1) }
	version := args.RegionsVersion
	if version == "" {
		version = "2026/01"
	}
	want := []string{"GET " + replace(pricedSubscriptionPath)}
	if create || args.RegionsVersion == "" {
		want = append(want, "POST "+replace(migrationQuotePath))
	}
	res, err := run(t.Context(), c, args)
	if err != nil || res.Applied || res.ConfirmToken == "" || !reflect.DeepEqual(api.calls(), want) {
		t.Fatalf("preview = %+v, error %v, calls %v", res, err, api.calls())
	}
	for _, term := range append(terms, pkg, "premium", args.BasePlanID, version, "hours") {
		if !strings.Contains(strings.ToLower(res.Preview), strings.ToLower(term)) {
			t.Errorf("missing %q in %s", term, res.Preview)
		}
	}
	return res.ConfirmToken
}

func TestCreateBasePlan(t *testing.T) {
	for _, tc := range []struct {
		name, input, version string
		terms                []string
	}{
		{"auto", newAutoPlan, "", []string{"P1M", "P3D", "P30D", "special", "RESUBSCRIBE_STATE_INACTIVE", "EUR"}},
		{"prepaid", newPrepaidPlan, "2024/01", []string{"P1Y", "TIME_EXTENSION_INACTIVE"}},
		{"installments", newInstallmentsPlan, "", []string{"P1M", "12", "RENEWAL_TYPE_RENEWS_WITH_COMMITMENT"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			const pkg = "com.other.app"
			latest := strings.NewReplacer("com.example.app", pkg, "999", "1000", "featured", "new-tag", "futureField", "futureEdit").Replace(subscriptionWithDefaults())
			response := basePlanPatch(t, latest, tc.input)
			quote := sampleQuote
			markets := []string{"DRAFT", "INR", "49", "USD"}
			if tc.name == "installments" {
				quote = strings.ReplaceAll(sampleQuote, `"DE"`, `"FR"`)
				markets = []string{"DRAFT", "FR", "EUR"}
			}
			api := regionEditFake{quote: quote, pkg: pkg, latest: latest, version: tc.version, patchStatus: 200, patchBody: response}.server(t)
			c := newTestClient(t, api)
			args := planEditArgs(t, "intro", tc.input)
			args.PackageName, args.RegionsVersion = pkg, tc.version
			token := stageBasePlanEdit(t, c, api, true, args, append(tc.terms, markets...)...)
			*args.Changes = basePlanChanges{}
			res, err := runConfirm(t.Context(), c, token)
			calls := api.calls()
			if len(calls) != 5 || !reflect.DeepEqual(calls[:2], calls[2:4]) {
				t.Fatalf("calls %v, error %v", calls, err)
			}
			version := tc.version
			if version == "" {
				version = "2026/01"
			}
			expected := strings.Replace(response, `"state":"DRAFT",`, "", 1)
			checkCataloguePatch(t, api.seen()[4], strings.Replace(pricedSubscriptionPath, "com.example.app", pkg, 1), version, "basePlans", expected)
			if err != nil || !res.Applied || res.Tool != "create_base_plan" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, error %v", res, err)
			}
			checkPurchaseOptionAudit(t, c, token, "create_base_plan", true)
		})
	}
}

func TestUpdateBasePlan(t *testing.T) {
	parent := strings.Replace(subscriptionWithDefaults(), `"gracePeriodDuration"`, `"extraSetting":true,"gracePeriodDuration"`, 1)
	latest := strings.NewReplacer("999", "1200", "149", "159", `"extraSetting":true`, `"extraSetting":false`).Replace(parent)
	for _, tc := range []struct {
		name, id, input, version, expected string
		terms                              []string
	}{
		{"auto", "monthly", updateMonthlyPlan, "", strings.NewReplacer("P3D", "P7D", "featured", "special").Replace(latest), []string{"ACTIVE", "P3D", "P7D", "featured", "special"}},
		{"prepaid", "yearly", `{"prepaidBasePlanType":{"timeExtension":"TIME_EXTENSION_INACTIVE"}}`, "2024/01", strings.Replace(latest, `"billingPeriodDuration":"P1Y"`, `"billingPeriodDuration":"P1Y","timeExtension":"TIME_EXTENSION_INACTIVE"`, 1), []string{"INACTIVE", "TIME_EXTENSION_INACTIVE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := regionEditFake{parent: parent, latest: latest, version: tc.version, patchStatus: 200, patchBody: "echo"}.server(t)
			c := newTestClient(t, api)
			args := planEditArgs(t, tc.id, tc.input)
			args.RegionsVersion = tc.version
			token := stageBasePlanEdit(t, c, api, false, args, tc.terms...)
			before := api.calls()
			res, err := runConfirm(t.Context(), c, token)
			calls := api.calls()
			if len(calls) != 2*len(before)+1 || !reflect.DeepEqual(before, calls[len(before):len(calls)-1]) {
				t.Fatalf("calls %v, error %v", calls, err)
			}
			version := tc.version
			if version == "" {
				version = "2026/01"
			}
			checkCataloguePatch(t, api.seen()[len(calls)-1], pricedSubscriptionPath, version, "basePlans", basePlanPatch(t, tc.expected, ""))
			if err != nil || !res.Applied || res.Tool != "update_base_plan" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, error %v", res, err)
			}
			checkPurchaseOptionAudit(t, c, token, "update_base_plan", true)
		})
	}
}

func TestBasePlanRejectsUnsafePreview(t *testing.T) {
	for _, tc := range []struct {
		name, id, input string
		create          bool
		fake            regionEditFake
	}{
		{"exists", "monthly", newAutoPlan, true, regionEditFake{}},
		{"missing", "absent", updateMonthlyPlan, false, regionEditFake{}},
		{"duplicate", "monthly", updateMonthlyPlan, false, regionEditFake{parent: strings.Replace(pricedSubscription, "yearly", "monthly", 1)}},
		{"kind change", "yearly", updateMonthlyPlan, false, regionEditFake{}},
		{"unchanged", "monthly", `{"autoRenewingBasePlanType":{"gracePeriodDuration":"P3D"}}`, false, regionEditFake{}},
		{"billing period", "monthly", `{"autoRenewingBasePlanType":{"billingPeriodDuration":"P2M"}}`, false, regionEditFake{}},
		{"currency", "intro", newAutoPlan, true, regionEditFake{quote: strings.ReplaceAll(sampleQuote, "INR", "USD")}},
		{"wrong parent", "intro", newAutoPlan, true, regionEditFake{parent: strings.Replace(pricedSubscription, "premium", "other", 1)}},
		{"no version", "monthly", updateMonthlyPlan, false, regionEditFake{quote: `{}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			run := runUpdateBasePlan
			if tc.create {
				run = runCreateBasePlan
			}
			res, err := run(t.Context(), newTestClient(t, api), planEditArgs(t, tc.id, tc.input))
			if err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) > 2 {
				t.Fatalf("preview = %+v, error %v, calls %v", res, err, api.calls())
			}
		})
	}
}

func TestBasePlanMissingSubscription(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.RequestURI != pricedSubscriptionPath {
			t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
		}
		writeJSON(w, 404, `{"error":{"code":404,"status":"NOT_FOUND","message":"Subscription not found"}}`)
	})
	res, err := runCreateBasePlan(t.Context(), newTestClient(t, api), planEditArgs(t, "intro", newAutoPlan))
	if err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) != 1 {
		t.Fatalf("preview = %+v, error %v, calls %v", res, err, api.calls())
	}
}

func TestBasePlanDrift(t *testing.T) {
	change := func(old, new string) string { return strings.Replace(subscriptionWithDefaults(), old, new, 1) }
	version := strings.Replace(sampleQuote, "2026/01", "2026/02", 1)
	for _, tc := range []struct {
		name                 string
		create               bool
		input, latest, quote string
	}{
		{"appeared", true, newAutoPlan, change("yearly", "intro"), ""},
		{"version create", true, newAutoPlan, "", version},
		{"currency", true, newAutoPlan, "", strings.ReplaceAll(sampleQuote, "INR", "USD")},
		{"version update", false, updateMonthlyPlan, "", version},
		{"deleted", false, updateMonthlyPlan, change("monthly", "other"), ""},
		{"state", false, updateMonthlyPlan, change("ACTIVE", "INACTIVE"), ""},
		{"billing period", false, updateMonthlyPlan, change("P1M", "P2M"), ""},
		{"hold affects grace", false, updateMonthlyPlan, change(`"gracePeriodDuration"`, `"accountHoldDuration":"P30D","gracePeriodDuration"`), ""},
		{"grace", false, updateMonthlyPlan, change("P3D", "P5D"), ""},
		{"tags", false, updateMonthlyPlan, change("featured", "other"), ""},
		{"previously matching", false, strings.Replace(updateMonthlyPlan, "P7D", "P3D", 1), change("P3D", "P5D"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := regionEditFake{latest: tc.latest, latestQuote: tc.quote}.server(t)
			c := newTestClient(t, api)
			id, tool := "monthly", "update_base_plan"
			if tc.create {
				id, tool = "intro", "create_base_plan"
			}
			token := stageBasePlanEdit(t, c, api, tc.create, planEditArgs(t, id, tc.input))
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || res.Applied || len(api.calls()) < 3 || api.sawCall("PATCH", pricedSubscriptionPath) {
				t.Fatalf("confirm = %+v, error %v, calls %v", res, err, api.calls())
			}
			checkPurchaseOptionAudit(t, c, token, tool, false)
		})
	}
}

func TestBasePlanSubmissionFailures(t *testing.T) {
	parent := subscriptionWithDefaults()
	created := basePlanPatch(t, parent, newAutoPlan)
	updated := basePlanPatch(t, strings.NewReplacer("P3D", "P7D", "featured", "special").Replace(parent), "")
	for _, tc := range []struct {
		name   string
		create bool
		status int
		body   string
	}{
		{"unavailable", true, 503, `{"error":{"code":503,"message":"try again later"}}`},
		{"redirect", false, 307, `{}`},
		{"empty", false, 200, `{}`},
		{"wrong product", true, 200, strings.Replace(created, "premium", "other", 1)},
		{"not created", true, 200, parent},
		{"activated", true, 200, strings.Replace(created, "DRAFT", "ACTIVE", 1)},
		{"wrong price", true, 200, strings.Replace(created, `"units":"49"`, `"units":"50"`, 1)},
		{"wrong terms", false, 200, strings.Replace(updated, "P7D", "P5D", 1)},
		{"wrong tags", false, 200, strings.Replace(updated, "special", "other", 1)},
		{"lost sibling", false, 200, strings.Replace(updated, "yearly", "other", 1)},
		{"sibling drift", false, 200, strings.Replace(updated, "999", "1000", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := regionEditFake{patchStatus: tc.status, patchBody: tc.body}.server(t)
			c := newTestClient(t, api)
			id, input, tool := "monthly", updateMonthlyPlan, "update_base_plan"
			if tc.create {
				id, input, tool = "intro", newAutoPlan, "create_base_plan"
			}
			token := stageBasePlanEdit(t, c, api, tc.create, planEditArgs(t, id, input))
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || res.Applied || !strings.Contains(err.Error(), "premium") || len(api.calls()) != 5 || !api.sawCall("PATCH", pricedSubscriptionPath) {
				t.Fatalf("confirm = %+v, error %v, calls %v", res, err, api.calls())
			}
			checkPurchaseOptionAudit(t, c, token, tool, false)
		})
	}
}

func TestBasePlanGuardsAndLock(t *testing.T) {
	for _, create := range []bool{false, true} {
		run, tool, id, input := runUpdateBasePlan, "update_base_plan", "monthly", updateMonthlyPlan
		if create {
			run, tool, id, input = runCreateBasePlan, "create_base_plan", "intro", newAutoPlan
		}
		t.Run(tool, func(t *testing.T) {
			isolateState(t)
			api := regionEditFake{}.server(t)
			c := newTestClient(t, api)
			args := planEditArgs(t, id, input)
			token := stageBasePlanEdit(t, c, api, create, args)
			before := len(api.calls())
			for _, conflict := range []BasePlanArgs{{Confirm: token, ProductID: "other"}, {Confirm: token, BasePlanID: "other"}, {Confirm: token, PackageName: "com.other.app"}, {Confirm: token, RegionsVersion: "2022/02"}} {
				if res, err := run(t.Context(), c, conflict); err == nil || res.Applied || len(api.calls()) != before {
					t.Fatalf("conflicting target = %+v, error %v", res, err)
				}
			}
			t.Setenv("PLAY_BLOCKED_OPS", tool)
			if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != before {
				t.Fatalf("blocked confirmation: %v, calls %v", err, api.calls())
			}
			if res, err := run(t.Context(), c, args); err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("blocked preview = %+v, err %v", res, err)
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
				t.Fatalf("expected lock wait before reread, got %v, requests %v", err, api.calls())
			}
		})
	}
}

func TestUpdateBasePlanInstallments(t *testing.T) {
	isolateState(t)
	parent := basePlanPatch(t, subscriptionWithDefaults(), newInstallmentsPlan)
	api := regionEditFake{parent: parent, patchStatus: 200, patchBody: "echo"}.server(t)
	c := newTestClient(t, api)
	args := planEditArgs(t, "intro", `{"installmentsBasePlanType":{"resubscribeState":"RESUBSCRIBE_STATE_INACTIVE"}}`)
	token := stageBasePlanEdit(t, c, api, false, args, "DRAFT", "RESUBSCRIBE_STATE_INACTIVE")
	res, err := runConfirm(t.Context(), c, token)
	if err != nil || !res.Applied || len(api.calls()) != 5 {
		t.Fatalf("confirm = %+v, error %v, calls %v", res, err, api.calls())
	}
	expected := strings.Replace(parent, `"committedPaymentsCount":12`, `"committedPaymentsCount":12,"resubscribeState":"RESUBSCRIBE_STATE_INACTIVE"`, 1)
	checkCataloguePatch(t, api.seen()[4], pricedSubscriptionPath, "2026/01", "basePlans", expected)
}

func TestBasePlanExpiredConfirmation(t *testing.T) {
	isolateState(t)
	api := regionEditFake{}.server(t)
	c := newTestClient(t, api)
	token := stageBasePlanEdit(t, c, api, true, planEditArgs(t, "intro", newAutoPlan))
	m, err := peekMutation(token)
	if err != nil {
		t.Fatal(err)
	}
	m.CreatedAt = time.Now().Add(-confirmTTL - time.Minute)
	path, err := pendingPath(token)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, jsonRow(m), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "expired") || len(api.calls()) != 2 {
		t.Fatalf("expired confirmation: %v, calls %v", err, api.calls())
	}
}

func TestBasePlanReadBackClearedTags(t *testing.T) {
	const tags = `"offerTags":[{"tag":"featured"}],`
	cleared := strings.Replace(pricedSubscription, tags, "", 1)
	expected := basePlanPatch(t, strings.Replace(pricedSubscription, tags, `"offerTags":[],`, 1), "")
	for _, tc := range []struct {
		name, readback string
		applied        bool
	}{
		{"cleared", cleared, true},
		{"stale", pricedSubscription, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			var patched atomic.Bool
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.RequestURI == pricedSubscriptionPath:
					if patched.Load() {
						writeJSON(w, 200, tc.readback)
						return
					}
					writeJSON(w, 200, pricedSubscription)
				case r.Method == "PATCH" && r.URL.Path == pricedSubscriptionPath && !patched.Swap(true):
					writeJSON(w, 200, cleared)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
					w.WriteHeader(400)
				}
			})
			c := newTestClient(t, api)
			args := planEditArgs(t, "monthly", `{"offerTags":[]}`)
			args.RegionsVersion = "2026/01"
			token := stageBasePlanEdit(t, c, api, false, args, "featured")
			res, err := runConfirm(t.Context(), c, token)
			calls := api.calls()
			if (err == nil) != tc.applied || res.Applied != tc.applied || len(calls) != 4 || calls[3] != "GET "+pricedSubscriptionPath {
				t.Fatalf("confirm = %+v, error %v, calls %v", res, err, calls)
			}
			checkCataloguePatch(t, api.seen()[2], pricedSubscriptionPath, args.RegionsVersion, "basePlans", expected)
			checkPurchaseOptionAudit(t, c, token, "update_base_plan", tc.applied)
		})
	}
}

func TestBasePlanReturnedGrace(t *testing.T) {
	input := strings.Replace(newAutoPlan, `"gracePeriodDuration":"P3D",`, "", 1)
	for _, grace := range []string{"P3D", "P40D", "bad"} {
		t.Run(grace, func(t *testing.T) {
			isolateState(t)
			response := basePlanPatch(t, subscriptionWithDefaults(), strings.Replace(newAutoPlan, "P3D", grace, 1))
			api := regionEditFake{patchStatus: 200, patchBody: response}.server(t)
			c := newTestClient(t, api)
			token := stageBasePlanEdit(t, c, api, true, planEditArgs(t, "intro", input))
			result, err := runConfirm(t.Context(), c, token)
			if (err == nil) != (grace == "P3D") || result.Applied != (grace == "P3D") {
				t.Fatal(result, err)
			}
		})
	}
}

func TestCreateBasePlanFirstPlan(t *testing.T) {
	isolateState(t)
	const parent = `{"packageName":"com.example.app","productId":"premium","listings":[{"languageCode":"en-US","title":"Premium"}]}`
	response := basePlanPatch(t, parent, newAutoPlan)
	api := regionEditFake{parent: parent, latest: strings.Replace(parent, "{", `{"basePlans":[],`, 1), patchStatus: 200, patchBody: response}.server(t)
	c := newTestClient(t, api)
	token := stageBasePlanEdit(t, c, api, true, planEditArgs(t, "intro", newAutoPlan))
	res, err := runConfirm(t.Context(), c, token)
	if err != nil || !res.Applied {
		t.Fatal(res, err)
	}
	checkCataloguePatch(t, api.seen()[4], pricedSubscriptionPath, "2026/01", "basePlans", strings.Replace(response, `"state":"DRAFT",`, "", 1))
}
