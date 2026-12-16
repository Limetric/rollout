package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

type CreateProductArgs struct {
	PackageName string              `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID   string              `json:"product_id,omitempty" jsonschema:"unused one-time product ID"`
	Product     *createProductInput `json:"product,omitempty" jsonschema:"Play listings, initial draft purchase options with regional pricing, and optional product settings"`
	Confirm     string              `json:"confirm,omitempty" jsonschema:"single-use token from preview"`
}

type createProductIntent struct {
	ProductID, Version string
	Product            createProductInput
}

func (i createProductIntent) path(pkg string) string {
	return "applications/" + pkg + "/onetimeproducts/" + i.ProductID
}

var missingProductMessage = regexp.MustCompile(`(?i)^(?:the )?(?:requested )?(?:one[- ]?time |in[- ]?app )?product(?: (?:with (?:product )?id )?['"]?([a-z0-9_.]+)['"]?)?? (?:was |is )?(?:not found|does not exist)[.]?$`)

// A missing URL, package or proxy route is not evidence that the ID is free.
func missingProduct(err error, id string) bool {
	var e *apiError
	if !errors.As(err, &e) || e.Status != http.StatusNotFound || e.Code != http.StatusNotFound {
		return false
	}
	switch e.Reason {
	case "productNotFound", "oneTimeProductNotFound":
		return true
	case "NOT_FOUND", "notFound":
		match := missingProductMessage.FindStringSubmatch(strings.TrimSpace(e.Message))
		return match != nil && (match[1] == "" || match[1] == id)
	}
	return false
}

func (i *createProductIntent) check(ctx context.Context, c *Client, pkg string, confirm bool) error {
	if !playPackagePattern.MatchString(pkg) || !oneTimeProductID.MatchString(i.ProductID) {
		return fmt.Errorf("supply a valid package and unused one-time product ID")
	}
	if strings.HasPrefix(i.ProductID, "android.test") {
		return fmt.Errorf("the android.test prefix is reserved by Google Play — choose another product ID")
	}
	if err := i.Product.validate(); err != nil {
		return err
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	reader := *c
	reader.http = &client
	quote, err := runConvertRegionPrices(ctx, &reader, ConvertRegionPricesArgs{PackageName: pkg, Price: "USD:1"})
	if err != nil {
		return err
	}
	if confirm && i.Version != quote.RegionsVersion {
		return fmt.Errorf("regions version changed — run a fresh preview")
	}
	i.Version = quote.RegionsVersion
	currencies := map[string]string{}
	for _, q := range quote.Regions {
		if q.Price != nil {
			currencies[q.Region] = q.Price.Currency
		}
	}
	for _, opt := range i.Product.Options {
		for _, r := range opt.Regions {
			if currencies[r.Code] == "" || r.Price.Currency != currencies[r.Code] {
				return fmt.Errorf("purchase option %s: check the market and local currency for %s with play_convert_region_prices", opt.ID, r.Code)
			}
		}
	}
	_, err = runGetProduct(ctx, &reader, GetProductArgs{PackageName: pkg, ProductID: i.ProductID})
	if err == nil {
		return fmt.Errorf("product already exists — choose an unused ID")
	}
	if !missingProduct(err, i.ProductID) {
		return fmt.Errorf("cannot establish product absence — check the package and permissions: %w", err)
	}
	return nil
}

// Only the first buy option can receive Play's implicit legacy flag, and
// only if the caller hasn't set it there or selected another buy option.
func (p createProductInput) defaultLegacyOption() string {
	first := ""
	for _, o := range p.Options {
		if o.Buy == nil {
			continue
		}
		if o.Buy.LegacyCompatible != nil && (first == "" || *o.Buy.LegacyCompatible) {
			return ""
		}
		if first == "" {
			first = o.ID
		}
	}
	return first
}

func runCreateProduct(ctx context.Context, c *Client, a CreateProductArgs) (WriteResult, error) {
	const tool = "create_product"
	if a.Confirm != "" {
		if a.ProductID != "" || a.PackageName != "" {
			p, err := peekMutation(a.Confirm)
			if err != nil {
				return WriteResult{}, err
			}
			var staged createProductIntent
			if p.Tool != tool || json.Unmarshal(p.Payload, &staged) != nil || (a.PackageName != "" && a.PackageName != p.PackageName) || (a.ProductID != "" && a.ProductID != staged.ProductID) {
				return WriteResult{}, fmt.Errorf("confirmation conflicts with staged target — check the preview")
			}
		}
		return applyConfirmed(ctx, c, tool, a.Confirm)
	}
	pkg, err := c.resolvePackage(a.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	if a.Product == nil {
		return WriteResult{}, fmt.Errorf("provide the product using --from-file or MCP product")
	}
	i := createProductIntent{ProductID: a.ProductID, Product: *a.Product}
	if err := i.check(ctx, c, pkg, false); err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.path(pkg), err))
	}
	summary := fmt.Sprintf("Create %s (regions version %s). All purchase options start in DRAFT without activation.\n%s\nPause external edits. Play uses an upsert and can overwrite a product created by another editor between the final check and submission.", i.path(pkg), i.Version, jsonRow(i.Product))
	if id := i.Product.defaultLegacyOption(); id != "" {
		summary += fmt.Sprintf("\nlegacyCompatible is unset for the first buy option (%s). Set legacyCompatible=true explicitly if older billing clients need access.", id)
	}
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, Dispatch: dispatchCreateProduct, PackageName: pkg, Payload: i, Summary: summary})
}

