package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

type DeleteProductArgs struct {
	PackageName string `json:"package_name,omitempty" jsonschema:"Android package name, defaults to the configured app"`
	ProductID   string `json:"product_id,omitempty" jsonschema:"required for preview: modern one-time product ID"`
	Confirm     string `json:"confirm,omitempty" jsonschema:"single-use token, permanent deletion requires two confirmations"`
}

type deleteProductIntent struct {
	ProductID string
	Digest    [sha256.Size]byte
}

func (i deleteProductIntent) path(pkg string) string {
	return "applications/" + pkg + "/oneTimeProducts/" + i.ProductID
}

// Serialize only the fields not already rendered separately. This preserves
// localized descriptions and unmodeled settings without repeating prices.
func deletionSettings(fields map[string]any, exclude ...string) string {
	settings := make(map[string]any, len(fields))
	for k, v := range fields {
		settings[k] = v
	}
	for _, k := range exclude {
		delete(settings, k)
	}
	data, _ := json.Marshal(settings) // fields come from valid JSON decoded with UseNumber
	return string(data)
}

func (i deleteProductIntent) snapshot(ctx context.Context, c *Client, pkg string) ([]byte, string, error) {
	if !playPackagePattern.MatchString(pkg) || !oneTimeProductID.MatchString(i.ProductID) {
		return nil, "", fmt.Errorf("invalid package_name or product_id — pass --package and --id from rollout play products")
	}
	p, err := runGetProduct(ctx, c, GetProductArgs{PackageName: pkg, ProductID: i.ProductID, IncludeRaw: true})
	if err != nil {
		return nil, "", err
	}
	raw, _ := decodeRow(p.Raw)
	fields, _ := raw.(map[string]any)
	options, ok := fields["purchaseOptions"].([]any)
	if !ok || fields["packageName"] != pkg || len(p.Listings) == 0 || len(options) != len(p.PurchaseOptions) {
		return nil, "", fmt.Errorf("incomplete product identity, listings or purchase options — verify in Play Console")
	}
	for _, listing := range p.Listings {
		if listing.LanguageCode == "" || listing.Title == "" {
			return nil, "", fmt.Errorf("incomplete listing — check rollout play product get")
		}
	}
	if len(options) > 0 {
		if err := checkBlockedOperation("delete_purchase_option", loadSafetyConfig()); err != nil {
			return nil, "", err
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Permanently delete one-time product %s\nThis deletion is irreversible. The product ID cannot be reused. New purchases will stop. This does not refund orders or cancel pre-orders.\n", i.path(pkg))
	b.WriteString("Check Play Console for campaigns and price experiments using this product. Pause external edits until deletion completes.\n")
	fmt.Fprintf(&b, "Listings and settings to remove: %s\nPurchase options to remove (%d):", deletionSettings(fields, "packageName", "productId", "purchaseOptions"), len(options))
	seen := map[string]bool{}
	blocked := false
	for n, o := range p.PurchaseOptions {
		id := o.PurchaseOptionID
		if !optionOrOfferID.MatchString(id) || seen[id] {
			return nil, "", fmt.Errorf("invalid or duplicate purchase option %q — check Play Console", id)
		}
		seen[id] = true
		opt, _ := options[n].(map[string]any)
		if (opt["buyOption"] == nil) == (opt["rentOption"] == nil) {
			return nil, "", fmt.Errorf("ambiguous purchase option %s — check Play Console", id)
		}
		kind, _, err := optionKindAndLegacy(opt)
		if err != nil {
			return nil, "", fmt.Errorf("purchase option %s: %w", id, err)
		}
		switch o.State {
		case "ACTIVE", "INACTIVE", "INACTIVE_PUBLISHED", "DRAFT":
		default:
			return nil, "", fmt.Errorf("unknown state %q for purchase option %s — check Play Console", o.State, id)
		}
		fmt.Fprintf(&b, "\n%s: %s %s %s", id, kind, o.State, deletionSettings(opt, "purchaseOptionId", "state", "regionalPricingAndAvailabilityConfigs", "newRegionsConfig"))
		if err := appendOptionPrices(&b, opt); err != nil {
			return nil, "", fmt.Errorf("purchase option %s: %w", id, err)
		}
		target := ProductOffersArgs{PackageName: pkg, ProductID: i.ProductID, PurchaseOptionID: id, IncludeRaw: true}
		list, err := c.readOfferPages(ctx, productOfferPageArgs{ProductOffersArgs: target, inventory: true}, false)
		if err != nil {
			return nil, "", fmt.Errorf("inspect offers under %s: %w", id, err)
		}
		if list.Truncated {
			return nil, "", fmt.Errorf("incomplete offer inventory for %s — check all pages in Play Console", id)
		}
		fmt.Fprintf(&b, "\nDependent offers (%d):", len(list.Offers))
		for _, offer := range list.Offers {
			blocked = true
			fmt.Fprintf(&b, "\n%s/%s: %s %s\n", id, offer.OfferID, offer.Kind, offer.State)
			// Keep large regional offers readable. Unknown or incomplete terms
			// still block deletion and must remain inspectable.
			regions, err := productOfferPrices(offer, opt, "delete")
			if err != nil || offer.Kind == "unknown" {
				b.Write(offer.Raw)
				continue
			}
			appendGroupedOfferTerms(&b, offer, regions)
		}
	}
	// The parent endpoint has no documented way to select or acknowledge
	// cascading offer deletion. Both reads must prove that every list is empty.
	if blocked {
		return nil, "", fmt.Errorf("dependent offers block product deletion. No cascade is supported. Review each offer separately in Play Console or use rollout play product offer delete for drafts. Never cancel pending pre-orders as part of deletion.\n%s", b.String())
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return nil, "", fmt.Errorf("encode product snapshot: %w", err)
	}
	return data, b.String(), nil
}

func runDeleteProduct(ctx context.Context, c *Client, args DeleteProductArgs) (WriteResult, error) {
	const tool = "delete_product"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	i := deleteProductIntent{ProductID: args.ProductID}
	data, summary, err := i.snapshot(ctx, c, pkg)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.path(pkg), err))
	}
	i.Digest = sha256.Sum256(data)
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchDeleteProduct, Summary: summary, RequiresDouble: true, Payload: i})
}

