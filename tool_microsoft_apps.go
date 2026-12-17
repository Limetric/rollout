package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

// microsoftAppPage is one page of `GET applications`.
type microsoftAppPage struct {
	NextLink   string                 `json:"@nextLink"`
	Value      []microsoftApplication `json:"value"`
	TotalCount int                    `json:"totalCount"`
}

type microsoftApplication struct {
	ID                  string                  `json:"id"`
	PrimaryName         string                  `json:"primaryName"`
	PackageFamilyName   string                  `json:"packageFamilyName"`
	PackageIdentityName string                  `json:"packageIdentityName"`
	LastPublished       *microsoftSubmissionRef `json:"lastPublishedApplicationSubmission"`
	Pending             *microsoftSubmissionRef `json:"pendingApplicationSubmission"`
	// AdvancedListing is whether the app may have trailers and gaming options.
	AdvancedListing bool `json:"hasAdvancedListingPermission"`
}

type microsoftSubmissionRef struct {
	ID string `json:"id"`
}

func (r *microsoftSubmissionRef) id() string {
	if r == nil {
		return ""
	}
	return r.ID
}

func (c *MicrosoftClient) listApplications(ctx context.Context, query url.Values) (microsoftAppPage, error) {
	var page microsoftAppPage
	err := c.do(ctx, http.MethodGet, "applications", query, nil, &page)
	return page, err
}

// MicrosoftAppsArgs lists the apps registered to the Partner Center account.
type MicrosoftAppsArgs struct{}

// MicrosoftAppInfo is one app registered to the account.
type MicrosoftAppInfo struct {
	// AppID is the Store ID, which is how the API addresses an app.
	AppID               string `json:"app_id"`
	Name                string `json:"name"`
	PackageIdentityName string `json:"package_identity_name,omitempty"`
	PackageFamilyName   string `json:"package_family_name,omitempty"`
	// The two submission IDs tell a live app, one with changes in flight, and
	// one that was never published apart.
	PublishedSubmissionID string `json:"published_submission_id,omitempty"`
	PendingSubmissionID   string `json:"pending_submission_id,omitempty"`
}

// MicrosoftAppsResult lists the account's apps.
type MicrosoftAppsResult struct {
	Apps []MicrosoftAppInfo `json:"apps"`
	// Message says why the list is empty or incomplete.
	Message string `json:"message,omitempty"`
}

func (r MicrosoftAppsResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows(r.Apps), []string{"app_id", "name", "published_submission_id", "pending_submission_id"}
}

func (r MicrosoftAppsResult) completeness() string { return r.Message }

// runMicrosoftApps walks the account's apps page by page.
func runMicrosoftApps(ctx context.Context, c *MicrosoftClient, _ MicrosoftAppsArgs) (MicrosoftAppsResult, error) {
	out := MicrosoftAppsResult{Apps: []MicrosoftAppInfo{}}
	truncated, err := eachPage(func(token string) (string, bool, error) {
		var query url.Values
		if token != "" {
			var err error
			if query, err = url.ParseQuery(token); err != nil {
				return "", false, fmt.Errorf("unreadable next-page link: %w", err)
			}
		}
		page, err := c.listApplications(ctx, query)
		if err != nil {
			return "", false, err
		}
		for _, app := range page.Value {
			out.Apps = append(out.Apps, MicrosoftAppInfo{
				AppID:                 app.ID,
				Name:                  app.PrimaryName,
				PackageIdentityName:   app.PackageIdentityName,
				PackageFamilyName:     app.PackageFamilyName,
				PublishedSubmissionID: app.LastPublished.id(),
				PendingSubmissionID:   app.Pending.id(),
			})
		}
		if page.NextLink == "" {
			return "", false, nil
		}
		// Only the link's query is used. The request always goes to the
		// configured endpoint, whatever address the response names.
		next, err := url.Parse(page.NextLink)
		if err != nil {
			return "", false, fmt.Errorf("unreadable next-page link: %w", err)
		}
		if next.RawQuery == "" || next.RawQuery == token {
			return "", false, fmt.Errorf("the next-page link %q does not lead to another page", page.NextLink)
		}
		return next.RawQuery, true, nil
	})
	switch {
	case isMicrosoftNotFound(err) && len(out.Apps) == 0:
		// The API answers 404 for an account without apps.
		out.Message = "Partner Center found no apps for this account — apps are created in Partner Center, not through the API"
	case err != nil:
		return MicrosoftAppsResult{}, toolError("apps", err)
	case truncated:
		out.Message = fmt.Sprintf("only the first %d apps are listed", len(out.Apps))
	}
	return out, nil
}

// --- CLI front-end ---

var microsoftAppsFormat string

var microsoftAppsCmd = &cobra.Command{
	Use:         "apps",
	Short:       "List the apps registered to the Partner Center account",
	Annotations: mcpTool("apps"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, MicrosoftAppsArgs{}, microsoftAppsFormat, runMicrosoftApps)
	},
}

func init() {
	addFormatFlag(microsoftAppsCmd, &microsoftAppsFormat)
}