func (c *Client) applyCreateProduct(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i createProductIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged product: %w", err)
	}
	pkg := p.PackageName
	lock, err := acquirePriceLock(ctx, "product", pkg, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.path(pkg)
	if err := i.check(ctx, c, pkg, true); err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	data, _ := decodeRow(jsonRow(i.Product))
	body := data.(map[string]any)
	mask := strings.Join(slices.Sorted(maps.Keys(body)), ",")
	body["packageName"], body["productId"] = pkg, i.ProductID
	query := url.Values{"allowMissing": {"true"}, "updateMask": {mask}, "regionsVersion.version": {i.Version}}
	raw, err := c.patchCatalogue(ctx, path, query, body)
	if err != nil {
		return nil, fmt.Errorf("create %s — check the outcome and permissions in Play Console before retrying: %w", path, err)
	}
	states, err := i.verify(pkg, body, raw)
	if err != nil {
		return nil, fmt.Errorf("cannot verify creation of %s — check Play Console before retrying: %w", path, err)
	}
	return &applyOutcome{Detail: fmt.Sprintf("Created %s. Purchase options: %s. Changes can take a few hours to propagate.", path, strings.Join(states, ", "))}, nil
}

func (i createProductIntent) verify(pkg string, want map[string]any, raw []byte) ([]string, error) {
	got, err := catalogueDocument(pkg, i.ProductID, raw)
	if err != nil {
		return nil, err
	}
	version, _ := got["regionsVersion"].(map[string]any)
	if version["version"] != i.Version {
		return nil, fmt.Errorf("missing or unexpected regions version")
	}
	_, options, err := purchaseOptionRows(got)
	if err != nil {
		return nil, err
	}
	expected := want["purchaseOptions"].([]any)
	if len(options) != len(expected) {
		return nil, fmt.Errorf("unexpected purchase option count")
	}
	defaultLegacy := i.Product.defaultLegacyOption()
	var states []string
	for _, item := range expected {
		opt := item.(map[string]any)
		id := opt["purchaseOptionId"].(string)
		row := options[id]
		opt["state"] = "DRAFT"
		state := fmt.Sprintf("%s %s", id, row["state"])
		if buy, ok := opt["buyOption"].(map[string]any); ok {
			actual, _ := row["buyOption"].(map[string]any)
			legacy := actual["legacyCompatible"] == true
			if id == defaultLegacy && legacy {
				buy["legacyCompatible"] = true
			}
			state += fmt.Sprintf(" (legacyCompatible=%t)", legacy)
		}
		if row == nil || !normalizeOptionResponse(opt) || !normalizeOptionResponse(row) || !reflect.DeepEqual(opt, row) {
			return nil, fmt.Errorf("unexpected terms or state for purchase option %s", id)
		}
		states = append(states, state)
	}
	for _, doc := range []map[string]any{want, got} {
		if err := normalizeCatalogueFields(doc); err != nil {
			return nil, err
		}
		if tax, ok := doc["taxAndComplianceSettings"].(map[string]any); ok && len(tax) == 0 {
			delete(doc, "taxAndComplianceSettings")
		}
	}
	for _, field := range []string{"listings", "offerTags", "taxAndComplianceSettings", "restrictedPaymentCountries"} {
		if !reflect.DeepEqual(want[field], got[field]) {
			return nil, fmt.Errorf("unexpected %s", field)
		}
	}
	return states, nil
}

func init() { productCmd.AddCommand(newCreateProductCmd()) }
func newCreateProductCmd() *cobra.Command {
	var a CreateProductArgs
	var file string
	cmd := &cobra.Command{
		Use: "create", Short: "Create a one-time product with draft purchase options",
		Args: cobra.NoArgs, Annotations: mcpTool("create_product"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := a
			if args.Confirm == "" {
				if file == "" {
					return fmt.Errorf("pass --from-file product.json")
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("read --from-file: %w", err)
				}
				if err := json.Unmarshal(data, &args.Product); err != nil {
					return fmt.Errorf("read one-time product: %w", err)
				}
			}
			return runPlayWrite(cmd, args, runCreateProduct)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with listings and initial purchase options")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}
