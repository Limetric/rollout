package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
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

func (i *subscriptionUpdate) merge(ctx context.Context, c *Client, pkg string, confirm bool) (*cataloguePatch, error) {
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
	doc, err := catalogueDocument(pkg, i.ProductID, sub.Raw)
	if err != nil {
		return nil, err
	}
	d := catalogueDiff{before: map[string]string{}}
	if len(i.Changes.RemoveListings) > 0 {
		details, err := runDetails(ctx, c, DetailsArgs{PackageName: pkg})
		if err != nil {
			return nil, err
		}
		locale := details.Details.DefaultLanguage
		_, index, err := indexCatalogueRows(doc["listings"], "languageCode")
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
	patch, err := d.patch(doc, i.Changes, i.Changes.RemoveListings, i.Before, confirm)
	if err != nil {
		return nil, err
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
	return patch, nil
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
	return patch.submit(ctx, c, p, path, i.ProductID, i.Version)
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
