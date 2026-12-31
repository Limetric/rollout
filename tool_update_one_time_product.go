package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

type UpdateOneTimeProductArgs struct {
	PackageName string                 `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID   string                 `json:"product_id,omitempty" jsonschema:"existing one-time product ID"`
	Changes     *oneTimeProductChanges `json:"changes,omitempty" jsonschema:"Partial one-time product fields, removeListings explicitly removes locales, offer tags and payment country lists replace in full"`
	Confirm     string                 `json:"confirm,omitempty" jsonschema:"single-use token from preview"`
}

type oneTimeProductUpdate struct {
	ProductID, Version string
	Changes            oneTimeProductChanges
	Before             map[string]string
}

func (i oneTimeProductUpdate) path(pkg string) string {
	return "applications/" + pkg + "/onetimeproducts/" + i.ProductID
}

func (i *oneTimeProductUpdate) merge(ctx context.Context, c *Client, pkg string, confirm bool) (*cataloguePatch, error) {
	if !playPackagePattern.MatchString(pkg) || !oneTimeProductID.MatchString(i.ProductID) {
		return nil, fmt.Errorf("supply a valid package and one-time product ID")
	}
	if err := i.Changes.validate(); err != nil {
		return nil, err
	}
	product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: pkg, ProductID: i.ProductID, IncludeRaw: true})
	if err != nil {
		return nil, err
	}
	if !regionsVersionPattern.MatchString(product.RegionsVersion) || (confirm && product.RegionsVersion != i.Version) {
		return nil, fmt.Errorf("missing or changed regions version — run a fresh preview")
	}
	doc, err := catalogueDocument(pkg, i.ProductID, product.Raw)
	if err != nil {
		return nil, err
	}
	d := catalogueDiff{before: map[string]string{}}
	patch, err := d.patch(doc, i.Changes, i.Changes.RemoveListings, i.Before, confirm)
	if err != nil {
		return nil, err
	}
	rows, _, err := indexCatalogueRows(doc["listings"], "languageCode")
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("keep at least one valid listing")
	}
	for _, v := range rows {
		row := v.(map[string]any)
		title, _ := row["title"].(string)
		description, _ := row["description"].(string)
		if strings.TrimSpace(title) == "" || strings.TrimSpace(description) == "" {
			return nil, fmt.Errorf("supply a title and description for listing %s", row["languageCode"])
		}
	}
	if slices.Contains(patch.mask, "offerTags") {
		patch.lines = append(patch.lines, "Product tags also apply to all purchase options and offers in the billing library.")
	}
	i.Before, i.Version = d.before, product.RegionsVersion
	return patch, nil
}

func runUpdateOneTimeProduct(ctx context.Context, c *Client, a UpdateOneTimeProductArgs) (WriteResult, error) {
	const tool = "update_one_time_product"
	if a.Confirm != "" {
		if a.PackageName != "" || a.ProductID != "" {
			p, err := peekMutation(a.Confirm)
			if err != nil {
				return WriteResult{}, err
			}
			var staged oneTimeProductUpdate
			if p.Tool != tool || json.Unmarshal(p.Payload, &staged) != nil ||
				(a.PackageName != "" && a.PackageName != p.PackageName) || (a.ProductID != "" && a.ProductID != staged.ProductID) {
				return WriteResult{}, fmt.Errorf("confirmation conflicts with staged target — check the preview")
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
	i := oneTimeProductUpdate{ProductID: a.ProductID, Changes: *a.Changes}
	patch, err := i.merge(ctx, c, pkg, false)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.path(pkg), err))
	}
	summary := fmt.Sprintf("Update %s (regions version %s).\n%s\nPause external edits until submission.", i.path(pkg), i.Version, strings.Join(patch.lines, "\n"))
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchUpdateOneTimeProduct, Summary: summary, Payload: i})
}

func (c *Client) applyUpdateOneTimeProduct(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i oneTimeProductUpdate
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged one-time product update: %w", err)
	}
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, i.ProductID)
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

func init() { productCmd.AddCommand(newUpdateOneTimeProductCmd()) }
func newUpdateOneTimeProductCmd() *cobra.Command {
	var a UpdateOneTimeProductArgs
	var file string
	cmd := &cobra.Command{
		Use: "update", Short: "Update one-time product listings, tags, tax settings and payment restrictions",
		Args: cobra.NoArgs, Annotations: mcpTool("update_one_time_product"),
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
					return fmt.Errorf("read one-time product changes: %w", err)
				}
			}
			return runPlayWrite(cmd, args, runUpdateOneTimeProduct)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with partial one-time product fields")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}
