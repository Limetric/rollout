package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestUpdateSubscriptionCLI(t *testing.T) {
	isolateState(t)
	api := subscriptionUpdateFake{}.server(t)
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	old := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = old })
	file := writeTempJSON(t, subscriptionTitleChange)
	call := func(args ...string) (WriteResult, error) {
		cmd := newUpdateSubscriptionCmd()
		cmd.SetArgs(args)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		var res WriteResult
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			return res, err
		}
		err := json.Unmarshal(out.Bytes(), &res)
		return res, err
	}
	first, err := call("--id", "premium", "--regions-version", "2025/02", "--from-file", file)
	if err != nil || first.ConfirmToken == "" || !strings.Contains(first.Preview, "Gold") {
		t.Fatalf("%v %v", first, err)
	}
	if err := os.WriteFile(file, []byte(strings.ReplaceAll(subscriptionTitleChange, "Gold", "Silver")), 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"--id": "other", "--package": "com.other.app", "--regions-version": "2026/01"} {
		if _, err := call("--confirm", first.ConfirmToken, k, v); err == nil || len(api.calls()) != 1 {
			t.Fatalf("conflicting %s: %v", k, err)
		}
	}
	res, err := call("--confirm", first.ConfirmToken)
	if err != nil || !res.Applied || len(api.calls()) != 3 || !strings.Contains(api.seen()[2].Body, "Gold") {
		t.Fatalf("%v %v %v", res, err, api.calls())
	}
}

func TestUpdateSubscriptionMCP(t *testing.T) {
	isolateState(t)
	api := subscriptionUpdateFake{}.server(t)
	c := newTestClient(t, api)
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, c, "update_subscription", "update", runUpdateSubscription)
		return nil
	})
	call := func(a any) (*mcp.CallToolResult, error) {
		return cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_update_subscription", Arguments: a})
	}
	var changes map[string]any
	if err := json.Unmarshal([]byte(`{"listings":[{"languageCode":"en-US","description":"","benefits":[]}],"taxAndComplianceSettings":{"taxRateInfoByRegionCode":{"US":{"eligibleForStreamingServiceTaxRate":false}}},"restrictedPaymentCountries":{"regionCodes":[]}}`), &changes); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"product_id": "premium", "changes": changes}
	changes["archived"] = false
	if res, err := call(args); err == nil && !res.IsError {
		t.Fatal("output-only field accepted")
	}
	delete(changes, "archived")
	res, err := call(args)
	if err != nil || res.IsError {
		t.Fatalf("preview %v, %v", res, err)
	}
	var preview WriteResult
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &preview); err != nil || preview.ConfirmToken == "" || !strings.Contains(preview.Preview, "true → false") || !strings.Contains(preview.Preview, `["Music","Video"] → []`) {
		t.Fatalf("%v %v", preview, err)
	}
	if res, err := call(map[string]any{"confirm": preview.ConfirmToken}); err != nil || res.IsError || len(api.calls()) != 5 {
		t.Fatalf("%v, %v, %v", res, err, api.calls())
	}
	body := api.seen()[4].Body
	for _, term := range []string{`"eligibleForStreamingServiceTaxRate":false`, `"regionCodes":[]`, `"description":""`, `"benefits":[]`} {
		if !strings.Contains(body, term) {
			t.Errorf("missing %s in %s", term, body)
		}
	}
}

func TestUpdateSubscriptionNewListingAndExplicitFalse(t *testing.T) {
	isolateState(t)
	api := subscriptionUpdateFake{}.server(t)
	c := newTestClient(t, api)
	args := subscriptionUpdateArgs(t, `{"listings":[{"languageCode":"it-IT","title":"Oro"}],"taxAndComplianceSettings":{"taxRateInfoByRegionCode":{"US":{"eligibleForStreamingServiceTaxRate":false}}}}`)
	token := stageSubscriptionUpdate(t, c, args, "it-IT", "Oro", "false")
	res, err := runUpdateSubscription(t.Context(), c, UpdateSubscriptionArgs{ProductID: "premium", Confirm: token})
	if err != nil || !res.Applied {
		t.Fatalf("%v %v", res, err)
	}
	if !strings.Contains(api.seen()[4].Body, `"languageCode":"it-IT","title":"Oro"`) {
		t.Fatal(api.seen()[4].Body)
	}
}

func TestSubscriptionChangesOmittedFalse(t *testing.T) {
	for _, input := range []string{
		`{"isTokenizedDigitalAsset":false,"taxRateInfoByRegionCode":{"US":{"eligibleForStreamingServiceTaxRate":false}}}`,
		`{"productTaxCategoryCode":"books","taxRateInfoByRegionCode":{"US":{"eligibleForStreamingServiceTaxRate":false}}}`,
	} {
		var fields map[string]any
		if err := json.Unmarshal([]byte(input), &fields); err != nil {
			t.Fatal(err)
		}
		doc := map[string]any{}
		d := subscriptionDiff{before: map[string]string{}}
		if err := d.mergeFields(doc, fields, ""); err != nil {
			t.Fatal(err)
		}
		if len(d.lines) != len(doc) || doc["taxRateInfoByRegionCode"] != nil || doc["isTokenizedDigitalAsset"] != nil || doc["productTaxCategoryCode"] != fields["productTaxCategoryCode"] {
			t.Fatalf("spurious changes %v, %v", d.lines, doc)
		}
	}
}
