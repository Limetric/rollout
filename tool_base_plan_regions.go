package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// Money uses string units in both Play JSON and the MCP input schema.
type regionMoneyInput struct {
	Currency string `json:"currencyCode"`
	Units    string `json:"units,omitempty"`
	Nanos    int32  `json:"nanos,omitempty"`
}

func (m *regionMoneyInput) money(currency string) (*regionalMoney, error) {
	if m == nil {
		return nil, nil
	}
	units := m.Units
	if units == "" {
		units = "0"
	}
	n, err := strconv.ParseInt(units, 10, 64)
	price := &regionalMoney{Currency: m.Currency, Units: n, Nanos: m.Nanos}
	if err != nil || strconv.FormatInt(n, 10) != units || !validQuoteMoney(price, currency, false) {
		if currency == "" {
			currency = "local currency"
		}
		return nil, fmt.Errorf("supply a positive price in %s with string units and nanos from 0 to 999999999", currency)
	}
	return price, nil
}

type planRegionChange struct {
	Code      string            `json:"regionCode"`
	Available *bool             `json:"newSubscriberAvailability,omitempty"`
	Price     *regionMoneyInput `json:"price,omitempty"`
}
type planDefaultChange struct {
	Available *bool             `json:"newSubscriberAvailability,omitempty"`
	USD       *regionMoneyInput `json:"usdPrice,omitempty"`
	EUR       *regionMoneyInput `json:"eurPrice,omitempty"`
}
type planRegionChanges struct {
	Regions  []planRegionChange `json:"regionalConfigs,omitempty"`
	Defaults *planDefaultChange `json:"otherRegionsConfig,omitempty"`
}

