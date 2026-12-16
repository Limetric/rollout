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

func TestOptionRegionsInput(t *testing.T) {
	isolateState(t)
	api := optionEditFake{}.server(t)
	c := newTestClient(t, api)
	for _, raw := range []string{
		`{}`, `null`, `{"regionalPricingAndAvailabilityConfigs":[],"newRegionsConfig":{"availability":"AVAILABLE"}}`,
		`{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"IN"}]}`,
		`{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"IN","availability":"NO_LONGER_AVAILABLE"},{"regionCode":"IN","availability":"AVAILABLE"}]}`,
		`{"newRegionsConfig":{}}`,
		`{"newRegionsConfig":{"usdPrice":{"currencyCode":"EUR","units":"5"}}}`,
		`{"newRegionsConfig":{"eurPrice":{"currencyCode":"EUR","units":"0"}}}`,
		`{"newRegionsConfig":{"usdPrice":{"currencyCode":"USD","units":"1","nanos":1000000000}}}`,
		`{"newRegionsConfig":{"availability":null}}`,
		`{"newRegionsConfig":{"availability":"AVAILABLE","availability":"NO_LONGER_AVAILABLE"}}`,
		`{"newRegionsConfig":{"Availability":"AVAILABLE"}}`,
		`{"newRegionsConfig":{"availability":"AVAILABLE_IF_RELEASED"}}`,
		`{"newRegionsConfig":{"availability":"AVAILABLE_FOR_OFFERS_ONLY"}}`,
		`{"newRegionsConfig":{"availability":"AVAILABLE"},"state":"ACTIVE"}`,
		`{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"IN","price":{"currencyCode":"INR","units":"1","extra":false}}]}`,
		`{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"IN","availability":"AVAILABILITY_UNSPECIFIED"}]}`,
		`{"purchaseOptionId":"other","newRegionsConfig":{"availability":"AVAILABLE"}}`,
	} {
		a := SetPurchaseOptionRegionsArgs{ProductID: "premium", PurchaseOptionID: "permanent"}
		if json.Unmarshal([]byte(raw), &a.Changes) != nil {
			continue
		}
		if res, err := runSetPurchaseOptionRegions(t.Context(), c, a); err == nil || res.ConfirmToken != "" {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, ids := range [][3]string{{"bad/pkg", "premium", "permanent"}, {"", "../other", "permanent"}, {"", "premium", ""}} {
		a := optionEditArgs(t, ids[0], ids[2], disableOptionIndia)
		a.ProductID = ids[1]
		if _, err := runSetPurchaseOptionRegions(t.Context(), c, a); err == nil {
			t.Errorf("accepted invalid %v", ids)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatal(api.calls())
	}
}

func TestOptionRegionsCLIStagedFile(t *testing.T) {
	isolateState(t)
	api := optionEditFake{patchStatus: 200, patchBody: "echo"}.server(t)
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	old := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = old })
	file := writeTempJSON(t, disableOptionIndia)
	call := func(args ...string) WriteResult {
		cmd := newOptionRegionsCmd()
		cmd.SetArgs(args)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		var res WriteResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := call("--id", "premium", "--purchase-option", "permanent", "--from-file", file)
	if err := os.WriteFile(file, []byte(mixedOptionChanges), 0600); err != nil {
		t.Fatal(err)
	}
	for flag, value := range map[string]string{"--package": "com.other.app", "--id": "other", "--purchase-option": "weekend"} {
		cmd := newOptionRegionsCmd()
		cmd.SetArgs([]string{"--confirm", first.ConfirmToken, flag, value})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "staged target") || len(api.calls()) != 1 {
			t.Fatalf("conflicting %s: %v, calls %v", flag, err, api.calls())
		}
	}
	if first.Applied || first.ConfirmToken == "" || !call("--confirm", first.ConfirmToken).Applied {
		t.Fatal("expected staged update")
	}
	body := api.seen()[2].Body
	if !strings.Contains(body, `"units":"5"`) || strings.Contains(body, `"units":"7"`) {
		t.Fatalf("file change altered defaults: %s", body)
	}
}

func TestOptionRegionsMCP(t *testing.T) {
	isolateState(t)
	api := optionEditFake{parent: strings.Replace(productWithDefaults(), "newRegionsConfig", "oldConfig", 1), patchStatus: 200, patchBody: "echo"}.server(t)
	c := newTestClient(t, api)
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, c, "set_purchase_option_regions", "regions", runSetPurchaseOptionRegions)
		return nil
	})
	call := func(a any) (*mcp.CallToolResult, error) {
		return cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_set_purchase_option_regions", Arguments: a})
	}
	changes := map[string]any{"newRegionsConfig": map[string]any{"availability": "AVAILABLE", "usdPrice": map[string]any{"currencyCode": "USD", "units": "4", "nanos": 1}, "eurPrice": map[string]any{"currencyCode": "EUR", "units": "3"}}, optionRegionsField: []any{map[string]any{"regionCode": "IN", "availability": "AVAILABLE_IF_RELEASED"}}}
	args := map[string]any{"product_id": "premium", "purchase_option_id": "permanent", "changes": changes}
	changes["state"] = "ACTIVE"
	if res, err := call(args); err == nil && !res.IsError {
		t.Fatal("unknown MCP field accepted")
	}
	delete(changes, "state")
	res, err := call(args)
	if err != nil || res.IsError {
		t.Fatalf("preview %v, %v", res, err)
	}
	var preview WriteResult
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &preview); err != nil || preview.ConfirmToken == "" || !strings.Contains(preview.Preview, "USD 4.000000001 / EUR 3, AVAILABLE") || !strings.Contains(preview.Preview, "pre-order") {
		t.Fatalf("%v %v", preview, err)
	}
	for key, value := range map[string]string{"package_name": "com.other.app", "product_id": "other", "purchase_option_id": "weekend"} {
		res, err := call(map[string]any{"confirm": preview.ConfirmToken, key: value})
		if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "staged target") || len(api.calls()) != 1 {
			t.Fatalf("conflicting %s: %v, %v, calls %v", key, res, err, api.calls())
		}
	}
	if res, err := call(map[string]any{"confirm": preview.ConfirmToken, "package_name": "com.example.app", "product_id": "premium", "purchase_option_id": "permanent"}); err != nil || res.IsError || len(api.calls()) != 3 {
		t.Fatalf("%v, %v, %v", res, err, api.calls())
	}
}
