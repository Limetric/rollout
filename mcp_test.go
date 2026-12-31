package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

// listTools spins up an MCP server, registers tools through the given
// callback, and lists what a host would see.
func listTools(t *testing.T, register func(ctx context.Context, server *mcp.Server) error) []string {
	t.Helper()
	cs := connectTestMCP(t, register)
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := make([]string, len(res.Tools))
	for i, tool := range res.Tools {
		names[i] = tool.Name
	}
	return names
}

func connectTestMCP(t *testing.T, register func(ctx context.Context, server *mcp.Server) error) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "rollout", Version: "test"}, nil)
	if err := register(ctx, server); err != nil {
		t.Fatalf("register: %v", err)
	}

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	session, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	return cs
}

type stubArgs struct {
	Track string `json:"track" jsonschema:"the track to read"`
}

type stubResult struct {
	Track  string `json:"track"`
	Source string `json:"source"`
}

// TestRegistrarAppliesPlatformPrefix is the rule AGENTS.md states: tool names
// are written unprefixed at the registration site, and the registrar namespaces
// them. A hand-written prefix would double up.
func TestRegistrarAppliesPlatformPrefix(t *testing.T) {
	names := listTools(t, func(ctx context.Context, server *mcp.Server) error {
		reg := &toolRegistrar{server: server, prefix: playPlatformName + "_"}
		addTool(reg, struct{}{}, "tracks", "List tracks",
			func(_ context.Context, _ struct{}, args stubArgs) (stubResult, error) {
				return stubResult{Track: args.Track, Source: "handler"}, nil
			})
		return nil
	})

	if len(names) != 1 || names[0] != "play_tracks" {
		t.Fatalf("registered tools = %v, want [play_tracks]", names)
	}
}

// TestUnconfiguredPlatformIsSkippedNotFatal: an MCP host must still get the
// platforms that do work. A second, unconfigured store cannot take the server
// down with it.
func TestUnconfiguredPlatformIsSkippedNotFatal(t *testing.T) {
	working := &Platform{
		Name: "working", Title: "Working Store",
		RegisterMCP: func(_ context.Context, reg *toolRegistrar) error {
			addTool(reg, struct{}{}, "tracks", "List tracks",
				func(_ context.Context, _ struct{}, _ stubArgs) (stubResult, error) { return stubResult{}, nil })
			return nil
		},
	}
	broken := &Platform{
		Name: "broken", Title: "Broken Store",
		RegisterMCP: func(context.Context, *toolRegistrar) error {
			return errors.New("no credentials")
		},
	}

	names := listTools(t, func(ctx context.Context, server *mcp.Server) error {
		return registerPlatformsOn(ctx, server, []*Platform{working, broken})
	})
	if len(names) != 1 || names[0] != "working_tracks" {
		t.Fatalf("registered tools = %v, want only the working platform's", names)
	}
}

// TestNoServablePlatformIsAnError: an MCP host cannot surface an empty tool
// list as a setup problem, so that case has to fail loudly.
func TestNoServablePlatformIsAnError(t *testing.T) {
	broken := &Platform{
		Name: "broken", Title: "Broken Store",
		RegisterMCP: func(context.Context, *toolRegistrar) error { return errors.New("no credentials") },
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "rollout", Version: "test"}, nil)
	err := registerPlatformsOn(context.Background(), server, []*Platform{broken})
	if err == nil {
		t.Fatal("expected an error when no platform could be served")
	}
	if !strings.Contains(err.Error(), "rollout doctor") {
		t.Errorf("error should point at the fix: %v", err)
	}
}

// TestToolResultCarriesTextAndStructuredContent: hosts read one or the other,
// so a tool has to return both.
func TestToolResultCarriesTextAndStructuredContent(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "rollout", Version: "test"}, nil)
	reg := &toolRegistrar{server: server, prefix: playPlatformName + "_"}
	addTool(reg, struct{}{}, "tracks", "List tracks",
		func(_ context.Context, _ struct{}, args stubArgs) (stubResult, error) {
			return stubResult{Track: args.Track, Source: "handler"}, nil
		})

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	session, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer session.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "play_tracks",
		Arguments: map[string]any{"track": "production"},
	})
	if err != nil {
		t.Fatalf("call tool: %v", err)
	}
	if len(res.Content) == 0 {
		t.Fatal("tool returned no text content")
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected text content, got %T", res.Content[0])
	}
	var decoded stubResult
	if err := json.Unmarshal([]byte(text.Text), &decoded); err != nil {
		t.Fatalf("text content is not JSON: %v", err)
	}
	if decoded.Track != "production" {
		t.Errorf("text content = %+v, want the handler's result", decoded)
	}
	if res.StructuredContent == nil {
		t.Error("tool returned no structured content")
	}
}

