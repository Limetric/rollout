package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

type UpdateSubscriptionArgs struct {
	PackageName    string               `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID      string               `json:"product_id,omitempty" jsonschema:"existing subscription product ID"`
	Changes        *subscriptionChanges `json:"changes,omitempty" jsonschema:"Partial subscription fields, removeListings explicitly removes locales, benefits and payment country lists replace in full"`
	RegionsVersion string               `json:"regions_version,omitempty" jsonschema:"optional YYYY/MM override for older catalogues"`
	Confirm        string               `json:"confirm,omitempty" jsonschema:"single-use token from preview"`
}

type subscriptionUpdate struct {
	ProductID, Override, Version string
	Changes                      subscriptionChanges
	Before                       map[string]string
}

func (i subscriptionUpdate) path(pkg string) string {
	return "applications/" + pkg + "/subscriptions/" + i.ProductID
}

// Record every requested field, even when it already matches. A removal
// depends on the whole listing, whereas edits depend only on supplied fields.
type subscriptionDiff struct {
	before map[string]string
	lines  []string
}

func (d *subscriptionDiff) change(path string, old, next any) {
	a, b := string(jsonRow(old)), string(jsonRow(next))
	d.before[path] = a
	if a != b {
		if old == nil {
			a = "absent"
		}
		if next == nil {
			b = "removed"
		} else if strings.HasSuffix(path, ".US.streamingTaxType") && next == noStreamingTax {
			b += " (no telecommunications tax collected)"
		}
		d.lines = append(d.lines, fmt.Sprintf("%s: %s → %s", path, a, b))
	}
}

func indexSubscriptionRows(value any, key string) ([]any, map[string]map[string]any, error) {
	rows, ok := value.([]any)
	if value != nil && !ok {
		return nil, nil, fmt.Errorf("invalid collection keyed by %s", key)
	}
	index := map[string]map[string]any{}
	for _, v := range rows {
		row, _ := v.(map[string]any)
		id, _ := row[key].(string)
		id = strings.ToLower(id)
		if id == "" || index[id] != nil {
			return nil, nil, fmt.Errorf("missing or duplicate %s %q", key, id)
		}
		index[id] = row
	}
	return rows, index, nil
}

func (d *subscriptionDiff) mergeRows(parent map[string]any, field, key string, changes []any, remove []string) error {
	rows, index, err := indexSubscriptionRows(parent[field], key)
	if err != nil {
		return err
	}
	for _, locale := range remove {
		id := strings.ToLower(locale)
		if index[id] == nil {
			return fmt.Errorf("cannot remove missing listing %q", locale)
		}
		d.change("listings["+locale+"]", index[id], nil)
		delete(index, id)
	}
	rows = slices.DeleteFunc(rows, func(v any) bool { return index[strings.ToLower(v.(map[string]any)[key].(string))] == nil })
	for _, v := range changes {
		input := v.(map[string]any)
		id := input[key].(string)
		path := field + "[" + id + "]"
		row := index[strings.ToLower(id)]
		d.before[path] = fmt.Sprint(row != nil)
		if row == nil {
			if key == "languageCode" && input["title"] == nil {
				return fmt.Errorf("supply a title for new listing %s", id)
			}
			row = map[string]any{key: id}
			rows = append(rows, row)
		}
		delete(input, key)
		if err := d.mergeFields(row, input, path+"."); err != nil {
			return err
		}
	}
	if field == "listings" && len(rows) == 0 {
		return fmt.Errorf("keep the default listing")
	}
	parent[field] = rows
	return nil
}

// Input has already passed strict typed validation. Merge into the lossless
// Play document so future fields survive replacement of a masked collection.
func (d *subscriptionDiff) mergeFields(dst, src map[string]any, prefix string) error {
	for _, k := range slices.Sorted(maps.Keys(src)) {
		v := src[k]
		if k == "regionalProductAgeRatingInfos" {
			if err := d.mergeRows(dst, k, "regionCode", v.([]any), nil); err != nil {
				return err
			}
			continue
		}
		if fields, ok := v.(map[string]any); ok {
			obj, ok := dst[k].(map[string]any)
			if !ok {
				if dst[k] != nil {
					return fmt.Errorf("unexpected Play value for %s%s", prefix, k)
				}
				obj = map[string]any{}
			}
			start := len(d.lines)
			if err := d.mergeFields(obj, fields, prefix+k+"."); err != nil {
				return err
			}
			if len(d.lines) > start {
				dst[k] = obj
			}
			continue
		}
		old := dst[k]
		if k == "regionCodes" {
			sortCountries(old)
			sortCountries(v)
		}
		if old == nil {
			switch k {
			case "isTokenizedDigitalAsset", "eligibleForStreamingServiceTaxRate":
				old = false
			case "streamingTaxType":
				old = noStreamingTax
			case "description":
				old = ""
			case "benefits", "regionCodes":
				old = []any{}
			}
		}
		d.change(prefix+k, old, v)
		if !reflect.DeepEqual(old, v) {
			dst[k] = v
		}
	}
	return nil
}

func sortCountries(v any) {
	if codes, ok := v.([]any); ok {
		slices.SortFunc(codes, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	}
}

func (i subscriptionUpdate) document(pkg string, raw []byte) (map[string]any, error) {
	v, _ := decodeRow(raw)
	doc, _ := v.(map[string]any)
	if !json.Valid(raw) || doc["packageName"] != pkg || doc["productId"] != i.ProductID {
		return nil, fmt.Errorf("invalid subscription response or target mismatch — check Play Console")
	}
	return doc, nil
}

type subscriptionPatch struct {
	body  map[string]any
	mask  []string
	lines []string
}

func (i *subscriptionUpdate) merge(ctx context.Context, c *Client, pkg string, confirm bool) (*subscriptionPatch, error) {
	if !playPackagePattern.MatchString(pkg) || !subscriptionProductID.MatchString(i.ProductID) {
		return nil, fmt.Errorf("supply a valid package and subscription product ID")
	}
	if i.Override != "" && !regionsVersionPattern.MatchString(i.Override) {
		return nil, fmt.Errorf("use YYYY/MM for regions_version")
	}
	if err := i.Changes.validate(); err != nil {
		return nil, err
	}
	sub, err := c.getSubscription(ctx, pkg, i.ProductID)
	if err != nil {
		return nil, err
	}
	doc, err := i.document(pkg, sub.Raw)
	if err != nil {
		return nil, err
	}
	d := subscriptionDiff{before: map[string]string{}}
	if len(i.Changes.RemoveListings) > 0 {
		details, err := runDetails(ctx, c, DetailsArgs{PackageName: pkg})
		if err != nil {
			return nil, err
		}
		locale := details.Details.DefaultLanguage
		_, index, err := indexSubscriptionRows(doc["listings"], "languageCode")
		if err != nil || index[strings.ToLower(locale)] == nil {
			return nil, fmt.Errorf("cannot verify app default language %q — check listings in Play Console", locale)
		}
		d.before["defaultLanguage"] = locale
		for _, id := range i.Changes.RemoveListings {
			if strings.EqualFold(locale, id) {
				return nil, fmt.Errorf("cannot remove default listing %s", locale)
			}
		}
	}
	data, _ := decodeRow(jsonRow(i.Changes))
	fields := data.(map[string]any)
	delete(fields, "removeListings")
	if len(i.Changes.RemoveListings) > 0 && fields["listings"] == nil {
		fields["listings"] = []any{}
	}
	patch := &subscriptionPatch{body: map[string]any{"packageName": pkg, "productId": i.ProductID}}
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		n := len(d.lines)
		if field == "listings" {
			err = d.mergeRows(doc, field, "languageCode", fields[field].([]any), i.Changes.RemoveListings)
		} else {
			err = d.mergeFields(doc, map[string]any{field: fields[field]}, "")
		}
		if err != nil {
			return nil, err
		}
		if len(d.lines) > n {
			patch.mask = append(patch.mask, field)
			patch.body[field] = doc[field]
		}
	}
	if confirm && !maps.Equal(d.before, i.Before) {
		return nil, fmt.Errorf("subscription fields changed — run a fresh preview")
	}
	if len(patch.mask) == 0 {
		return nil, fmt.Errorf("subscription already matches — nothing to change")
	}
	version := i.Override
	if version == "" {
		version, err = c.currentRegionsVersion(ctx, pkg)
		if err != nil {
			return nil, err
		}
	}
	if confirm && version != i.Version {
		return nil, fmt.Errorf("regions version changed — run a fresh preview")
	}
	i.Before, i.Version = d.before, version
	patch.lines = d.lines
	return patch, nil
}

// Play may reorder keyed collections or omit cleared proto defaults.
func normalizeSubscriptionFields(doc map[string]any) error {
	for _, f := range []string{"listings", "regionalProductAgeRatingInfos"} {
		parent, key := doc, "languageCode"
		if f != "listings" {
			parent, _ = doc["taxAndComplianceSettings"].(map[string]any)
			key = "regionCode"
		}
		if parent[f] == nil {
			continue
		}
		_, index, err := indexSubscriptionRows(parent[f], key)
		if err != nil {
			return err
		}
		for _, row := range index {
			if row["description"] == "" {
				delete(row, "description")
			}
			if a, ok := row["benefits"].([]any); ok && len(a) == 0 {
				delete(row, "benefits")
			}
		}
		parent[f] = index
	}
	if r, ok := doc["restrictedPaymentCountries"].(map[string]any); ok {
		sortCountries(r["regionCodes"])
		if a, ok := r["regionCodes"].([]any); ok && len(a) == 0 {
			delete(r, "regionCodes")
		}
		if len(r) == 0 {
			delete(doc, "restrictedPaymentCountries")
		}
	}
	if tax, ok := doc["taxAndComplianceSettings"].(map[string]any); ok {
		if tax["isTokenizedDigitalAsset"] == false {
			delete(tax, "isTokenizedDigitalAsset")
		}
		rates, _ := tax["taxRateInfoByRegionCode"].(map[string]any)
		for region, value := range rates {
			row, _ := value.(map[string]any)
			if row["eligibleForStreamingServiceTaxRate"] == false {
				delete(row, "eligibleForStreamingServiceTaxRate")
			}
			if region == "US" && row["streamingTaxType"] == noStreamingTax {
				delete(row, "streamingTaxType")
			}
		}
	}
	return nil
}

func runUpdateSubscription(ctx context.Context, c *Client, a UpdateSubscriptionArgs) (WriteResult, error) {
	const tool = "update_subscription"
	if a.Confirm != "" {
		if a.PackageName != "" || a.ProductID != "" || a.RegionsVersion != "" {
			p, err := peekMutation(a.Confirm)
			if err != nil {
				return WriteResult{}, err
			}
			var staged subscriptionUpdate
			if p.Tool != tool || json.Unmarshal(p.Payload, &staged) != nil ||
				(a.PackageName != "" && a.PackageName != p.PackageName) || (a.ProductID != "" && a.ProductID != staged.ProductID) || (a.RegionsVersion != "" && a.RegionsVersion != staged.Version) {
				return WriteResult{}, fmt.Errorf("confirmation conflicts with staged target or version — check the preview")
			}
		}
		return applyConfirmed(ctx, c, tool, a.Confirm)
	}
	pkg, err := c.resolvePackage(a.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	if a.Changes == nil {
		return WriteResult{}, fmt.Errorf("provide changes using --from-file or MCP changes")
	}
	i := subscriptionUpdate{ProductID: a.ProductID, Override: a.RegionsVersion, Changes: *a.Changes}
	patch, err := i.merge(ctx, c, pkg, false)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.path(pkg), err))
	}
	summary := fmt.Sprintf("Update %s (regions version %s).\n%s\nPause external edits until submission.", i.path(pkg), i.Version, strings.Join(patch.lines, "\n"))
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchUpdateSubscription, Summary: summary, Payload: i})
}

func (c *Client) applyUpdateSubscription(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i subscriptionUpdate
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged subscription update: %w", err)
	}
	lock, err := acquirePriceLock(ctx, "subscription", p.PackageName, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.path(p.PackageName)
	patch, err := i.merge(ctx, c, p.PackageName, true)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	raw, err := c.patchRegionalCollection(ctx, path, strings.Join(patch.mask, ","), i.Version, patch.body)
	if err != nil {
		return nil, fmt.Errorf("update %s — check the outcome and permissions in Play Console before retrying: %w", path, err)
	}
	got, err := i.document(p.PackageName, raw)
	if err != nil || normalizeSubscriptionFields(got) != nil || normalizeSubscriptionFields(patch.body) != nil {
		return nil, fmt.Errorf("cannot verify update for %s — check Play Console", path)
	}
	for _, field := range patch.mask {
		if !reflect.DeepEqual(got[field], patch.body[field]) {
			return nil, fmt.Errorf("cannot verify %s on %s — check Play Console before retrying", field, path)
		}
	}
	return &applyOutcome{Detail: p.Summary + " Submitted directly to Play. Changes can take a few hours to propagate."}, nil
}

func init() { subscriptionCmd.AddCommand(newUpdateSubscriptionCmd()) }
func newUpdateSubscriptionCmd() *cobra.Command {
	var a UpdateSubscriptionArgs
	var file string
	cmd := &cobra.Command{
		Use: "update", Short: "Update subscription listings, tax settings and payment restrictions",
		Args: cobra.NoArgs, Annotations: mcpTool("update_subscription"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := a
			if args.Confirm == "" {
				if file == "" {
					return fmt.Errorf("pass --from-file changes.json")
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("read --from-file: %w", err)
				}
				if err := json.Unmarshal(data, &args.Changes); err != nil {
					return fmt.Errorf("read subscription changes: %w", err)
				}
			}
			return runPlayWrite(cmd, args, runUpdateSubscription)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "subscription product ID")
	cmd.Flags().StringVar(&a.RegionsVersion, "regions-version", "", "YYYY/MM override for older catalogues")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with partial subscription fields")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}
