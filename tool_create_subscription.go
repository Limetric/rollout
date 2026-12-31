package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
)

type CreateSubscriptionArgs struct {
	PackageName    string                   `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID      string                   `json:"product_id,omitempty" jsonschema:"unused subscription product ID"`
	Subscription   *createSubscriptionInput `json:"subscription,omitempty" jsonschema:"Play listings, optional tax and payment settings and initial draft base plans"`
	RegionsVersion string                   `json:"regions_version,omitempty" jsonschema:"optional YYYY/MM override for older catalogues"`
	Confirm        string                   `json:"confirm,omitempty" jsonschema:"single-use token from preview"`
}

type createSubscriptionIntent struct {
	ProductID, Override, Version, DefaultLanguage string
	Subscription                                  createSubscriptionInput
}

func (i createSubscriptionIntent) path(pkg string) string {
	return "applications/" + pkg + "/subscriptions/" + i.ProductID
}

var missingSubscriptionMessage = regexp.MustCompile(`(?i)^(?:the )?(?:requested )?subscription(?: (?:with (?:product )?id )?['"]?([a-z0-9_.]+)['"]?)?? (?:was |is )?(?:not found|does not exist)[.]?$`)

// Generic routing and package 404s do not establish that a subscription ID is free.
func missingSubscription(err error, id string) bool {
	var e *apiError
	if !errors.As(err, &e) || e.Status != http.StatusNotFound || e.Code != http.StatusNotFound {
		return false
	}
	switch e.Reason {
	case "subscriptionNotFound":
		return true
	case "NOT_FOUND", "notFound":
		m := missingSubscriptionMessage.FindStringSubmatch(strings.TrimSpace(e.Message))
		return m != nil && (m[1] == "" || m[1] == id)
	}
	return false
}

func (i *createSubscriptionIntent) check(ctx context.Context, c *Client, pkg string, confirm bool) error {
	if !playPackagePattern.MatchString(pkg) || !subscriptionProductID.MatchString(i.ProductID) || strings.HasPrefix(i.ProductID, "android.test") {
		return fmt.Errorf("supply a valid package and unused subscription ID outside the reserved android.test prefix")
	}
	if i.Override != "" && !regionsVersionPattern.MatchString(i.Override) {
		return fmt.Errorf("use YYYY/MM for regions_version")
	}
	if err := i.Subscription.validate(); err != nil {
		return err
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	reader := *c
	reader.http = &client
	_, err := reader.getSubscription(ctx, pkg, i.ProductID)
	if err == nil {
		return fmt.Errorf("subscription already exists — choose an unused ID")
	}
	if !missingSubscription(err, i.ProductID) {
		return fmt.Errorf("cannot establish subscription absence — check package and permissions: %w", err)
	}
	details, err := runDetails(ctx, &reader, DetailsArgs{PackageName: pkg})
	if err != nil {
		return fmt.Errorf("verify app default language: %w", err)
	}
	locale := details.Details.DefaultLanguage
	if confirm && locale != i.DefaultLanguage {
		return fmt.Errorf("app default language changed — run a fresh preview")
	}
	i.DefaultLanguage = locale
	found := false
	for _, l := range i.Subscription.Listings {
		if strings.EqualFold(l.LanguageCode, locale) {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("include a listing for the app default language %q — check Play Console", locale)
	}
	// One quote covers all plans, even when their markets overlap.
	var regions []planRegionChange
	for _, plan := range i.Subscription.Plans {
		regions = append(regions, plan.Regions...)
	}
	version, err := reader.planRegionsVersion(ctx, pkg, i.Override, regions)
	if err != nil {
		return err
	}
	if confirm && version != i.Version {
		return fmt.Errorf("regions version changed — run a fresh preview")
	}
	i.Version = version
	return nil
}

func runCreateSubscription(ctx context.Context, c *Client, a CreateSubscriptionArgs) (WriteResult, error) {
	const tool = "create_subscription"
	if a.Confirm != "" {
		if a.ProductID != "" || a.PackageName != "" || a.RegionsVersion != "" {
			p, err := peekMutation(a.Confirm)
			if err != nil {
				return WriteResult{}, err
			}
			var staged createSubscriptionIntent
			if p.Tool != tool || json.Unmarshal(p.Payload, &staged) != nil || (a.PackageName != "" && a.PackageName != p.PackageName) || (a.ProductID != "" && a.ProductID != staged.ProductID) || (a.RegionsVersion != "" && staged.Version != a.RegionsVersion) {
				return WriteResult{}, fmt.Errorf("confirmation conflicts with staged target — check the preview")
			}
		}
		return applyConfirmed(ctx, c, tool, a.Confirm)
	}
	pkg, err := c.resolvePackage(a.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	if a.Subscription == nil {
		return WriteResult{}, fmt.Errorf("provide the subscription using --from-file or MCP subscription")
	}
	// The default-language check opens an edit, which can invalidate a release
	// using the same credentials. Refuse blocked previews before any Play call.
	if err := checkBlockedOperation(tool, loadSafetyConfig()); err != nil {
		return WriteResult{}, err
	}
	i := createSubscriptionIntent{ProductID: a.ProductID, Override: a.RegionsVersion, Subscription: *a.Subscription}
	if err := i.check(ctx, c, pkg, false); err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.path(pkg), err))
	}
	summary := fmt.Sprintf("Create %s (regions version %s, default language %s). All initial base plans start in DRAFT without activation.\n%s\nPause external edits until submission.", i.path(pkg), i.Version, i.DefaultLanguage, jsonRow(i.Subscription))
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, Dispatch: dispatchCreateSubscription, PackageName: pkg, Payload: i, Summary: summary})
}

func (c *Client) applyCreateSubscription(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i createSubscriptionIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged subscription: %w", err)
	}
	pkg := p.PackageName
	lock, err := acquirePriceLock(ctx, "subscription", pkg, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.path(pkg)
	if err := i.check(ctx, c, pkg, true); err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	data, _ := decodeRow(jsonRow(i.Subscription))
	body := data.(map[string]any)
	body["packageName"], body["productId"] = pkg, i.ProductID
	query := url.Values{"productId": {i.ProductID}, "regionsVersion.version": {i.Version}}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	raw, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/applications/"+pkg+"/subscriptions", http.MethodPost, query, body, fetchOptions{client: &client, accept: "application/json", policy: retryNever, requireOK: true})
	if err != nil {
		return nil, fmt.Errorf("create %s — check the outcome and permissions in Play Console before retrying: %w", path, err)
	}
	states, err := i.verify(pkg, body, raw)
	if err != nil {
		return nil, fmt.Errorf("cannot verify creation of %s — check Play Console before retrying: %w", path, err)
	}
	return &applyOutcome{Detail: fmt.Sprintf("Created %s. Base plans: %s. Changes can take a few hours to propagate.", path, strings.Join(states, ", "))}, nil
}

func init() { subscriptionCmd.AddCommand(newCreateSubscriptionCmd()) }
func newCreateSubscriptionCmd() *cobra.Command {
	var a CreateSubscriptionArgs
	var file string
	cmd := &cobra.Command{
		Use: "create", Short: "Create a subscription with draft base plans",
		Long: "Create a subscription with optional draft base plans. Preview and confirmation open a temporary Play edit to check the app default language. Pause external edits first.",
		Args: cobra.NoArgs, Annotations: mcpTool("create_subscription"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := a
			if args.Confirm == "" {
				if file == "" {
					return fmt.Errorf("pass --from-file subscription.json")
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("read --from-file: %w", err)
				}
				if err := json.Unmarshal(data, &args.Subscription); err != nil {
					return fmt.Errorf("read subscription: %w", err)
				}
			}
			return runPlayWrite(cmd, args, runCreateSubscription)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "subscription ID")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with listings and initial base plans")
	cmd.Flags().StringVar(&a.RegionsVersion, "regions-version", "", "YYYY/MM override for older catalogues")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}

func (i createSubscriptionIntent) verify(pkg string, want map[string]any, raw []byte) ([]string, error) {
	got, err := catalogueDocument(pkg, i.ProductID, raw)
	if err != nil {
		return nil, err
	}
	_, actual, err := subscriptionPlanRows(got)
	if err != nil {
		return nil, err
	}
	expected, _ := want["basePlans"].([]any)
	if len(actual) != len(expected) {
		return nil, fmt.Errorf("unexpected base plan count")
	}
	var states []string
	for _, item := range expected {
		plan := item.(map[string]any)
		id := plan["basePlanId"].(string)
		row := actual[id]
		if row["state"] != "DRAFT" {
			return nil, fmt.Errorf("expected draft base plan %s", id)
		}
		plan["state"] = "DRAFT"
		for _, kind := range planTypeKeys {
			settings, _ := plan[kind].(map[string]any)
			returned, _ := row[kind].(map[string]any)
			if !acceptDefaultGrace(kind, settings, returned) {
				return nil, fmt.Errorf("unexpected grace period for %s", id)
			}
		}
		if !normalizePlanResponse(plan) || !normalizePlanResponse(row) || !reflect.DeepEqual(plan, row) {
			return nil, fmt.Errorf("unexpected terms for base plan %s", id)
		}
		states = append(states, id+" DRAFT")
	}
	if len(states) == 0 {
		states = append(states, "none")
	}
	for _, doc := range []map[string]any{want, got} {
		if err := normalizeCatalogueFields(doc); err != nil {
			return nil, err
		}
		if tax, ok := doc["taxAndComplianceSettings"].(map[string]any); ok && len(tax) == 0 {
			delete(doc, "taxAndComplianceSettings")
		}
	}
	for _, key := range []string{"listings", "taxAndComplianceSettings", "restrictedPaymentCountries"} {
		if !reflect.DeepEqual(want[key], got[key]) {
			return nil, fmt.Errorf("unexpected %s", key)
		}
	}
	return states, nil
}