func TestToolErrorNamesTheTool(t *testing.T) {
	err := toolError("play_tracks", errors.New("boom"))
	if !strings.Contains(err.Error(), "play_tracks") {
		t.Errorf("error should name the tool: %v", err)
	}
}

// TestCLIAndMCPSurfacesMatch is the sync check AGENTS.md asks for: a tool that
// exists on only one front-end is a tool an agent or a script will ask for and
// not find. Registration happens in two places by design (a Cobra command and
// an addTool call), and the two names differ on purpose, so each command
// declares the MCP tool it shares a handler with and this compares the sets.
func TestCLIAndMCPSurfacesMatch(t *testing.T) {
	clearPlayEnv(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, `{}`) })
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	t.Setenv("MICROSOFT_API_BASE_URL", api.URL)
	original := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = original })

	for _, p := range platforms() {
		t.Run(p.Name, func(t *testing.T) { assertSurfacesMatch(t, p) })
	}
}

func assertSurfacesMatch(t *testing.T, p *Platform) {
	t.Helper()
	names := listTools(t, func(ctx context.Context, server *mcp.Server) error {
		return registerPlatformsOn(ctx, server, []*Platform{p})
	})

	registered := map[string]bool{}
	for _, name := range names {
		if !strings.HasPrefix(name, p.Name+"_") {
			t.Errorf("tool %q is not namespaced — the registrar applies the prefix", name)
			continue
		}
		registered[strings.TrimPrefix(name, p.Name+"_")] = true
	}

	declared := map[string]string{} // MCP tool name -> CLI path
	for _, cmd := range p.Commands {
		collectMCPTools(t, cmd, "rollout "+p.Name+" "+cmd.Name(), declared)
	}

	for tool, path := range declared {
		if !registered[tool] {
			t.Errorf("`%s` declares MCP tool %s_%s, which is not registered on the MCP server", path, p.Name, tool)
		}
	}
	for tool := range registered {
		if _, ok := declared[tool]; !ok {
			t.Errorf("MCP tool %s_%s has no CLI subcommand — add one to the platform's Commands and tag it with mcpTool(%q)", p.Name, tool, tool)
		}
	}
}

// collectMCPTools walks a command subtree, gathering the MCP tool each runnable
// command declares. A runnable command with no declaration is the failure this
// catches: it would be reachable from the CLI and invisible to an agent.
func collectMCPTools(t *testing.T, cmd *cobra.Command, path string, out map[string]string) {
	t.Helper()
	if cmd.Runnable() {
		tool := cmd.Annotations[mcpAnnotation]
		if tool == "" {
			t.Errorf("`%s` is runnable but declares no MCP tool — tag it with Annotations: mcpTool(\"…\")", path)
		} else if existing, dup := out[tool]; dup {
			t.Errorf("`%s` and `%s` both claim MCP tool %s", existing, path, tool)
		} else {
			out[tool] = path
		}
	}
	for _, sub := range cmd.Commands() {
		if sub.Name() == "help" || sub.Name() == "completion" {
			continue
		}
		collectMCPTools(t, sub, path+" "+sub.Name(), out)
	}
}

// TestUnconfiguredPlayIsSkipped exercises the real platform: an MCP host with
// no Play credentials must still start, with the reason in its server log.
func TestUnconfiguredPlayIsSkipped(t *testing.T) {
	clearPlayEnv(t)
	original := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = original })
	captureWarnings(t)

	server := mcp.NewServer(&mcp.Implementation{Name: "rollout", Version: "test"}, nil)
	err := registerPlatformsOn(context.Background(), server, []*Platform{playPlatform})
	if err == nil {
		t.Fatal("expected an error when the only platform cannot be served")
	}
	if !strings.Contains(err.Error(), "rollout doctor") {
		t.Errorf("error should point at the fix: %v", err)
	}
}

// TestReportFileWritesAreNotMCPArguments: play_report reads. Serving an output
// path over MCP would let an agent create a file at any path the server can
// write to, with no preview and no confirm token — the thing safety.go exists
// to prevent for every other write rollout performs.
func TestReportFileWritesAreNotMCPArguments(t *testing.T) {
	schema, err := json.Marshal(mcpSchemaFor[ReportArgs](t))
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	for _, banned := range []string{"force", `"out"`} {
		if strings.Contains(string(schema), banned) {
			t.Errorf("the MCP input schema exposes %s: %s", banned, schema)
		}
	}
	// The rest of the arguments are still there, so this is not passing by
	// virtue of an empty schema.
	for _, want := range []string{"package_name", "kind", "month", "dimension", "object", "max_rows"} {
		if !strings.Contains(string(schema), want) {
			t.Errorf("schema is missing %q: %s", want, schema)
		}
	}
}

