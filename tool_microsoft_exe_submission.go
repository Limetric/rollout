package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// Sending the draft of an MSI or EXE app to certification, and following it.

// ExeSubmissionStatusArgs asks how a submission is doing.
type ExeSubmissionStatusArgs struct {
	AppID        string `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	SubmissionID string `json:"submission_id,omitempty" jsonschema:"a particular submission, as submit_exe returns it; omit for the one in progress, or the draft when there is none"`
}

// ExeSubmissionStatusResult says where the draft or a submission stands.
type ExeSubmissionStatusResult struct {
	AppID              string `json:"app_id"`
	ActiveSubmissionID string `json:"active_submission_id,omitempty"`
	ReadyToSubmit      bool   `json:"ready_to_submit" jsonschema:"whether Partner Center considers the draft complete"`

	SubmissionID string    `json:"submission_id,omitempty"`
	Status       string    `json:"status,omitempty" jsonschema:"the status as Partner Center names it"`
	Stage        string    `json:"stage" jsonschema:"draft, in_progress (certification or publication; the API does not say which), retrying, published, failed or unknown"`
	Problems     []ExeNote `json:"problems,omitempty"`
	Message      string    `json:"message,omitempty"`
}

func (r ExeSubmissionStatusResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows([]ExeSubmissionStatusResult{r}), []string{"app_id", "submission_id", "status", "stage", "ready_to_submit"}
}

func (r ExeSubmissionStatusResult) completeness() string {
	if problems := exeProblems(r.Problems); problems != "" {
		return problems
	}
	return r.Message
}

func runExeSubmissionStatus(ctx context.Context, c *MicrosoftClient, args ExeSubmissionStatusArgs) (ExeSubmissionStatusResult, error) {
	const tool = "exe_submission_status"
	appID, err := resolveExeAppID(args.AppID)
	if err != nil {
		return ExeSubmissionStatusResult{}, err
	}
	status, err := c.exeStatus(ctx, appID)
	if err != nil {
		return ExeSubmissionStatusResult{}, toolError(tool, err)
	}
	out := ExeSubmissionStatusResult{AppID: appID, ReadyToSubmit: status.IsReady, Stage: "draft", SubmissionID: args.SubmissionID}
	notes := status.notes
	if status.active {
		out.ActiveSubmissionID = status.SubmissionID
		if out.SubmissionID == "" {
			out.SubmissionID = status.SubmissionID
		}
	}
	if out.SubmissionID == "" {
		out.Message = "nothing is in progress, and this is the draft — pass the submission ID to ask about an earlier submission"
	} else {
		submission, err := c.exeSubmissionStatus(ctx, appID, out.SubmissionID)
		if err != nil {
			return ExeSubmissionStatusResult{}, toolError(tool, fmt.Errorf("read the status of submission %s: %w", out.SubmissionID, err))
		}
		out.Status, out.Stage, notes = submission.PublishingStatus, submission.stage(), submission.notes
	}
	for _, note := range notes {
		note.Message = withoutSignatures(note.Message)
		out.Problems = append(out.Problems, note)
	}
	return out, nil
}

// ExeSubmitArgs sends the draft to certification.
type ExeSubmitArgs struct {
	AppID   string `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	Confirm string `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runExeSubmit(ctx context.Context, c *MicrosoftClient, args ExeSubmitArgs) (WriteResult, error) {
	const tool = "submit_exe"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	appID, err := resolveExeAppID(args.AppID)
	if err != nil {
		return WriteResult{}, err
	}
	submission, err := c.readExeSubmission(ctx, appID)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	digest, err := submission.digest()
	if err != nil {
		return WriteResult{}, err
	}
	payload, err := c.exePayload(appID, digest, microsoftEdits{}, nil)
	if err != nil {
		return WriteResult{}, err
	}
	p, err := stageWrite(pendingWrite{
		Platform: microsoftPlatformName, Tool: tool, PackageName: appID,
		Summary:  "Submit the whole draft to certification:\n  " + strings.Join(submission.describe(), "\n  "),
		Dispatch: dispatchExeSubmit, Payload: payload,
		ApplyNote: "Confirming sends everything above to certification, and the app goes live with it once it passes. " +
			"The API cannot show what is published now, so compare the draft yourself: it also holds whatever was changed in Partner Center. " +
			"The API submits whatever the draft holds at that moment: rollout checks it right before, but nobody should edit the app in Partner Center while you confirm. " +
			"A submission cannot be withdrawn through the API.",
		RequiresDouble: true,
	})
	if err != nil {
		return WriteResult{}, err
	}
	return previewResult(p), nil
}

// --- CLI front-end ---

var (
	exeSubmissionStatusArgs   ExeSubmissionStatusArgs
	exeSubmissionStatusFormat string
	exeSubmitArgs             ExeSubmitArgs
)

var exeSubmissionCmd = &cobra.Command{
	Use:   "submission",
	Short: "Submit the draft, and follow a submission",
}

var exeSubmissionStatusCmd = &cobra.Command{
	Use:         "status",
	Short:       "Show whether the draft is complete and how a submission is doing",
	Annotations: mcpTool("exe_submission_status"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, exeSubmissionStatusArgs, exeSubmissionStatusFormat, runExeSubmissionStatus)
	},
}

var exeSubmitCmd = &cobra.Command{
	Use:   "submit",
	Short: "Send the whole draft to certification (previews first; takes two confirmations)",
	Long: `Preview everything in the draft, and send it to certification once confirmed
twice.

The draft is shared with Partner Center. It may hold changes that were not made
with rollout, and the API cannot show what is published now, so read the preview
before you confirm.`,
	Example:     "  rollout microsoft exe submission submit --app 12345678-1234-1234-1234-123456789012",
	Annotations: mcpTool("submit_exe"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, exeSubmitArgs, runExeSubmit)
	},
}

func init() {
	addExeAppFlag(exeSubmissionStatusCmd, &exeSubmissionStatusArgs.AppID)
	exeSubmissionStatusCmd.Flags().StringVar(&exeSubmissionStatusArgs.SubmissionID, "submission", "", "a particular submission ID")
	addFormatFlag(exeSubmissionStatusCmd, &exeSubmissionStatusFormat)

	addExeAppFlag(exeSubmitCmd, &exeSubmitArgs.AppID)
	addConfirmFlag(exeSubmitCmd, &exeSubmitArgs.Confirm)
	exeSubmissionCmd.AddCommand(exeSubmissionStatusCmd, exeSubmitCmd)
}
