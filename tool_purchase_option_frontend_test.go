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

func TestUpdatePurchaseOptionCLI(t *testing.T) {
	isolateState(t)
	api := optionEditFake{patchStatus: 200, patchBody: "echo"}.server(t)
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	old := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = old })
	file := writeTempJSON(t, `{"offerTags":[{"tag":"gold"}]}`)
	call := func(args ...string) (WriteResult, error) {
		cmd := newPurchaseOptionCmd(false)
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
	first, err := call("--id", "premium", "--purchase-option", "permanent", "--from-file", file)
	if err != nil || first.ConfirmToken == "" || !strings.Contains(first.Preview, "gold") {
		t.Fatalf("%v %v", first, err)
	}
	if err := os.WriteFile(file, []byte(`{"offerTags":[{"tag":"silver"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"--id": "other", "--purchase-option": "weekend", "--package": "com.other.app"} {
		if _, err := call("--confirm", first.ConfirmToken, k, v); err == nil || len(api.calls()) != 1 {
			t.Fatalf("conflicting %s: %v", k, err)
		}
	}
	res, err := call("--confirm", first.ConfirmToken)
	if err != nil || !res.Applied || len(api.calls()) != 3 || !strings.Contains(api.seen()[2].Body, "gold") {
		t.Fatalf("%v %v %v", res, err, api.calls())
	}
}

func TestUpdatePurchaseOptionMCP(t *testing.T) {
	isolateState(t)
	api := optionEditFake{patchStatus: 200, patchBody: "echo"}.server(t)
	c := newTestClient(t, api)
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, c, "update_purchase_option", "update", runUpdatePurchaseOption)
		return nil
	})
	call := func(a any) (*mcp.CallToolResult, error) {
		return cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_update_purchase_option", Arguments: a})
	}
	var changes map[string]any
	if err := json.Unmarshal([]byte(`{"offerTags":[{"tag":"vip"}],"buyOption":{"multiQuantityEnabled":false}}`), &changes); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"product_id": "premium", "purchase_option_id": "permanent", "changes": changes}
	changes["state"] = false
	if res, err := call(args); err == nil && !res.IsError {
		t.Fatal("output-only field accepted")
	}
	delete(changes, "state")
	res, err := call(args)
	if err != nil || res.IsError {
		t.Fatalf("preview %v, %v", res, err)
	}
	var preview WriteResult
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &preview); err != nil || preview.ConfirmToken == "" || !strings.Contains(preview.Preview, "true → false") || !strings.Contains(preview.Preview, `Linked offers`) {
		t.Fatalf("%v %v", preview, err)
	}
	if res, err := call(map[string]any{"confirm": preview.ConfirmToken}); err != nil || res.IsError || len(api.calls()) != 3 {
		t.Fatalf("%v, %v, %v", res, err, api.calls())
	}
	body := api.seen()[2].Body
	for _, term := range []string{`"multiQuantityEnabled":false`, `"offerTags":[{"tag":"vip"}]`} {
		if !strings.Contains(body, term) {
			t.Errorf("missing %s in %s", term, body)
		}
	}
}

func TestPurchaseOptionExpirationClear(t *testing.T) {
	isolateState(t)
	parent := strings.Replace(productWithDefaults(), "P30D", "P1D", 1)
	cleared := strings.Replace(parent, `,"expirationPeriod":"P1D"`, "", 1)
	api := purchaseOptionReadbackFake(t, parent, cleared, cleared)
	c := newTestClient(t, api)
	token := stagePurchaseOption(t, c, api, false, purchaseOptionArgs(t, "weekend", `{"rentOption":{"expirationPeriod":""}}`), "P1D", "consumption time limit")
	res, err := runConfirm(t.Context(), c, token)
	if err != nil || !res.Applied || len(api.calls()) != 4 || strings.Contains(api.seen()[2].Body, "expirationPeriod") {
		t.Fatalf("clear: %v %v %v", res, err, api.calls())
	}
}
