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

type SetBasePlanPricesArgs struct {
	PackageName    string   `json:"package_name,omitempty" jsonschema:"the Android package name; omit to use the configured default app"`
	ProductID      string   `json:"product_id,omitempty" jsonschema:"required for preview: subscription product ID"`
	BasePlanID     string   `json:"base_plan_id,omitempty" jsonschema:"required for preview: existing base plan ID"`
	Prices         []string `json:"prices,omitempty" jsonschema:"required for preview: one REGION:CURRENCY:AMOUNT per existing region to change, e.g. IN:INR:199 or US:USD:4.99"`
	RegionsVersion string   `json:"regions_version,omitempty" jsonschema:"Play regions version for older catalogs (YYYY/MM); defaults to the current version from Play"`
	Confirm        string   `json:"confirm,omitempty" jsonschema:"confirm token from a previous preview; omit to preview"`
}

type planPriceIntent struct {
	ProductID, BasePlanID string
	RegionsVersion        string
	Prepaid               bool
	Prices                []regionPriceChange
}

func runSetBasePlanPrices(ctx context.Context, c *Client, args SetBasePlanPricesArgs) (WriteResult, error) {
	const tool = "set_base_plan_prices"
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
	plan, err := validateResourceID("base_plan_id", args.BasePlanID, "pass --base-plan")
	if err != nil {
		return WriteResult{}, err
	}
	prices, err := parseRegionalPrices(args.Prices)
	if err != nil {
		return WriteResult{}, err
	}
	intent := planPriceIntent{ProductID: product, BasePlanID: plan, Prices: prices, RegionsVersion: args.RegionsVersion}
	if intent.RegionsVersion != "" && !regionsVersionPattern.MatchString(intent.RegionsVersion) {
		return WriteResult{}, fmt.Errorf("invalid regions version %q — use YYYY/MM", intent.RegionsVersion)
	}
	if _, err := intent.merge(ctx, c, pkg, false); err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	var summary strings.Builder
	fmt.Fprintf(&summary, "Change prices for %s subscription %s, base plan %s:", pkg, product, plan)
	if err := appendPriceChanges(&summary, intent.Prices); err != nil {
		return WriteResult{}, err
	}
	if intent.RegionsVersion == "" {
		intent.RegionsVersion, err = c.currentRegionsVersion(ctx, pkg)
		if err != nil {
			return WriteResult{}, toolError(tool, err)
		}
	}
	fmt.Fprintf(&summary, "\n  Play regions version %s.", intent.RegionsVersion)
	if intent.Prepaid {
		summary.WriteString("\n  Applies to new purchases, including prepaid top-ups by existing subscribers. No legacy price migration.")
	} else {
		summary.WriteString("\n  Applies to new purchases. Existing renewals keep their legacy prices. No migration.")
	}
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchPlanPrices, Summary: summary.String(), Payload: intent})
}

// Play returns its current regions version with a price quote. Only use
// the version, never the converted amounts, and pin it in the preview.
func (c *Client) currentRegionsVersion(ctx context.Context, pkg string) (string, error) {
	var quote struct {
		RegionVersion struct {
			Version string `json:"version"`
		} `json:"regionVersion"`
	}
	body := map[string]regionalMoney{"price": {Currency: "USD", Units: 1}}
	data, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/applications/"+pkg+"/pricing:convertRegionPrices", http.MethodPost, nil, body, fetchOptions{client: c.http, policy: retryNever, accept: "application/json", requireOK: true})
	if err != nil {
		return "", fmt.Errorf("look up Play regions version: %w", err)
	}
	if err := json.Unmarshal(data, &quote); err != nil {
		return "", fmt.Errorf("decode Play regions version: %w", err)
	}
	if !regionsVersionPattern.MatchString(quote.RegionVersion.Version) {
		return "", fmt.Errorf("no usable regions version returned by Play — check Play Console and try a fresh preview")
	}
	return quote.RegionVersion.Version, nil
}

