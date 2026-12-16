package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type RegionalPriceMigration struct {
	RegionCode                    string `json:"regionCode" jsonschema:"uppercase two-letter Play region"`
	OldestAllowedPriceVersionTime string `json:"oldestAllowedPriceVersionTime" jsonschema:"RFC 3339 cutoff, only strictly older cohorts move"`
	PriceIncreaseType             string `json:"priceIncreaseType" jsonschema:"explicit PRICE_INCREASE_TYPE_OPT_IN or PRICE_INCREASE_TYPE_OPT_OUT"`
}

type MigrateBasePlanPricesArgs struct {
	PackageName             string                   `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID               string                   `json:"product_id,omitempty" jsonschema:"subscription product ID for preview"`
	BasePlanID              string                   `json:"base_plan_id,omitempty" jsonschema:"auto-renewing base plan ID for preview"`
	RegionalPriceMigrations []RegionalPriceMigration `json:"regionalPriceMigrations,omitempty" jsonschema:"required for preview, one entry per selected region"`
	Confirm                 string                   `json:"confirm,omitempty" jsonschema:"confirm twice with successive single-use tokens"`
}

type migrationBody struct {
	Regions        []RegionalPriceMigration `json:"regionalPriceMigrations"`
	RegionsVersion struct {
		Version string `json:"version"`
	} `json:"regionsVersion"`
}

type migrationIntent struct {
	ProductID, BasePlanID string
	Request               migrationBody
	State, Period         string
	Targets               map[string]regionalMoney
}

func (i migrationIntent) path(pkg string) string {
	return fmt.Sprintf("applications/%s/subscriptions/%s/basePlans/%s:migratePrices", pkg, i.ProductID, i.BasePlanID)
}

// time.Parse alone accepts comma fractions, single-digit hours, invalid
// zone offsets and more than nine fractional digits (silently truncated).
var migrationTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

func (i migrationIntent) validate(pkg string) error {
	if !playPackagePattern.MatchString(pkg) || !subscriptionProductID.MatchString(i.ProductID) || !subscriptionChildID.MatchString(i.BasePlanID) {
		return fmt.Errorf("invalid package_name, product_id or base_plan_id — check --package, --id and --base-plan")
	}
	if len(i.Request.Regions) == 0 {
		return fmt.Errorf("provide at least one regionalPriceMigrations entry with --from-file")
	}
	seen := map[string]bool{}
	for _, r := range i.Request.Regions {
		if !priceRegionPattern.MatchString(r.RegionCode) || seen[r.RegionCode] {
			return fmt.Errorf("invalid or duplicate regionCode %q — use each two-letter uppercase code once", r.RegionCode)
		}
		seen[r.RegionCode] = true
		cutoff := r.OldestAllowedPriceVersionTime
		t, err := time.Parse(time.RFC3339Nano, cutoff)
		if err != nil || !migrationTime.MatchString(cutoff) || t.UTC().Year() < 1 || t.UTC().Year() > 9999 {
			return fmt.Errorf("%s: supply oldestAllowedPriceVersionTime as an RFC 3339 timestamp with timezone", r.RegionCode)
		}
		if r.PriceIncreaseType != "PRICE_INCREASE_TYPE_OPT_IN" && r.PriceIncreaseType != "PRICE_INCREASE_TYPE_OPT_OUT" {
			return fmt.Errorf("%s: explicitly set priceIncreaseType to PRICE_INCREASE_TYPE_OPT_IN or PRICE_INCREASE_TYPE_OPT_OUT", r.RegionCode)
		}
	}
	return nil
}

// Select current prices for existing subscribers even if the region is
// closed to new purchases. Other prices and sibling plans are irrelevant.
func (i *migrationIntent) read(ctx context.Context, c *Client, pkg string) error {
	if err := i.validate(pkg); err != nil {
		return err
	}
	sub, err := c.getSubscription(ctx, pkg, i.ProductID)
	if err != nil {
		return fmt.Errorf("check subscription and Play permissions: %w", err)
	}
	if sub.PackageName != pkg || sub.ProductID != i.ProductID || sub.Archived {
		return fmt.Errorf("expected a matching unarchived subscription — check Play Console")
	}
	var raw struct {
		Plans []struct {
			apiBasePlan
			Regions []struct {
				Code  string        `json:"regionCode"`
				Price regionalMoney `json:"price"`
			} `json:"regionalConfigs"`
		} `json:"basePlans"`
	}
	if err := json.Unmarshal(sub.Raw, &raw); err != nil {
		return fmt.Errorf("decode plan prices: %w", err)
	}
	prices := map[string]regionalMoney{}
	found := false
	for _, p := range raw.Plans {
		if p.BasePlanID != i.BasePlanID {
			continue
		}
		if found || p.AutoRenewing == nil || p.Prepaid != nil || p.Installments != nil || p.AutoRenewing.BillingPeriodDuration == "" || (p.State != "ACTIVE" && p.State != "INACTIVE") {
			return fmt.Errorf("expected one published auto-renewing base plan — check rollout play subscription get")
		}
		found = true
		i.State, i.Period = p.State, p.AutoRenewing.BillingPeriodDuration
		for _, r := range p.Regions {
			if _, ok := prices[r.Code]; ok {
				return fmt.Errorf("duplicate region %q — check Play Console", r.Code)
			}
			prices[r.Code] = r.Price
		}
	}
	if !found {
		return fmt.Errorf("base plan not found — check rollout play subscription get")
	}
	i.Targets = map[string]regionalMoney{}
	for _, r := range i.Request.Regions {
		price := prices[r.RegionCode]
		if !validQuoteMoney(&price, "", false) {
			return fmt.Errorf("missing or invalid current price for %s — check rollout play subscription get", r.RegionCode)
		}
		i.Targets[r.RegionCode] = price
	}
	i.Request.RegionsVersion.Version, err = c.currentRegionsVersion(ctx, pkg)
	return err
}

func (i migrationIntent) summary(pkg string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Migrate legacy subscribers on %s (%s auto-renewing %s, regions version %s). Only cohorts strictly before each cutoff move to the current price.", i.path(pkg), i.State, i.Period, i.Request.RegionsVersion.Version)
	for _, r := range i.Request.Regions {
		fmt.Fprintf(&b, "\n%s: %s, cutoff %s, %s", r.RegionCode, i.Targets[r.RegionCode].String(), r.OldestAllowedPriceVersionTime, r.PriceIncreaseType)
	}
	b.WriteString("\nBefore confirming, check whether a migration is already in progress. Rollout cannot detect overlap. For subscribers in both migrations, Play cancels the pending price change and starts a new notice period for the replacement.")
	b.WriteString("\nPlay notifies affected subscribers. Decreases apply at the next billing date. Increases apply after the notice period. Subscriber counts and prior prices are unknown.\nOpt-in increases require acceptance to avoid cancellation. Opt-out increases require an in-app notice. The first opt-out increase for this app must be initiated in Play Console. Play can fall back to opt-in if regional, frequency or amount limits are not met. Pause external edits until submission.")
	return b.String()
}

func runMigrateBasePlanPrices(ctx context.Context, c *Client, args MigrateBasePlanPricesArgs) (WriteResult, error) {
	const tool = "migrate_base_plan_prices"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	i := migrationIntent{ProductID: args.ProductID, BasePlanID: args.BasePlanID}
	i.Request.Regions = args.RegionalPriceMigrations
	if err := i.read(ctx, c, pkg); err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.path(pkg), err))
	}
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchMigratePlanPrices, Summary: i.summary(pkg), RequiresDouble: true, Payload: i})
}

func (c *Client) applyMigratePlanPrices(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i migrationIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged migration: %w", err)
	}
	if p.Tool != "migrate_base_plan_prices" || !p.DoubleConfirmed {
		return nil, fmt.Errorf("migration requires two confirmations — run a fresh preview")
	}
	lock, err := acquirePriceLock(ctx, "subscription", p.PackageName, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.path(p.PackageName)
	latest := i
	if err := latest.read(ctx, c, p.PackageName); err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	if !reflect.DeepEqual(latest, i) {
		return nil, fmt.Errorf("plan, price or regions version changed for %s — run a fresh preview", path)
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	_, err = c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+path, http.MethodPost, nil, i.Request, fetchOptions{client: &client, accept: "application/json", policy: retryNever, expectEmptyMigration: true})
	if err != nil {
		return nil, fmt.Errorf("submit %s — verify the outcome, permissions and eligibility in Play Console before retrying: %w", path, err)
	}
	return &applyOutcome{Detail: "Play accepted " + path + ". Changes can take a few hours to propagate. Notification and billing completion are not confirmed."}, nil
}

// Enforce exact key spelling and reject duplicate consent or cutoff fields.
// encoding/json's default struct decoder accepts both.
func readMigrations(file string) ([]RegionalPriceMigration, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read --from-file migrations JSON: %w", err)
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("expected a JSON array of regional price migrations: %w", err)
	}
	out := make([]RegionalPriceMigration, len(rows))
	for n, row := range rows {
		d := json.NewDecoder(bytes.NewReader(row))
		if t, _ := d.Token(); t != json.Delim('{') {
			return nil, fmt.Errorf("migration %d must be an object", n+1)
		}
		fields := map[string]*string{"regionCode": &out[n].RegionCode, "oldestAllowedPriceVersionTime": &out[n].OldestAllowedPriceVersionTime, "priceIncreaseType": &out[n].PriceIncreaseType}
		for d.More() {
			key, _ := d.Token()
			dest := fields[key.(string)]
			if dest == nil {
				return nil, fmt.Errorf("migration %d: unexpected or duplicate field %q", n+1, key)
			}
			if err := d.Decode(dest); err != nil {
				return nil, fmt.Errorf("migration %d field %s: %w", n+1, key, err)
			}
			delete(fields, key.(string))
		}
	}
	return out, nil
}

func init() { basePlanCmd.AddCommand(newMigrationCmd()) }

func newMigrationCmd() *cobra.Command {
	var args MigrateBasePlanPricesArgs
	var file string
	cmd := &cobra.Command{
		Use: "migrate-prices", Short: "Move legacy subscribers to current regional prices (two confirmations)",
		Args: cobra.NoArgs, Annotations: mcpTool("migrate_base_plan_prices"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			a := args
			if a.Confirm == "" {
				if file == "" {
					return fmt.Errorf("pass --from-file migrations.json with a JSON array")
				}
				rows, err := readMigrations(file)
				if err != nil {
					return err
				}
				a.RegionalPriceMigrations = rows
			}
			return runPlayWrite(cmd, a, runMigrateBasePlanPrices)
		},
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "subscription product ID")
	cmd.Flags().StringVar(&args.BasePlanID, "base-plan", "", "auto-renewing plan ID")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON array of regional price migrations")
	addConfirmFlag(cmd, &args.Confirm)
	return cmd
}