func (c *Client) applyDeleteProduct(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i deleteProductIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged product deletion: %w", err)
	}
	if p.Tool != "delete_product" || !p.DoubleConfirmed {
		return nil, fmt.Errorf("deletion requires two confirmations — run a fresh preview")
	}
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.path(p.PackageName)
	data, _, err := i.snapshot(ctx, c, p.PackageName)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	if sha256.Sum256(data) != i.Digest {
		return nil, fmt.Errorf("product or purchase options changed for %s — run a fresh preview", path)
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	_, err = c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+path, http.MethodDelete, nil, nil, fetchOptions{
		client: &client, accept: "application/json", policy: retryNever, expectEmptyDelete: true,
	})
	if err != nil {
		return nil, fmt.Errorf("delete %s — verify the outcome and permissions in Play Console and check for ongoing campaigns or experiments before retrying: %w", path, err)
	}
	return &applyOutcome{Detail: "Submitted deletion of " + path + " directly to Play. Changes can take a few hours to propagate."}, nil
}

func init() {
	var args DeleteProductArgs
	cmd := &cobra.Command{
		Use: "delete", Short: "Permanently delete a one-time product and its purchase options (two confirmations)",
		Args: cobra.NoArgs, Annotations: mcpTool("delete_product"),
		RunE: func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runDeleteProduct) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "one-time product ID")
	addConfirmFlag(cmd, &args.Confirm)
	productCmd.AddCommand(cmd)
}