func (i planPriceIntent) path(pkg string) string {
	return "applications/" + pkg + "/subscriptions/" + i.ProductID
}

// The mask replaces the entire basePlans array. Fetch it again at confirmation
// and preserve fields the read-only subscription view does not expose.
type planPricePatch struct {
	PackageName string                       `json:"packageName"`
	ProductID   string                       `json:"productId"`
	BasePlans   []map[string]json.RawMessage `json:"basePlans"`
}

func (i *planPriceIntent) merge(ctx context.Context, c *Client, pkg string, confirm bool) (*planPricePatch, error) {
	var sub planPricePatch
	if err := c.do(ctx, http.MethodGet, i.path(pkg), nil, nil, &sub); err != nil {
		return nil, err
	}
	sub.PackageName, sub.ProductID = pkg, i.ProductID
	for _, plan := range sub.BasePlans {
		var id string
		if err := json.Unmarshal(plan["basePlanId"], &id); err != nil {
			return nil, fmt.Errorf("read base plan ID: %w", err)
		}
		if id != i.BasePlanID {
			continue
		}
		_, prepaid := plan["prepaidBasePlanType"]
		if confirm && prepaid != i.Prepaid {
			return nil, fmt.Errorf("base plan type changed — run a fresh preview")
		}
		i.Prepaid = prepaid
		if err := mergeRegionalPrices(plan, "regionalConfigs", "base plan "+id, i.Prices, confirm); err != nil {
			return nil, err
		}
		return &sub, nil
	}
	return nil, fmt.Errorf("unknown base plan %q on %s — check rollout play subscriptions", i.BasePlanID, i.ProductID)
}

func (c *Client) applyPlanPrices(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var intent planPriceIntent
	if err := json.Unmarshal(p.Payload, &intent); err != nil {
		return nil, fmt.Errorf("decode staged prices: %w", err)
	}
	if !regionsVersionPattern.MatchString(intent.RegionsVersion) {
		return nil, fmt.Errorf("staged prices lack a valid regions version — run a fresh preview")
	}
	// Every PATCH replaces all plans. Serialize the entire read/modify/write
	// across CLI and MCP processes sharing this state directory.
	lock, err := acquirePriceLock(ctx, "subscription", p.PackageName, intent.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	sub, err := intent.merge(ctx, c, p.PackageName, true)
	if err != nil {
		return nil, err
	}
	query := url.Values{"updateMask": {"basePlans"}, "regionsVersion.version": {intent.RegionsVersion}}
	var result json.RawMessage
	if err := c.doWrite(ctx, http.MethodPatch, intent.path(p.PackageName), query, sub, &result); err != nil {
		return nil, fmt.Errorf("update subscription %s base plan %s: %w", intent.ProductID, intent.BasePlanID, err)
	}
	return &applyOutcome{Detail: p.Summary, Results: []json.RawMessage{result}}, nil
}

func init() {
	var args SetBasePlanPricesArgs
	cmd := &cobra.Command{
		Use:         "set-prices",
		Short:       "Change regional prices for new purchases and prepaid top-ups (preview first)",
		Annotations: mcpTool("set_base_plan_prices"),
		Args:        cobra.NoArgs,
		RunE:        func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runSetBasePlanPrices) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "subscription product ID (required)")
	cmd.Flags().StringVar(&args.BasePlanID, "base-plan", "", "base plan ID (required)")
	cmd.Flags().StringArrayVar(&args.Prices, "price", nil, "REGION:CURRENCY:AMOUNT, e.g. IN:INR:199 (repeat for more regions)")
	cmd.Flags().StringVar(&args.RegionsVersion, "regions-version", "", "Play regions version YYYY/MM for older catalogs (default: current version from Play)")
	addConfirmFlag(cmd, &args.Confirm)
	basePlanCmd.AddCommand(cmd)
}
