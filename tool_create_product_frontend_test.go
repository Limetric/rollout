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

func TestCreateProductCLI(t *testing.T) {
	isolateState(t)
	api := createProductFake{}.server(t)
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	old := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = old })
	file := writeTempJSON(t, newProductJSON)
	call := func(args ...string) (WriteResult, error) {
		cmd := newCreateProductCmd()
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
	first, err := call("--id", "premium", "--from-file", file)
	if err != nil || first.ConfirmToken == "" || !strings.Contains(first.Preview, "Gold") {
		t.Fatalf("%v %v", first, err)
	}
	if err := os.WriteFile(file, []byte(strings.ReplaceAll(newProductJSON, "Gold", "Silver")), 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"--id": "other", "--package": "com.other.app"} {
		if _, err := call("--confirm", first.ConfirmToken, k, v); err == nil || len(api.calls()) != 2 {
			t.Fatalf("conflicting %s: %v", k, err)
		}
	}
	res, err := call("--confirm", first.ConfirmToken)
	if err != nil || !res.Applied || len(api.calls()) != 5 || !strings.Contains(api.seen()[4].Body, "Gold") {
		t.Fatalf("%v %v %v", res, err, api.calls())
	}
}

func TestCreateProductMCP(t *testing.T) {
	isolateState(t)
	api := createProductFake{}.server(t)
	c := newTestClient(t, api)
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, c, "create_product", "create", runCreateProduct)
		return nil
	})
	call := func(a any) (*mcp.CallToolResult, error) {
		return cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_create_product", Arguments: a})
	}
	var changes map[string]any
	if err := json.Unmarshal([]byte(newProductJSON), &changes); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"product_id": "premium", "product": changes}
	options := changes["purchaseOptions"].([]any)
	buy := options[0].(map[string]any)
	buy["state"] = "ACTIVE"
	if res, err := call(args); err == nil && !res.IsError {
		t.Fatal("output-only field accepted")
	}
	delete(buy, "state")
	res, err := call(args)
	if err != nil || res.IsError {
		t.Fatalf("preview %v, %v", res, err)
	}
	var preview WriteResult
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &preview); err != nil || preview.ConfirmToken == "" || !strings.Contains(preview.Preview, "upsert") || !strings.Contains(preview.Preview, "rental") {
		t.Fatalf("%v %v", preview, err)
	}
	if res, err := call(map[string]any{"confirm": preview.ConfirmToken}); err != nil || res.IsError || len(api.calls()) != 5 {
		t.Fatalf("%v %v %v", res, err, api.calls())
	}
}

func TestMissingProductEvidence(t *testing.T) {
	for msg, want := range map[string]bool{
		"One-time product not found":                    true,
		"Product premium does not exist.":               true,
		"Product other does not exist.":                 false,
		"Product endpoint not found":                    false,
		"Requested entity was not found.":               false,
		"Package not found":                             false,
		"The requested one-time product was not found.": true,
	} {
		e := &apiError{Status: 404, Code: 404, Reason: "NOT_FOUND", Message: msg}
		if missingProduct(e, "premium") != want {
			t.Errorf("unexpected missing product decision for %q", msg)
		}
	}
}
