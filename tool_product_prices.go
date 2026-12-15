package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

type SetProductPricesArgs struct {
	PackageName      string   `json:"package_name,omitempty" jsonschema:"the Android package name; omit to use the configured default app"`
	ProductID        string   `json:"product_id,omitempty" jsonschema:"required for preview: existing one-time product ID"`
	PurchaseOptionID string   `json:"purchase_option_id,omitempty" jsonschema:"required for preview: existing buy or rent purchase option ID"`
	Prices           []string `json:"prices,omitempty" jsonschema:"required for preview: one REGION:CURRENCY:AMOUNT per existing region, e.g. IN:INR:199 or US:USD:4.99"`
	Confirm          string   `json:"confirm,omitempty" jsonschema:"confirm token from a previous preview; omit to preview"`
}

type productPriceIntent struct {
	ProductID, PurchaseOptionID string
	Kind, RegionsVersion        string
	Prices                      []regionPriceChange
}

func runSetProductPrices(ctx context.Context, c *Client, args SetProductPricesArgs) (WriteResult, error) {
	const tool = "set_product_prices"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	product, err := validateResourceID("product_id", args.ProductID, "pass --id")
	if err != nil {
		return WriteResult{}, err
	}
	option, err := validateResourceID("purchase_option_id", args.PurchaseOptionID, "pass --purchase-option")
	if err != nil {
		return WriteResult{}, err
	}
	prices, err := parseRegionalPrices(args.Prices)
	if err != nil {
		return WriteResult{}, err
	}
	intent := productPriceIntent{ProductID: product, PurchaseOptionID: option, Prices: prices}
	if _, err := intent.merge(ctx, c, pkg, false); err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	var summary strings.Builder
	fmt.Fprintf(&summary, "Change prices for %s one-time product %s, purchase option %s (%s):", pkg, product, option, intent.Kind)
	if err := appendPriceChanges(&summary, intent.Prices); err != nil {
		return WriteResult{}, err
	}
	fmt.Fprintf(&summary, "\n  Play regions version %s.", intent.RegionsVersion)
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchProductPrices, Summary: summary.String(), Payload: intent})
}

// The field mask replaces all purchase options. Keep fields omitted by the
// normalized product view, and leave product-level settings outside the mask.
type productPricePatch struct {
	PackageName     string                       `json:"packageName"`
	ProductID       string                       `json:"productId"`
	PurchaseOptions []map[string]json.RawMessage `json:"purchaseOptions"`
}

func (i *productPriceIntent) merge(ctx context.Context, c *Client, pkg string, confirm bool) (*productPricePatch, error) {
	var product struct {
		productPricePatch
		RegionsVersion struct {
			Version string `json:"version"`
		} `json:"regionsVersion"`
	}
	// Play spells the collection differently on GET and PATCH.
	path := "applications/" + pkg + "/oneTimeProducts/" + url.PathEscape(i.ProductID)
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &product); err != nil {
		return nil, fmt.Errorf("read one-time product %s — check rollout play products: %w", i.ProductID, err)
	}
	product.PackageName, product.ProductID = pkg, i.ProductID
	version := product.RegionsVersion.Version
	if !regionsVersionPattern.MatchString(version) {
		return nil, fmt.Errorf("no usable regions version returned by Play for %s — check the product in Play Console and run a fresh preview", i.ProductID)
	}
	if confirm && version != i.RegionsVersion {
		return nil, fmt.Errorf("regions version changed — run a fresh preview")
	}
	i.RegionsVersion = version
	for _, option := range product.PurchaseOptions {
		var id string
		if err := json.Unmarshal(option["purchaseOptionId"], &id); err != nil {
			return nil, fmt.Errorf("read purchase option ID: %w", err)
		}
		if id != i.PurchaseOptionID {
			continue
		}
		buy, rent := option["buyOption"], option["rentOption"]
		isBuy, isRent := buy != nil && string(buy) != "null", rent != nil && string(rent) != "null"
		if isBuy == isRent {
			return nil, fmt.Errorf("cannot identify purchase option %s as buy or rent — check Play Console and run a fresh preview", id)
		}
		kind := "buy"
		if isRent {
			kind = "rent"
		}
		if confirm && kind != i.Kind {
			return nil, fmt.Errorf("purchase option kind changed — run a fresh preview")
		}
		i.Kind = kind
		if err := mergeRegionalPrices(option, "regionalPricingAndAvailabilityConfigs", "purchase option "+id, i.Prices, confirm); err != nil {
			return nil, err
		}
		return &product.productPricePatch, nil
	}
	return nil, fmt.Errorf("unknown purchase option %q on %s — check rollout play products and run a fresh preview", i.PurchaseOptionID, i.ProductID)
}

func (c *Client) applyProductPrices(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var intent productPriceIntent
	if err := json.Unmarshal(p.Payload, &intent); err != nil {
		return nil, fmt.Errorf("decode staged product prices: %w", err)
	}
	// Different options still replace the same array, so lock the entire product.
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, intent.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	product, err := intent.merge(ctx, c, p.PackageName, true)
	if err != nil {
		return nil, err
	}
	query := url.Values{"updateMask": {"purchaseOptions"}, "regionsVersion.version": {intent.RegionsVersion}}
	path := "applications/" + p.PackageName + "/onetimeproducts/" + url.PathEscape(intent.ProductID)
	var result json.RawMessage
	if err := c.doWrite(ctx, http.MethodPatch, path, query, product, &result); err != nil {
		return nil, fmt.Errorf("update one-time product %s purchase option %s: %w", intent.ProductID, intent.PurchaseOptionID, err)
	}
	return &applyOutcome{Detail: p.Summary, Results: []json.RawMessage{result}}, nil
}

func init() {
	var args SetProductPricesArgs
	cmd := &cobra.Command{
		Use:         "set-prices",
		Short:       "Change regional prices for one buy or rent purchase option (preview first)",
		Annotations: mcpTool("set_product_prices"),
		Args:        cobra.NoArgs,
		RunE:        func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runSetProductPrices) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "one-time product ID (required)")
	cmd.Flags().StringVar(&args.PurchaseOptionID, "purchase-option", "", "buy or rent purchase option ID (required)")
	cmd.Flags().StringArrayVar(&args.Prices, "price", nil, "REGION:CURRENCY:AMOUNT, e.g. IN:INR:199 (repeat for more regions)")
	addConfirmFlag(cmd, &args.Confirm)
	productCmd.AddCommand(cmd)
}
