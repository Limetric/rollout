package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
)

// MicrosoftSubmissionStatusArgs asks how a submission is doing.
type MicrosoftSubmissionStatusArgs struct {
	AppID        string            `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	FlightID     microsoftFlightID `json:"flight_id,omitempty" jsonschema:"the ID of a package flight, for its submissions instead of the app's own"`
	SubmissionID string            `json:"submission_id,omitempty" jsonschema:"a particular submission; omit for the one in progress, or the published one when there is none"`
}

// MicrosoftSubmissionStatusResult says where a submission stands.
type MicrosoftSubmissionStatusResult struct {
	AppID string `json:"app_id"`
	Name  string `json:"name"`
	MicrosoftFlightRef
	// PublishedSubmissionID is what customers get today, whatever the status
	// below says.
	PublishedSubmissionID string `json:"published_submission_id,omitempty"`
	PendingSubmissionID   string `json:"pending_submission_id,omitempty"`

	SubmissionID         string                         `json:"submission_id,omitempty"`
	Status               string                         `json:"status,omitempty" jsonschema:"the status as Partner Center names it"`
	Stage                string                         `json:"stage,omitempty" jsonschema:"draft, pending_certification, rejected, awaiting_publication, publishing, publication_failed, published, canceled or unknown"`
	Errors               []MicrosoftStatusNote          `json:"errors,omitempty"`
	Warnings             []MicrosoftStatusNote          `json:"warnings,omitempty"`
	CertificationReports []MicrosoftCertificationReport `json:"certification_reports,omitempty"`
	Message              string                         `json:"message,omitempty"`
}

func (r MicrosoftSubmissionStatusResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows([]MicrosoftSubmissionStatusResult{r}), []string{"app_id", "name", "submission_id", "status", "stage"}
}

func (r MicrosoftSubmissionStatusResult) completeness() string {
	if len(r.Errors) > 0 {
		return describeStatusNotes(r.Errors)
	}
	return r.Message
}

func runMicrosoftSubmissionStatus(ctx context.Context, c *MicrosoftClient, args MicrosoftSubmissionStatusArgs) (MicrosoftSubmissionStatusResult, error) {
	const tool = "submission_status"
	scope, err := resolveMicrosoftScope(args.AppID, args.FlightID)
	if err != nil {
		return MicrosoftSubmissionStatusResult{}, err
	}
	if args.SubmissionID != "" && !microsoftAppIDPattern.MatchString(args.SubmissionID) {
		return MicrosoftSubmissionStatusResult{}, fmt.Errorf("%q is not a submission ID", args.SubmissionID)
	}
	product, err := c.getProduct(ctx, scope)
	if err != nil {
		return MicrosoftSubmissionStatusResult{}, toolError(tool, err)
	}
	out := MicrosoftSubmissionStatusResult{
		AppID: scope.AppID, Name: product.app.PrimaryName, MicrosoftFlightRef: product.flightRef(),
		PublishedSubmissionID: product.publishedID(), PendingSubmissionID: product.pendingID(),
		SubmissionID: args.SubmissionID,
	}
	for _, id := range []string{out.PendingSubmissionID, out.PublishedSubmissionID} {
		if out.SubmissionID == "" {
			out.SubmissionID = id
		}
	}
	if out.SubmissionID == "" {
		out.Message = "this app has no submissions yet — its first one is made in Partner Center"
		if scope.FlightID != "" {
			out.Message = fmt.Sprintf("this flight has no submissions yet — `rollout microsoft packages upload %s` makes the first one", scope.flags())
		}
		return out, nil
	}
	status, err := c.submissionStatus(ctx, scope, out.SubmissionID)
	if isMicrosoftNotFound(err) {
		return MicrosoftSubmissionStatusResult{}, toolError(tool, fmt.Errorf("this %s has no submission %s; a deleted draft is gone for good: %w", scope.noun(), out.SubmissionID, err))
	}
	if err != nil {
		return MicrosoftSubmissionStatusResult{}, toolError(tool, err)
	}
	out.Status, out.Stage = status.Status, microsoftStage(status.Status)
	out.Errors, out.Warnings = status.StatusDetails.Errors, status.StatusDetails.Warnings
	out.CertificationReports = status.StatusDetails.CertificationReports
	if out.PendingSubmissionID == "" && args.SubmissionID == "" {
		out.Message = "nothing is in progress; this is the published submission"
	}
	return out, nil
}

// --- CLI front-end ---

var (
	microsoftSubmissionStatusArgs   MicrosoftSubmissionStatusArgs
	microsoftSubmissionStatusFormat string
)

var microsoftSubmissionCmd = &cobra.Command{
	Use:   "submission",
	Short: "Follow a submission through certification",
}

var microsoftSubmissionStatusCmd = &cobra.Command{
	Use:         "status",
	Short:       "Show whether a submission is in certification, rejected or live, and why",
	Annotations: mcpTool("submission_status"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftSubmissionStatusArgs, microsoftSubmissionStatusFormat, runMicrosoftSubmissionStatus)
	},
}

func init() {
	addMicrosoftAppFlag(microsoftSubmissionStatusCmd, &microsoftSubmissionStatusArgs.AppID)
	addMicrosoftFlightFlag(microsoftSubmissionStatusCmd, &microsoftSubmissionStatusArgs.FlightID)
	microsoftSubmissionStatusCmd.Flags().StringVar(&microsoftSubmissionStatusArgs.SubmissionID, "submission", "", "a particular submission ID")
	addFormatFlag(microsoftSubmissionStatusCmd, &microsoftSubmissionStatusFormat)
	microsoftSubmissionCmd.AddCommand(microsoftSubmissionStatusCmd)
}
