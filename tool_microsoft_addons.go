package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// MicrosoftAddOnsArgs lists add-ons.
type MicrosoftAddOnsArgs struct {
	AppID string `json:"app_id,omitempty" jsonschema:"the Store ID of a packaged app, to list only its add-ons"`
}

// MicrosoftAddOnInfo is one add-on.
type MicrosoftAddOnInfo struct {
	AddOnID   string `json:"addon_id"`
	ProductID string `json:"product_id" jsonschema:"the name the developer gave it, which the app's code uses"`
	AppID     string `json:"app_id,omitempty"`
	Type      string `json:"type,omitempty" jsonschema:"the type as Partner Center names it"`
	// MayBeSubscription is set unless the type rules it out: the API does not
	// say how it reports a subscription.
	MayBeSubscription     bool   `json:"may_be_subscription" jsonschema:"whether this can be a subscription; the API does not tell one from a one-time add-on"`
	PublishedSubmissionID string `json:"published_submission_id,omitempty"`
	PendingSubmissionID   string `json:"pending_submission_id,omitempty"`
}

// MicrosoftAddOnsResult lists add-ons.
type MicrosoftAddOnsResult struct {
	AddOns []MicrosoftAddOnInfo `json:"addons"`
	// Message says why the list is empty or incomplete.
	Message string `json:"message,omitempty"`
}

func (r MicrosoftAddOnsResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows(r.AddOns), []string{"addon_id", "product_id", "app_id", "type", "may_be_subscription", "published_submission_id", "pending_submission_id"}
}

func (r MicrosoftAddOnsResult) completeness() string { return r.Message }

func runMicrosoftAddOns(ctx context.Context, c *MicrosoftClient, args MicrosoftAddOnsArgs) (MicrosoftAddOnsResult, error) {
	const tool = "addons"
	if args.AppID != "" {
		var err error
		if args.AppID, err = resolveMicrosoftAppID(args.AppID); err != nil {
			return MicrosoftAddOnsResult{}, err
		}
		if _, err := c.getApplication(ctx, args.AppID); err != nil {
			return MicrosoftAddOnsResult{}, toolError(tool, err)
		}
	}
	out := MicrosoftAddOnsResult{AddOns: []MicrosoftAddOnInfo{}}
	read := 0
	truncated, err := eachMicrosoftPage(ctx, c, "inappproducts", func(addOn microsoftAddOn) {
		read++
		if args.AppID != "" && !strings.EqualFold(addOn.appID(), args.AppID) {
			return
		}
		out.AddOns = append(out.AddOns, MicrosoftAddOnInfo{
			AddOnID: addOn.ID, ProductID: addOn.ProductID, AppID: addOn.appID(),
			Type: addOn.Type, MayBeSubscription: addOn.mayBeSubscription(),
			PublishedSubmissionID: addOn.LastPublished.id(), PendingSubmissionID: addOn.Pending.id(),
		})
	})
	// As for apps, 404 is how the API says that there are none.
	if err != nil && (!isMicrosoftNotFound(err) || read > 0) {
		return MicrosoftAddOnsResult{}, toolError(tool, err)
	}
	switch {
	case truncated:
		out.Message = fmt.Sprintf("only the first %d add-ons of the account were read", read)
	case len(out.AddOns) == 0 && args.AppID != "":
		out.Message = "this app has no add-ons"
	case len(out.AddOns) == 0:
		out.Message = "Partner Center found no add-ons for this account"
	}
	return out, nil
}

// --- CLI front-end ---

var (
	microsoftAddOnsArgs   MicrosoftAddOnsArgs
	microsoftAddOnsFormat string
)

var microsoftAddOnsCmd = &cobra.Command{
	Use:   "addons",
	Short: "List the add-ons of the account's apps, or of one app",
	Long: `List add-ons with their Store IDs.

The API does not tell a subscription from a one-time add-on. The column
may_be_subscription is true for every add-on that could be one.`,
	Annotations: mcpTool("addons"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftAddOnsArgs, microsoftAddOnsFormat, runMicrosoftAddOns)
	},
}

func init() {
	microsoftAddOnsCmd.Flags().StringVar(&microsoftAddOnsArgs.AppID, "app", "", "Store ID of an app, to list only its add-ons")
	addFormatFlag(microsoftAddOnsCmd, &microsoftAddOnsFormat)
}
