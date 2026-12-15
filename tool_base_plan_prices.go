package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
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

// Play Money stores whole units as an int64 string and fractions as billionths.
// Keep both exact through parsing, preview, token persistence and PATCH.
type planMoney struct {
	Currency string `json:"currencyCode"`
	Units    int64  `json:"units,string"`
	Nanos    int32  `json:"nanos"`
}

func (m planMoney) String() string {
	amount := fmt.Sprintf("%s %d", m.Currency, m.Units)
	if m.Nanos == 0 {
		return amount
	}
	return amount + strings.TrimRight(fmt.Sprintf(".%09d", m.Nanos), "0")
}

type regionPriceChange struct {
	Region        string
	Before, After planMoney
}

type planPriceIntent struct {
	ProductID, BasePlanID string
	RegionsVersion        string
	Prepaid               bool
	Prices                []regionPriceChange
}

var planPricePattern = regexp.MustCompile(`^([A-Z]{2}):([A-Z]{3}):([0-9]+)(?:\.([0-9]{1,9}))?$`)

func parsePlanPrices(entries []string) ([]regionPriceChange, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("pass at least one --price REGION:CURRENCY:AMOUNT, e.g. IN:INR:199")
	}
	var changes []regionPriceChange
	seen := map[string]bool{}
	for _, entry := range entries {
		parts := planPricePattern.FindStringSubmatch(entry)
		if parts == nil {
			return nil, fmt.Errorf("invalid price %q — use REGION:CURRENCY:AMOUNT with up to 9 decimal places, e.g. US:USD:4.99", entry)
		}
		region := parts[1]
		if seen[region] {
			return nil, fmt.Errorf("duplicate region %s — specify each price once", region)
		}
		seen[region] = true
		units, err := strconv.ParseInt(parts[3], 10, 64)
		nanos, _ := strconv.Atoi((parts[4] + "000000000")[:9])
		if err != nil || units == 0 && nanos == 0 {
			return nil, fmt.Errorf("invalid amount in %q — use a positive price within Play's Money range", entry)
		}
		changes = append(changes, regionPriceChange{Region: region, After: planMoney{parts[2], units, int32(nanos)}})
	}
	return changes, nil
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
	prices, err := parsePlanPrices(args.Prices)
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
	changed := false
	for _, price := range intent.Prices {
		if price.Before != price.After {
			fmt.Fprintf(&summary, "\n  %s: %s → %s", price.Region, price.Before, price.After)
			changed = true
		}
	}
	if !changed {
		return WriteResult{}, fmt.Errorf("all requested prices already match — nothing to change")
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

var regionsVersionPattern = regexp.MustCompile(`^[0-9]{4}/(0[1-9]|1[0-2])$`)

// Play returns its current regions version with a price quote. Only use
// the version, never the converted amounts, and pin it in the preview.
func (c *Client) currentRegionsVersion(ctx context.Context, pkg string) (string, error) {
	var quote struct {
		RegionVersion struct {
			Version string `json:"version"`
		} `json:"regionVersion"`
	}
	body := map[string]planMoney{"price": {Currency: "USD", Units: 1}}
	if err := c.do(ctx, http.MethodPost, "applications/"+pkg+"/pricing:convertRegionPrices", nil, body, &quote); err != nil {
		return "", fmt.Errorf("look up Play regions version (or pass --regions-version YYYY/MM): %w", err)
	}
	if !regionsVersionPattern.MatchString(quote.RegionVersion.Version) {
		return "", fmt.Errorf("no usable regions version returned by Play — pass --regions-version YYYY/MM")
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
		var configs []map[string]json.RawMessage
		if raw := plan["regionalConfigs"]; raw != nil {
			if err := json.Unmarshal(raw, &configs); err != nil {
				return nil, fmt.Errorf("read regional configs: %w", err)
			}
		}
		byRegion := make(map[string]map[string]json.RawMessage, len(configs))
		for _, config := range configs {
			var region string
			if err := json.Unmarshal(config["regionCode"], &region); err != nil {
				return nil, fmt.Errorf("read region code: %w", err)
			}
			byRegion[region] = config
		}
		for n, change := range i.Prices {
			config := byRegion[change.Region]
			if config == nil {
				return nil, fmt.Errorf("unknown region %s on base plan %s — check the region and preview again", change.Region, id)
			}
			var current planMoney
			if raw := config["price"]; raw != nil {
				if err := json.Unmarshal(raw, &current); err != nil {
					return nil, fmt.Errorf("read %s price: %w", change.Region, err)
				}
			}
			if confirm && current != change.Before {
				return nil, fmt.Errorf("%s price changed since preview — run a fresh preview before confirming", change.Region)
			}
			if current.Currency == "" {
				return nil, fmt.Errorf("%s has no local price to verify the currency — set it in Play Console first", change.Region)
			}
			if current.Currency != change.After.Currency {
				return nil, fmt.Errorf("%s currency mismatch — use %s instead of %s", change.Region, current.Currency, change.After.Currency)
			}
			if !confirm {
				i.Prices[n].Before = current
			} else if current != change.After {
				config["price"], _ = json.Marshal(change.After)
			}
		}
		if confirm {
			raw, err := json.Marshal(configs)
			if err != nil {
				return nil, fmt.Errorf("encode regional prices: %w", err)
			}
			plan["regionalConfigs"] = raw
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
	lock, err := subscriptionPriceLock(p.PackageName, intent.ProductID)
	if err != nil {
		return nil, err
	}
	if ok, err := lock.TryLockContext(ctx, 50*time.Millisecond); err != nil {
		return nil, fmt.Errorf("lock subscription prices: %w", err)
	} else if !ok {
		return nil, fmt.Errorf("subscription price update busy — preview again")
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

func subscriptionPriceLock(pkg, product string) (*flock.Flock, error) {
	dir, err := stateDir()
	if err != nil {
		return nil, fmt.Errorf("locate subscription price lock: %w", err)
	}
	key := sha256.Sum256([]byte(pkg + "\x00" + product))
	return flock.New(filepath.Join(dir, fmt.Sprintf("subscription-%x.lock", key))), nil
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