type SetBasePlanRegionsArgs struct {
	PackageName    string             `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID      string             `json:"product_id,omitempty" jsonschema:"subscription product ID for preview"`
	BasePlanID     string             `json:"base_plan_id,omitempty" jsonschema:"existing base plan ID for preview"`
	RegionsVersion string             `json:"regions_version,omitempty" jsonschema:"optional YYYY/MM override for older catalogues"`
	Changes        *planRegionChanges `json:"changes,omitempty" jsonschema:"Play regionalConfigs and/or otherRegionsConfig, omitted fields are preserved"`
	Confirm        string             `json:"confirm,omitempty" jsonschema:"single-use token from preview"`
}

// The ordinary JSON decoder silently accepts duplicate keys, case variants
// and nulls. None can reliably express an intentional availability change.
func (c *planRegionChanges) UnmarshalJSON(data []byte) error {
	type plain planRegionChanges
	return decodeRegionChanges(data, (*plain)(c))
}

func decodeRegionChanges(data []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return fmt.Errorf("decode regional changes: %w", err)
	}
	d = json.NewDecoder(bytes.NewReader(data))
	return checkRegionJSON(d)
}

func checkRegionJSON(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case nil:
		return fmt.Errorf("null cannot clear regional terms — omit the field to preserve it")
	case json.Delim('{'), json.Delim('['):
		seen := map[string]bool{}
		for d.More() {
			if token == json.Delim('{') {
				key, err := d.Token()
				if err != nil {
					return err
				}
				name, _ := key.(string)
				switch name {
				case "regionalPricingAndAvailabilityConfigs", "newRegionsConfig", "availability", "regionalConfigs", "otherRegionsConfig", "regionCode", "newSubscriberAvailability", "price", "currencyCode", "units", "nanos", "usdPrice", "eurPrice":
				default:
					return fmt.Errorf("unexpected field %q — use exact Play field names", name)
				}
				if seen[name] {
					return fmt.Errorf("duplicate field %q — specify it once", name)
				}
				seen[name] = true
			}
			if err := checkRegionJSON(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
	case "":
		return fmt.Errorf("empty regional value — omit the field or supply a value")
	}
	return err
}

type planRegionsIntent struct {
	ProductID, BasePlanID, Override string
	Changes                         planRegionChanges
	Before                          planRegionSnapshot
	Version                         string
}

type planRegionSnapshot struct {
	State, Kind, Period string
	Terms               map[string]planRegionTerms
}

type planRegionTerms struct {
	Exists    bool
	Available bool           `json:"newSubscriberAvailability"`
	Price     *regionalMoney `json:"price,omitempty"`
	USD       *regionalMoney `json:"usdPrice,omitempty"`
	EUR       *regionalMoney `json:"eurPrice,omitempty"`
}

const futureRegions = "future regions"

func (t planRegionTerms) String() string {
	if !t.Exists {
		return "not configured"
	}
	price := "unpriced"
	if t.Price != nil {
		price = t.Price.String()
	}
	if t.USD != nil && t.EUR != nil {
		price = t.USD.String() + " / " + t.EUR.String()
	}
	return fmt.Sprintf("%s, new subscribers: %t", price, t.Available)
}

func (i planRegionsIntent) validate(pkg string) error {
	if !playPackagePattern.MatchString(pkg) || !subscriptionProductID.MatchString(i.ProductID) || !subscriptionChildID.MatchString(i.BasePlanID) {
		return fmt.Errorf("check package_name, product_id and base_plan_id against rollout play subscriptions")
	}
	if i.Override != "" && !regionsVersionPattern.MatchString(i.Override) {
		return fmt.Errorf("use YYYY/MM for regions_version")
	}
	return i.Changes.validate()
}

func (c planRegionChanges) validate() error {
	if (len(c.Regions) == 0 && c.Defaults == nil) || (c.Regions != nil && len(c.Regions) == 0) {
		return fmt.Errorf("provide nonempty regionalConfigs or otherRegionsConfig — omit unchanged collections")
	}
	seen := map[string]bool{}
	prices := false
	for _, r := range c.Regions {
		if !priceRegionPattern.MatchString(r.Code) || seen[r.Code] || (r.Available == nil && r.Price == nil) {
			return fmt.Errorf("use a unique uppercase regionCode and include availability or price for %q", r.Code)
		}
		seen[r.Code] = true
		if _, err := r.Price.money(""); err != nil {
			return fmt.Errorf("%s: %w", r.Code, err)
		}
		prices = prices || r.Price != nil
	}
	if d := c.Defaults; d != nil {
		if d.Available == nil && d.USD == nil && d.EUR == nil {
			return fmt.Errorf("otherRegionsConfig requires availability or prices")
		}
		if _, err := d.USD.money("USD"); err != nil {
			return err
		}
		if _, err := d.EUR.money("EUR"); err != nil {
			return err
		}
		prices = prices || d.USD != nil || d.EUR != nil
	}
	if prices {
		return checkBlockedOperation("set_base_plan_prices", loadSafetyConfig())
	}
	return nil
}

// Keep raw maps for the replacement PATCH. Only the selected terms and
// plan identity participate in the comparison across confirmations.
type planRegionDocument struct {
	patch  planPricePatch
	plan   map[string]json.RawMessage
	rows   []map[string]json.RawMessage
	byCode map[string]map[string]json.RawMessage
}

func (i planRegionsIntent) document(pkg string, raw []byte) (*planRegionDocument, planRegionSnapshot, error) {
	var snap planRegionSnapshot
	doc := &planRegionDocument{byCode: map[string]map[string]json.RawMessage{}}
	sub := normalizeSubscription(raw)
	if sub.PackageName != pkg || sub.ProductID != i.ProductID || sub.Archived || json.Unmarshal(raw, &doc.patch) != nil {
		return nil, snap, fmt.Errorf("expected matching unarchived subscription — verify in Play Console")
	}
	seen := map[string]bool{}
	for n, p := range sub.BasePlans {
		if !subscriptionChildID.MatchString(p.BasePlanID) || seen[p.BasePlanID] {
			return nil, snap, fmt.Errorf("missing or duplicate plan ID — check Play Console")
		}
		seen[p.BasePlanID] = true
		if p.BasePlanID != i.BasePlanID {
			continue
		}
		doc.plan = doc.patch.BasePlans[n]
		types := 0
		for _, key := range []string{"autoRenewingBasePlanType", "prepaidBasePlanType", "installmentsBasePlanType"} {
			if doc.plan[key] != nil {
				types++
			}
		}
		if types != 1 || p.BillingPeriod == "" || (p.State != "ACTIVE" && p.State != "INACTIVE" && p.State != "DRAFT") {
			return nil, snap, fmt.Errorf("incomplete or unknown base plan — verify its type and state in Play Console")
		}
		snap = planRegionSnapshot{State: p.State, Kind: p.Kind, Period: p.BillingPeriod, Terms: map[string]planRegionTerms{}}
	}
	if doc.plan == nil {
		return nil, snap, fmt.Errorf("base plan not found — check rollout play subscription get")
	}
	if data := doc.plan["regionalConfigs"]; data != nil {
		if err := json.Unmarshal(data, &doc.rows); err != nil || doc.rows == nil {
			return nil, snap, fmt.Errorf("invalid regionalConfigs — check Play Console")
		}
	}
	for _, row := range doc.rows {
		var code string
		if json.Unmarshal(row["regionCode"], &code) != nil || !priceRegionPattern.MatchString(code) || doc.byCode[code] != nil {
			return nil, snap, fmt.Errorf("invalid or duplicate region %q — check Play Console", code)
		}
		doc.byCode[code] = row
	}
	if data := doc.plan["otherRegionsConfig"]; data != nil {
		var row map[string]json.RawMessage
		if json.Unmarshal(data, &row) != nil || row == nil {
			return nil, snap, fmt.Errorf("invalid future regions — check Play Console")
		}
		doc.byCode[futureRegions] = row
	}
	for _, code := range i.codes() {
		var t planRegionTerms
		if row := doc.byCode[code]; row != nil {
			if err := json.Unmarshal(jsonRow(row), &t); err != nil {
				return nil, snap, fmt.Errorf("read %s: %w", code, err)
			}
			t.Exists = true
			if string(row["newSubscriberAvailability"]) == "null" || string(row["price"]) == "null" ||
				(code == futureRegions && (t.USD == nil || t.EUR == nil)) || (code != futureRegions && t.Available && t.Price == nil) {
				return nil, snap, fmt.Errorf("incomplete terms for %s — check Play Console", code)
			}
			if !validQuoteMoney(t.Price, "", false) || !validQuoteMoney(t.USD, "USD", false) || !validQuoteMoney(t.EUR, "EUR", false) {
				return nil, snap, fmt.Errorf("invalid current price for %s — check Play Console", code)
			}
		}
		snap.Terms[code] = t
	}
	return doc, snap, nil
}

func (i planRegionsIntent) codes() []string {
	var codes []string
	for _, r := range i.Changes.Regions {
		codes = append(codes, r.Code)
	}
	if i.Changes.Defaults != nil {
		codes = append(codes, futureRegions)
	}
	return codes
}

func (i planRegionsIntent) path(pkg string) string {
	return "applications/" + pkg + "/subscriptions/" + i.ProductID
}

func (i *planRegionsIntent) merge(ctx context.Context, c *Client, pkg string, confirm bool) (*planPricePatch, planRegionSnapshot, error) {
	var after planRegionSnapshot
	if err := i.validate(pkg); err != nil {
		return nil, after, err
	}
	sub, err := c.getSubscription(ctx, pkg, i.ProductID)
	if err != nil {
		return nil, after, err
	}
	doc, before, err := i.document(pkg, sub.Raw)
	if err != nil {
		return nil, after, err
	}
	if confirm && !reflect.DeepEqual(i.Before, before) {
		return nil, after, fmt.Errorf("plan or requested regional terms changed — run a fresh preview")
	}
	i.Before = before
	currencies := map[string]string{}
	needQuote := false
	for _, r := range i.Changes.Regions {
		if before.Terms[r.Code].Price == nil {
			needQuote = true
		}
	}
	version := i.Override
	if needQuote {
		quote, err := runConvertRegionPrices(ctx, c, ConvertRegionPricesArgs{PackageName: pkg, Price: "USD:1"})
		if err != nil {
			return nil, after, err
		}
		for _, r := range quote.Regions {
			if r.Price != nil {
				currencies[r.Region] = r.Price.Currency
			}
		}
		if version == "" {
			version = quote.RegionsVersion
		}
	} else if version == "" {
		version, err = c.currentRegionsVersion(ctx, pkg)
		if err != nil {
			return nil, after, err
		}
	}
	if confirm && version != i.Version {
		return nil, after, fmt.Errorf("regions version changed — run a fresh preview")
	}
	i.Version = version
	for _, r := range i.Changes.Regions {
		t := before.Terms[r.Code]
		row := doc.byCode[r.Code]
		if !t.Exists {
			if r.Available == nil {
				return nil, after, fmt.Errorf("specify newSubscriberAvailability for new region %s", r.Code)
			}
			row = map[string]json.RawMessage{"regionCode": jsonRow(r.Code)}
			doc.rows = append(doc.rows, row)
		}
		currency := currencies[r.Code]
		if t.Price != nil {
			currency = t.Price.Currency
		}
		if currency == "" {
			return nil, after, fmt.Errorf("unknown market %s — verify supported regions with play_convert_region_prices", r.Code)
		}
		if r.Price != nil {
			price, err := r.Price.money(currency)
			if err != nil {
				return nil, after, fmt.Errorf("%s: %w", r.Code, err)
			}
			row["price"] = jsonRow(price)
			t.Price = price
		}
		if r.Available != nil {
			row["newSubscriberAvailability"] = jsonRow(*r.Available)
			t.Available = *r.Available
		}
		if t.Available && t.Price == nil {
			return nil, after, fmt.Errorf("supply a local %s price to enable %s", currency, r.Code)
		}
	}
	if len(i.Changes.Regions) > 0 {
		doc.plan["regionalConfigs"] = jsonRow(doc.rows)
	}
	if d := i.Changes.Defaults; d != nil {
		row := doc.byCode[futureRegions]
		if row == nil {
			if d.Available == nil {
				return nil, after, fmt.Errorf("specify newSubscriberAvailability when adding future regions")
			}
			row = map[string]json.RawMessage{}
		}
		if d.Available != nil {
			row["newSubscriberAvailability"] = jsonRow(*d.Available)
		}
		if d.USD != nil {
			m, _ := d.USD.money("USD")
			row["usdPrice"] = jsonRow(m)
		}
		if d.EUR != nil {
			m, _ := d.EUR.money("EUR")
			row["eurPrice"] = jsonRow(m)
		}
		if row["usdPrice"] == nil || row["eurPrice"] == nil {
			return nil, after, fmt.Errorf("future regions require both USD and EUR prices")
		}
		doc.plan["otherRegionsConfig"] = jsonRow(row)
	}
	_, after, err = i.document(pkg, jsonRow(doc.patch))
	if err != nil {
		return nil, after, err
	}
	if reflect.DeepEqual(before, after) {
		return nil, after, fmt.Errorf("regional terms already match — nothing to change")
	}
	return &doc.patch, after, nil
}

func runSetBasePlanRegions(ctx context.Context, c *Client, args SetBasePlanRegionsArgs) (WriteResult, error) {
	const tool = "set_base_plan_regions"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	if args.Changes == nil {
		return WriteResult{}, fmt.Errorf("provide changes using --from-file or MCP changes")
	}
	i := planRegionsIntent{ProductID: args.ProductID, BasePlanID: args.BasePlanID, Override: args.RegionsVersion, Changes: *args.Changes}
	_, after, err := i.merge(ctx, c, pkg, false)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s/basePlans/%s: %w", i.path(pkg), i.BasePlanID, err))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Change regional terms for %s/basePlans/%s (%s %s %s, regions version %s).", i.path(pkg), i.BasePlanID, after.State, after.Kind, after.Period, i.Version)
	for _, code := range i.codes() {
		fmt.Fprintf(&b, "\n%s: %s → %s", code, i.Before.Terms[code], after.Terms[code])
	}
	b.WriteString("\nAvailability controls new signups when the plan is active. The global plan state stays unchanged. Existing subscribers are not canceled or migrated. Pause external edits until submission.")
	if after.Kind == "prepaid" {
		b.WriteString(" Price changes also apply to new prepaid top-ups.")
	}
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchPlanRegions, Summary: b.String(), Payload: i})
}

func (c *Client) applyPlanRegions(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i planRegionsIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged regional terms: %w", err)
	}
	lock, err := acquirePriceLock(ctx, "subscription", p.PackageName, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.path(p.PackageName)
	target := path + "/basePlans/" + i.BasePlanID
	patch, want, err := i.merge(ctx, c, p.PackageName, true)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", target, err)
	}
	result, err := c.patchRegionalCollection(ctx, path, "basePlans", i.Version, patch)
	if err != nil {
		return nil, fmt.Errorf("update %s — check the outcome and permissions in Play Console before retrying: %w", target, err)
	}
	_, got, err := i.document(p.PackageName, result)
	if err != nil || !reflect.DeepEqual(got, want) {
		return nil, fmt.Errorf("could not verify all regional changes for %s — verify the outcome in Play Console before retrying", target)
	}
	return &applyOutcome{Detail: p.Summary + " Submitted directly to Play. Changes can take a few hours to propagate."}, nil
}

// Both masks replace an entire child collection. Never follow a redirect
// or replay an uncertain write, and require a complete resource response.
func (c *Client) patchRegionalCollection(ctx context.Context, path, mask, version string, patch any) ([]byte, error) {
	return c.patchCatalogue(ctx, path, url.Values{"updateMask": {mask}, "regionsVersion.version": {version}}, patch)
}

func (c *Client) patchCatalogue(ctx context.Context, path string, query url.Values, patch any) ([]byte, error) {
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+path, http.MethodPatch, query, patch, fetchOptions{client: &client, accept: "application/json", policy: retryNever, requireOK: true})
}

func init() { basePlanCmd.AddCommand(newPlanRegionsCmd()) }
func newPlanRegionsCmd() *cobra.Command {
	var a SetBasePlanRegionsArgs
	var file string
	cmd := &cobra.Command{
		Use: "set-regions", Short: "Change base plan availability, regional prices and future market defaults",
		Args: cobra.NoArgs, Annotations: mcpTool("set_base_plan_regions"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := a
			if args.Confirm == "" {
				if file == "" {
					return fmt.Errorf("pass --from-file regions.json")
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("read --from-file: %w", err)
				}
				if err := json.Unmarshal(data, &args.Changes); err != nil {
					return fmt.Errorf("read regional changes: %w", err)
				}
			}
			return runPlayWrite(cmd, args, runSetBasePlanRegions)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "subscription product ID")
	cmd.Flags().StringVar(&a.BasePlanID, "base-plan", "", "existing plan ID")
	cmd.Flags().StringVar(&a.RegionsVersion, "regions-version", "", "YYYY/MM override for older catalogues")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with regionalConfigs or otherRegionsConfig")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}
