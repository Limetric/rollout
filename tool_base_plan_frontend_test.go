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

func TestUpdateBasePlanCLI(t *testing.T) {
	isolateState(t)
	api := regionEditFake{patchStatus: 200, patchBody: "echo"}.server(t)
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	old := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = old })
	file := writeTempJSON(t, `{"offerTags":[{"tag":"gold"}]}`)
	call := func(args ...string) (WriteResult, error) {
		cmd := newBasePlanCmd(false)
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
	first, err := call("--id", "premium", "--base-plan", "monthly", "--from-file", file)
	if err != nil || first.ConfirmToken == "" || !strings.Contains(first.Preview, "gold") {
		t.Fatalf("%v %v", first, err)
	}
	if err := os.WriteFile(file, []byte(`{"offerTags":[{"tag":"silver"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"--id": "other", "--base-plan": "yearly", "--regions-version": "2022/01", "--package": "com.other.app"} {
		if _, err := call("--confirm", first.ConfirmToken, k, v); err == nil || len(api.calls()) != 2 {
			t.Fatalf("conflicting %s: %v", k, err)
		}
	}
	res, err := call("--confirm", first.ConfirmToken)
	if err != nil || !res.Applied || len(api.calls()) != 5 || !strings.Contains(api.seen()[4].Body, "gold") {
		t.Fatalf("%v %v %v", res, err, api.calls())
	}
}

func TestUpdateBasePlanMCP(t *testing.T) {
	isolateState(t)
	api := regionEditFake{patchStatus: 200, patchBody: "echo"}.server(t)
	c := newTestClient(t, api)
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, c, "update_base_plan", "update", runUpdateBasePlan)
		return nil
	})
	call := func(a any) (*mcp.CallToolResult, error) {
		return cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_update_base_plan", Arguments: a})
	}
	var changes map[string]any
	if err := json.Unmarshal([]byte(`{"offerTags":[{"tag":"vip"}],"autoRenewingBasePlanType":{"gracePeriodDuration":"P7D"}}`), &changes); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"product_id": "premium", "base_plan_id": "monthly", "changes": changes}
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
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &preview); err != nil || preview.ConfirmToken == "" || !strings.Contains(preview.Preview, "P3D") || !strings.Contains(preview.Preview, `Linked offers`) {
		t.Fatalf("%v %v", preview, err)
	}
	if res, err := call(map[string]any{"confirm": preview.ConfirmToken}); err != nil || res.IsError || len(api.calls()) != 5 {
		t.Fatalf("%v, %v, %v", res, err, api.calls())
	}
	body := api.seen()[4].Body
	for _, term := range []string{`"gracePeriodDuration":"P7D"`, `"offerTags":[{"tag":"vip"}]`} {
		if !strings.Contains(body, term) {
			t.Errorf("missing %s in %s", term, body)
		}
	}
}
