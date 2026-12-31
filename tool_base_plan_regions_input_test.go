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

func TestPlanRegionsInput(t *testing.T) {
	isolateState(t)
	api := regionEditFake{}.server(t)
	c := newTestClient(t, api)
	for _, raw := range []string{
		`{}`, `null`, `{"regionalConfigs":[],"otherRegionsConfig":{"newSubscriberAvailability":true}}`,
		`{"regionalConfigs":[{"regionCode":"IN"}]}`,
		`{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":false},{"regionCode":"IN","newSubscriberAvailability":true}]}`,
		`{"otherRegionsConfig":{}}`,
		`{"otherRegionsConfig":{"usdPrice":{"currencyCode":"EUR","units":"5"}}}`,
		`{"otherRegionsConfig":{"eurPrice":{"currencyCode":"EUR","units":"0"}}}`,
		`{"otherRegionsConfig":{"usdPrice":{"currencyCode":"USD","units":"1","nanos":1000000000}}}`,
		`{"otherRegionsConfig":{"newSubscriberAvailability":null}}`,
		`{"otherRegionsConfig":{"newSubscriberAvailability":true,"newSubscriberAvailability":false}}`,
		`{"otherRegionsConfig":{"NewSubscriberAvailability":true}}`,
		`{"otherRegionsConfig":{"newSubscriberAvailability":true},"state":"ACTIVE"}`,
		`{"regionalConfigs":[{"regionCode":"IN","price":{"currencyCode":"INR","units":"1","extra":false}}]}`,
		`{"regionalConfigs":[{"regionCode":"IN","price":{"currencyCode":"INR","units":5}}]}`,
		`{"regionalConfigs":[{"regionCode":"IN","price":{"currencyCode":"INR","units":"-1"}}]}`,
		`{"basePlanId":"other","otherRegionsConfig":{"newSubscriberAvailability":false}}`,
	} {
		a := SetBasePlanRegionsArgs{ProductID: "premium", BasePlanID: "monthly"}
		if json.Unmarshal([]byte(raw), &a.Changes) != nil {
			continue
		}
		if res, err := runSetBasePlanRegions(t.Context(), c, a); err == nil || res.ConfirmToken != "" {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, key := range []string{"ProductID", "BasePlanID", "PackageName", "RegionsVersion"} {
		a := regionEditArgs(t, "", "", disableIndia)
		switch key {
		case "ProductID":
			a.ProductID = "../other"
		case "BasePlanID":
			a.BasePlanID = ""
		case "PackageName":
			a.PackageName = "bad/pkg"
		case "RegionsVersion":
			a.RegionsVersion = "2026/13"
		}
		if _, err := runSetBasePlanRegions(t.Context(), c, a); err == nil {
			t.Errorf("accepted invalid %s", key)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatal(api.calls())
	}
}

func TestPlanRegionsCLIStagedFile(t *testing.T) {
	isolateState(t)
	api := regionEditFake{patchStatus: 200, patchBody: "echo"}.server(t)
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	old := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = old })
	file := writeTempJSON(t, disableIndia)
	call := func(args ...string) WriteResult {
		cmd := newPlanRegionsCmd()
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
	first := call("--id", "premium", "--base-plan", "monthly", "--from-file", file)
	if err := os.WriteFile(file, []byte(mixedRegionChanges), 0600); err != nil {
		t.Fatal(err)
	}
	if first.Applied || first.ConfirmToken == "" || !call("--confirm", first.ConfirmToken).Applied {
		t.Fatal("expected staged update")
	}
	assertPlanPricePatch(t, api.seen()[4].Body, strings.Replace(subscriptionWithDefaults(), `"regionCode":"IN","newSubscriberAvailability":true`, `"regionCode":"IN","newSubscriberAvailability":false`, 1))
}

func TestPlanRegionsMCP(t *testing.T) {
	isolateState(t)
	api := regionEditFake{parent: pricedSubscription, patchStatus: 200, patchBody: "echo"}.server(t)
	c := newTestClient(t, api)
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, c, "set_base_plan_regions", "regions", runSetBasePlanRegions)
		return nil
	})
	call := func(a any) (*mcp.CallToolResult, error) {
		return cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_set_base_plan_regions", Arguments: a})
	}
	changes := map[string]any{"newSubscriberAvailability": false, "usdPrice": map[string]any{"currencyCode": "USD", "units": "4", "nanos": 1}, "eurPrice": map[string]any{"currencyCode": "EUR", "units": "3"}}
	args := map[string]any{"product_id": "premium", "base_plan_id": "monthly", "changes": map[string]any{"otherRegionsConfig": changes}}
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
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &preview); err != nil || preview.ConfirmToken == "" || !strings.Contains(preview.Preview, "USD 4.000000001 / EUR 3, new subscribers: false") {
		t.Fatalf("%v %v", preview, err)
	}
	if res, err := call(map[string]any{"confirm": preview.ConfirmToken}); err != nil || res.IsError || len(api.calls()) != 5 {
		t.Fatalf("%v, %v, %v", res, err, api.calls())
	}
}