// mcpSchemaFor returns the input schema the MCP SDK derives for an Args struct.
func mcpSchemaFor[A any](t *testing.T) any {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "rollout", Version: "test"}, nil)
	reg := &toolRegistrar{server: server, prefix: playPlatformName + "_"}
	addTool(reg, struct{}{}, "probe", "probe",
		func(_ context.Context, _ struct{}, _ A) (struct{}, error) { return struct{}{}, nil })

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	session, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(res.Tools) != 1 {
		t.Fatalf("tools = %d, want 1", len(res.Tools))
	}
	return res.Tools[0].InputSchema
}

func TestGetProductMCPRegionalOutput(t *testing.T) {
	clearPlayEnv(t)
	var regions []string
	for i := range 140 {
		code := string([]byte{'A' + byte(i/26), 'A' + byte(i%26)})
		regions = append(regions, `{"regionCode":"`+code+`","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"3","nanos":990000001}}`)
	}
	configs := `"regionalPricingAndAvailabilityConfigs":[` + strings.Join(regions, ",") + `]`
	body := `{"productId":"premium","extra":true,"purchaseOptions":[{"purchaseOptionId":"buy","buyOption":{},` + configs + `},{"purchaseOptionId":"rent","rentOption":{},` + configs + `}]}`
	api := newFakePlayAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, body) })
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	original := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = original })
	cs := connectTestMCP(t, func(ctx context.Context, server *mcp.Server) error {
		return registerPlatformsOn(ctx, server, []*Platform{playPlatform})
	})
	for _, raw := range []bool{false, true} {
		args := map[string]any{"product_id": "premium"}
		if raw {
			args["include_raw"] = true
		}
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_get_product", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("get_product: %v, %v", res, err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		t.Logf("include_raw=%t: %d bytes", raw, len(text))
		if !raw && len(text) >= 50000 {
			t.Fatalf("default MCP text is too large")
		}
		structured, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		for _, data := range []string{text, string(structured)} {
			var product GetProductResult
			if err := json.Unmarshal([]byte(data), &product); err != nil {
				t.Fatal(err)
			}
			if len(product.PurchaseOptions) != 2 || (len(product.Raw) > 0) != raw || (raw && !strings.Contains(string(product.Raw), `"extra":true`)) {
				t.Fatalf("unexpected options or raw field with include_raw=%t", raw)
			}
			for _, option := range product.PurchaseOptions {
				if len(option.RegionalConfigs) != 140 || !strings.Contains(string(option.RegionalConfigs[139]), "990000001") {
					t.Fatal("lost regional price")
				}
			}
		}
	}
}

func TestProductOfferMCP(t *testing.T) {
	clearPlayEnv(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, `{"oneTimeProductOffers":[`+discountedOfferJSON+`]}`)
	})
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	original := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = original })
	cs := connectTestMCP(t, func(ctx context.Context, server *mcp.Server) error {
		return registerPlatformsOn(ctx, server, []*Platform{playPlatform})
	})
	for _, name := range []string{"play_product_offers", "play_get_product_offer"} {
		args := map[string]any{"product_id": "premium", "purchase_option_id": "buy-now"}
		if name == "play_get_product_offer" {
			args["offer_id"] = "sale"
		}
		for _, raw := range []bool{false, true} {
			if raw {
				args["include_raw"] = true
			}
			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil || res.IsError {
				t.Fatalf("%s: %v, %v", name, res, err)
			}
			data, err := json.Marshal(res.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range []string{string(data), res.Content[0].(*mcp.TextContent).Text} {
				if !strings.Contains(s, `"offer_id":"sale"`) || strings.Contains(s, `"absoluteDiscount"`) != (raw || name == "play_get_product_offer") || strings.Contains(s, `"extra":true`) != raw {
					t.Errorf("%s include_raw=%t: %s", name, raw, s)
				}
			}
		}
	}
}

