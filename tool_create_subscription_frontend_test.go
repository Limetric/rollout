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

func TestCreateSubscriptionCLI(t *testing.T) {
	isolateState(t)
	api := createSubscriptionAPI(t)
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	old := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = old })
	file := writeTempJSON(t, subscriptionTitleChange)
	call := func(args ...string) (WriteResult, error) {
		cmd := newCreateSubscriptionCmd()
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
		if _, err := call("--confirm", first.ConfirmToken, k, v); err == nil || len(api.calls()) != 4 {
			t.Fatalf("conflicting %s: %v", k, err)
		}
	}
	res, err := call("--confirm", first.ConfirmToken)
	if err != nil || !res.Applied || len(api.calls()) != 9 || !strings.Contains(api.seen()[8].Body, "Gold") {
		t.Fatalf("%v %v %v", res, err, api.calls())
	}
}

func TestCreateSubscriptionMCP(t *testing.T) {
	isolateState(t)
	api := createSubscriptionAPI(t)
	c := newTestClient(t, api)
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, c, "create_subscription", "create", runCreateSubscription)
		return nil
	})
	call := func(a any) (*mcp.CallToolResult, error) {
		return cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_create_subscription", Arguments: a})
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(initialSubscriptionJSON()), &input); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"product_id": "premium", "subscription": input}
	input["archived"] = false
	if res, err := call(args); err == nil && !res.IsError {
		t.Fatal("output-only field accepted")
	}
	delete(input, "archived")
	res, err := call(args)
	if err != nil || res.IsError {
		t.Fatalf("preview %v, %v", res, err)
	}
	var preview WriteResult
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &preview); err != nil || preview.ConfirmToken == "" || !strings.Contains(preview.Preview, "monthly") {
		t.Fatalf("%v %v", preview, err)
	}
	if res, err := call(map[string]any{"confirm": preview.ConfirmToken}); err != nil || res.IsError || len(api.calls()) != 11 {
		t.Fatalf("%v, %v, %v", res, err, api.calls())
	}
}
