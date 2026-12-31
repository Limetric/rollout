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
	AddOnID               string `json:"addon_id"`
	ProductID             string `json:"product_id" jsonschema:"the name the developer gave it, which the app's code uses"`
	AppID                 string `json:"app_id,omitempty"`
	Type                  string `json:"type,omitempty" jsonschema:"the type as Partner Center names it"`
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
	return jsonRows(r.AddOns), []string{"addon_id", "product_id", "app_id", "type", "published_submission_id", "pending_submission_id"}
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
		out.AddOns = append(out.AddOns, addOn.info())
	})
	if microsoftUnsupportedType(err) != "" {
		out, err := c.addOnsByApp(ctx, args.AppID, out.AddOns)
		if err != nil {
			return MicrosoftAddOnsResult{}, toolError(tool, err)
		}
		return out, nil
	}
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

func (a microsoftAddOn) info() MicrosoftAddOnInfo {
	return MicrosoftAddOnInfo{
		AddOnID: a.ID, ProductID: a.ProductID, AppID: a.appID(),
		Type:                  a.Type,
		PublishedSubmissionID: a.LastPublished.id(), PendingSubmissionID: a.Pending.id(),
	}
}

// addOnsByApp reads the add-ons of each app. A single add-on of a type that the
// API does not manage, such as a subscription, makes it refuse the list of the
// whole account and that of its app, but not those of other apps. The list of an
// app holds IDs only.
//
// known are the add-ons that the account's list held before it was refused. Their
// app may refuse its own list, so they are kept.
func (c *MicrosoftClient) addOnsByApp(ctx context.Context, appID string, known []MicrosoftAddOnInfo) (MicrosoftAddOnsResult, error) {
	out := MicrosoftAddOnsResult{AddOns: known}
	seen := map[string]bool{}
	for _, addOn := range known {
		seen[addOn.AddOnID] = true
	}
	var incomplete []string
	apps := []string{appID}
	if appID == "" {
		apps = nil
		truncated, err := eachMicrosoftPage(ctx, c, "applications", func(app microsoftApplication) { apps = append(apps, app.ID) })
		if err != nil {
			return out, err
		}
		if truncated {
			incomplete = append(incomplete, fmt.Sprintf("only the first %d apps were read", len(apps)))
		}
	}
	for _, app := range apps {
		var ids []string
		truncated, err := eachMicrosoftPage(ctx, c, "applications/"+app+"/listinappproducts", func(addOn struct {
			ID string `json:"inAppProductId"`
		}) {
			ids = append(ids, addOn.ID)
		})
		if kind := microsoftUnsupportedType(err); kind != "" {
			incomplete = append(incomplete, fmt.Sprintf("app %s has an add-on of the type %s, and Microsoft's API then refuses to list the app's add-ons — look in Partner Center for those missing here; `rollout microsoft pricing --addon <Store ID>` can still read the one-time ones", app, kind))
		} else if err != nil && (!isMicrosoftNotFound(err) || len(ids) > 0) {
			return out, fmt.Errorf("list the add-ons of app %s: %w", app, err)
		}
		if truncated {
			incomplete = append(incomplete, fmt.Sprintf("only the first %d add-ons of app %s were read", len(ids), app))
		}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			addOn, err := c.getAddOn(ctx, id)
			if err != nil {
				return out, err
			}
			info := addOn.info()
			info.AppID = app
			out.AddOns = append(out.AddOns, info)
		}
	}
	if len(out.AddOns) == 0 && len(incomplete) == 0 {
		// The account has an add-on of an unsupported type, so this is one app's list.
		incomplete = append(incomplete, "this app has no add-ons")
	}
	out.Message = strings.Join(incomplete, "; ")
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

Microsoft's API does not support subscriptions, and refuses to list the add-ons
of an app that has one. Such an app is named instead; use Partner Center for it.`,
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