func TestProductOfferMCPInventory(t *testing.T) {
	clearPlayEnv(t)
	var regions, offers []string
	for i := range 150 {
		code := string([]byte{'A' + byte(i/26), 'A' + byte(i%26)})
		regions = append(regions, `{"regionCode":"`+code+`","availability":"AVAILABLE","absoluteDiscount":{"currencyCode":"USD","units":"1","nanos":1}}`)
	}
	for i := range 10 {
		kind := "discountedOffer"
		if i == 9 {
			kind = "futureOffer"
		}
		offers = append(offers, `{`+offerParent+`,"offerId":"sale-`+string(rune('a'+i))+`","state":"ACTIVE","`+kind+`":{},"regionalPricingAndAvailabilityConfigs":[`+strings.Join(regions, ",")+`]}`)
	}
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RawQuery {
		case "pageSize=1":
			writeJSON(w, 200, `{"oneTimeProductOffers":[`+offers[0]+`],"nextPageToken":"a+b/c="}`)
		case "pageSize=1&pageToken=a%2Bb%2Fc%3D":
			writeJSON(w, 200, `{"oneTimeProductOffers":[`+offers[1]+`]}`)
		default:
			writeJSON(w, 200, `{"oneTimeProductOffers":[`+strings.Join(offers, ",")+`]}`)
		}
	})
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	original := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = original })
	cs := connectTestMCP(t, func(ctx context.Context, server *mcp.Server) error {
		return registerPlatformsOn(ctx, server, []*Platform{playPlatform})
	})
	args := map[string]any{"product_id": "premium", "purchase_option_id": "buy-now"}
	call := func() string {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_product_offers", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("call: %v, %v", res, err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		structured, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("text %d bytes, structured %d bytes", len(text), len(structured))
		if len(text) > 50000 || len(structured) > 50000 {
			t.Fatal("oversized offer inventory")
		}
		return text
	}
	summary := call()
	if strings.Count(summary, `"region_count":150`) != 10 || !strings.Contains(summary, `"offer_id":"sale-j"`) || !strings.Contains(summary, `"kind":"unknown"`) || strings.Contains(summary, "absoluteDiscount") || strings.Contains(summary, `"raw"`) {
		t.Fatal("incomplete or verbose summary")
	}
	args["include_details"] = true
	first := call()
	if !strings.Contains(first, `"next_page_token":"a+b/c="`) || !strings.Contains(first, `"truncated":true`) || strings.Count(first, "absoluteDiscount") != 150 {
		t.Fatal("missing first detail page or continuation")
	}
	args["page_token"] = "a+b/c="
	last := call()
	if strings.Contains(last, "next_page_token") || !strings.Contains(last, `"offer_id":"sale-b"`) || !strings.Contains(last, `"truncated":true`) {
		t.Fatal("last page must not claim to be the entire inventory")
	}
	if seen := api.seen(); len(seen) != 3 || seen[0].Query != "pageSize=50" {
		t.Fatalf("requests = %v", api.calls())
	}
}

func TestDeleteProductMCPBlockers(t *testing.T) {
	clearPlayEnv(t)
	var regions, options []string
	for i := range 180 {
		code := string([]byte{'A' + byte(i/26), 'A' + byte(i%26)})
		regions = append(regions, `{"regionCode":"`+code+`","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"5","nanos":1}}`)
	}
	for _, id := range []string{"first", "buy-now", "third", "last"} {
		options = append(options, `{"purchaseOptionId":"`+id+`","state":"ACTIVE","buyOption":{},"regionalPricingAndAvailabilityConfigs":[`+strings.Join(regions, ",")+`]}`)
	}
	product := strings.Replace(emptyDeleteProduct, "[]", "["+strings.Join(options, ",")+"]", 1)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("unexpected write: %s", r.Method)
		}
		switch r.RequestURI {
		case offerProductPath:
			writeJSON(w, 200, product)
		case productOffersPath:
			writeJSON(w, 200, `{"oneTimeProductOffers":[`+draftDiscount+`]}`)
		default:
			writeJSON(w, 200, `{}`)
		}
	})
	t.Setenv("PLAY_API_BASE_URL", api.URL)
	t.Setenv("PLAY_PACKAGE_NAME", "com.example.app")
	original := configPath
	configPath = writeConfig(t, "")
	t.Cleanup(func() { configPath = original })
	cs := connectTestMCP(t, func(ctx context.Context, server *mcp.Server) error {
		return registerPlatformsOn(ctx, server, []*Platform{playPlatform})
	})
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_delete_product", Arguments: map[string]any{"product_id": "premium"}})
	if err != nil || !res.IsError || len(api.calls()) != 5 {
		t.Fatalf("expected blocked deletion after inventory: %v, %v", err, api.calls())
	}
	msg := res.Content[0].(*mcp.TextContent).Text
	t.Logf("error bytes %d, blocker offset %d", len(msg), strings.Index(msg, "early"))
	if len(msg) > 1000 || !strings.Contains(msg, "buy-now") || !strings.Contains(msg, "early") || !strings.Contains(msg, "DRAFT") || strings.Contains(msg, "USD") || !strings.Contains(msg, "play_get_product_offer") {
		t.Fatal("missing or oversized blocker report")
	}
}
