package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// The gradual rollout of a packaged app's newest packages. Unlike everything
// else it is changed on the published submission, so a change takes effect at
// once and passes no certification.

// dispatchMicrosoftRollout is the route for changes to a running rollout.
const dispatchMicrosoftRollout = "package-rollout"

// MicrosoftRolloutState is how far a gradual rollout is.
type MicrosoftRolloutState struct {
	Stage      string  `json:"stage" jsonschema:"none, not_started, in_progress, finalized, halted or unknown"`
	Percentage float64 `json:"percentage" jsonschema:"the percentage of existing customers who get the new packages"`
	Status     string  `json:"status,omitempty" jsonschema:"the status as Partner Center names it"`
	// FallbackSubmissionID holds the packages everybody else gets.
	FallbackSubmissionID string `json:"fallback_submission_id,omitempty"`
}

func (r microsoftRollout) describe() MicrosoftRolloutState {
	out := MicrosoftRolloutState{Stage: r.stage(), Percentage: r.Percentage, Status: r.Status}
	if r.Fallback != "0" {
		out.FallbackSubmissionID = r.Fallback
	}
	return out
}

// MicrosoftRolloutArgs reads the rollout of an app.
type MicrosoftRolloutArgs struct {
	AppID    string            `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	FlightID microsoftFlightID `json:"flight_id,omitempty" jsonschema:"the ID of a package flight, to act on its packages instead of the app's own"`
}

// MicrosoftRolloutResult is the rollout of the published submission.
type MicrosoftRolloutResult struct {
	AppID string `json:"app_id"`
	Name  string `json:"name"`
	MicrosoftFlightRef
	SubmissionID string `json:"submission_id,omitempty"`
	MicrosoftRolloutState
	Message string `json:"message,omitempty"`
}

func (r MicrosoftRolloutResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows([]MicrosoftRolloutResult{r}), []string{"app_id", "name", "submission_id", "stage", "percentage"}
}

func (r MicrosoftRolloutResult) completeness() string { return r.Message }

func runMicrosoftRollout(ctx context.Context, c *MicrosoftClient, args MicrosoftRolloutArgs) (MicrosoftRolloutResult, error) {
	scope, err := resolveMicrosoftScope(args.AppID, args.FlightID)
	if err != nil {
		return MicrosoftRolloutResult{}, err
	}
	product, rollout, err := c.publishedRollout(ctx, scope)
	if err != nil {
		return MicrosoftRolloutResult{}, toolError("rollout", err)
	}
	out := MicrosoftRolloutResult{AppID: scope.AppID, Name: product.app.PrimaryName, MicrosoftFlightRef: product.flightRef(), SubmissionID: product.publishedID(), MicrosoftRolloutState: rollout.describe()}
	switch out.Stage {
	case "none":
		out.Message = "the published packages are not rolled out gradually: " + strings.ToLower(scope.everybody()) + " gets them"
		if out.SubmissionID == "" {
			out.Message = "this " + scope.noun() + " has no published version yet"
		}
	case "in_progress":
		out.Message = "the " + scope.noun() + " takes no other update until the rollout is finalized or halted"
	case "halted":
		out.Message = scope.people() + " get the packages of the fallback submission; publish fixed packages before any other update"
	}
	return out, nil
}

// publishedRollout reads the rollout of the published submission. An app or
// flight without one has none.
func (c *MicrosoftClient) publishedRollout(ctx context.Context, scope microsoftScope) (microsoftProduct, microsoftRollout, error) {
	product, err := c.getProduct(ctx, scope)
	if err != nil || product.publishedID() == "" {
		return product, microsoftRollout{}, err
	}
	rollout, err := c.packageRollout(ctx, scope, product.publishedID())
	if err != nil {
		return product, rollout, fmt.Errorf("read the package rollout of submission %s: %w", product.publishedID(), err)
	}
	return product, rollout, nil
}

// microsoftRolloutPayload is a staged change to a rollout, with the state the
// preview described.
type microsoftRolloutPayload struct {
	microsoftAccount
	microsoftScope
	SubmissionID string `json:"submission_id"`
	// Flights are all of the app's, for the rollout of one of them.
	Flights []microsoftFlight `json:"flights,omitempty"`
	// Action is set, halt or finalize.
	Action     string           `json:"action"`
	Percentage float64          `json:"percentage,omitempty"`
	Before     microsoftRollout `json:"before"`
}

// done tells whether a rollout is in the state that the change leads to.
func (p microsoftRolloutPayload) done(now microsoftRollout) bool {
	switch p.Action {
	case "halt":
		return now.Status == microsoftRolloutStopped
	case "finalize":
		return now.Status == microsoftRolloutComplete
	}
	// Partner Center need not keep a fraction of a percent exactly.
	return now.Status == microsoftRolloutInProgress && math.Abs(now.Percentage-p.Percentage) < 0.01
}

// changeRollout previews one change to the running rollout.
func (c *MicrosoftClient) changeRollout(ctx context.Context, tool, appID string, flightID microsoftFlightID, action string, percentage float64) (WriteResult, error) {
	scope, err := resolveMicrosoftScope(appID, flightID)
	if err != nil {
		return WriteResult{}, err
	}
	product, rollout, err := c.publishedRollout(ctx, scope)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	if err := rollout.requireRunning(); err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	if err := c.loadAudience(ctx, &product); err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	payload := microsoftRolloutPayload{
		microsoftAccount: c.account(), microsoftScope: scope, SubmissionID: product.publishedID(),
		Flights: product.flights, Action: action, Percentage: percentage, Before: rollout,
	}
	if payload.done(rollout) {
		return WriteResult{Detail: fmt.Sprintf("the rollout is already at %s — nothing to do", formatPercentage(percentage))}, nil
	}

	staged := pendingWrite{
		Platform: microsoftPlatformName, Tool: tool, PackageName: scope.AppID, Dispatch: dispatchMicrosoftRollout,
		ApplyNote: "Confirming changes the published submission directly. It takes effect without certification.",
	}
	now := formatPercentage(rollout.Percentage)
	var effect string
	switch action {
	case "halt":
		effect = fmt.Sprintf("Halt the rollout of %s at %s.\n  Nobody else gets the new packages. Whoever has them KEEPS them, and gets a fix only with a later version.\n  A halted rollout cannot be resumed: the next update has to bring packages.", product.name(), now)
		staged.RequiresDouble = true
	case "finalize":
		effect = fmt.Sprintf("Finalize the rollout of %s, now at %s.\n  %s gets the new packages, also on versions of Windows without gradual rollouts. This cannot be undone.", product.name(), now, scope.everybody())
		staged.RequiresDouble = true
		everybody := 1.0
		staged.RolloutFraction = &everybody
	default:
		effect = fmt.Sprintf("Change the rollout of %s from %s to %s of %s.", product.name(), now, formatPercentage(percentage), scope.people())
		if percentage < rollout.Percentage {
			effect += "\n  Whoever already has the new packages keeps them."
		}
		if percentage == 100 {
			effect += "\n  The rollout still has to be finalized: until then, some versions of Windows get the old packages, and the " + scope.noun() + " takes no other update."
		}
		fraction := percentage / 100
		staged.RolloutFraction = &fraction
	}
	if scope.FlightID != "" {
		effect += "\n  Audience: " + product.audience()
	}
	staged.Summary = effect + "\n  Submission: " + payload.SubmissionID
	if staged.Payload, err = json.Marshal(payload); err != nil {
		return WriteResult{}, fmt.Errorf("encode the staged %s payload: %w", tool, err)
	}
	p, err := stageWrite(staged)
	if err != nil {
		return WriteResult{}, err
	}
	return previewResult(p), nil
}

// requireRunning refuses a rollout that cannot be changed.
func (r microsoftRollout) requireRunning() error {
	switch r.stage() {
	case "in_progress":
		return nil
	case "none":
		return errors.New("the published packages are not being rolled out gradually — start a rollout with `rollout microsoft packages upload --rollout-percentage`")
	case "halted":
		return errors.New("the rollout was halted, and Microsoft has no way to resume it — publish packages again with `rollout microsoft packages upload`")
	case "finalized":
		return errors.New("the rollout is finalized: every customer gets the new packages")
	}
	return fmt.Errorf("the rollout is %s, and only one in progress can be changed", r.Status)
}

// applyRollout makes one confirmed change to a rollout.
func (c *MicrosoftClient) applyRollout(ctx context.Context, payload microsoftRolloutPayload) (*applyOutcome, error) {
	if err := c.checkAccount(payload.microsoftAccount); err != nil {
		return nil, err
	}
	product, now, err := c.publishedRollout(ctx, payload.microsoftScope)
	if err != nil {
		return nil, err
	}
	if product.publishedID() != payload.SubmissionID || now != payload.Before {
		return nil, errors.New("the rollout changed since the preview" + microsoftStale)
	}
	if err := c.loadAudience(ctx, &product); err != nil {
		return nil, err
	}
	if err := product.checkAudience(payload.Flights); err != nil {
		return nil, fmt.Errorf("%w%s", err, microsoftStale)
	}
	path := payload.submissionPath(payload.SubmissionID)
	var query url.Values
	switch payload.Action {
	case "halt":
		path += "/haltpackagerollout"
	case "finalize":
		path += "/finalizepackagerollout"
	case "set":
		path += "/updatepackagerolloutpercentage"
		query = url.Values{"percentage": {strconv.FormatFloat(payload.Percentage, 'f', -1, 64)}}
	default:
		return nil, fmt.Errorf("unknown rollout change %q — it was staged by another version of rollout; run the command again", payload.Action)
	}
	outcome := &applyOutcome{EditID: payload.SubmissionID}
	err = c.do(ctx, http.MethodPost, path, query, nil, nil)
	if err != nil && !ambiguousMicrosoftError(err) {
		return outcome, fmt.Errorf("change the rollout: %w — nothing was changed", err)
	}
	// Whether it worked is read back, also when the answer got lost.
	check := fmt.Sprintf("see `rollout microsoft rollout %s`", payload.flags())
	saved, readErr := c.awaitRollout(context.WithoutCancel(ctx), payload)
	switch {
	case readErr == nil && payload.done(saved):
		outcome.Detail = map[string]string{
			"set":      "The rollout is now at " + formatPercentage(saved.Percentage) + ".",
			"halt":     "The rollout is halted: nobody else gets the new packages.",
			"finalize": "The rollout is finalized: " + strings.ToLower(payload.everybody()) + " gets the new packages.",
		}[payload.Action]
		return outcome, nil
	case err != nil:
		return outcome, fmt.Errorf("the answer was lost, so whether the rollout changed is unknown: %w — %s before you try again", err, check)
	case readErr != nil:
		return outcome, fmt.Errorf("the change was accepted, but the rollout could not be read back: %w — %s", readErr, check)
	}
	return outcome, fmt.Errorf("the change was accepted, but Partner Center still reports %s at %s — %s before you try again", saved.Status, formatPercentage(saved.Percentage), check)
}

// awaitRollout reads the rollout until it shows the change, or for as long as a
// caller can be expected to wait.
func (c *MicrosoftClient) awaitRollout(ctx context.Context, payload microsoftRolloutPayload) (now microsoftRollout, err error) {
	ctx, cancel := context.WithTimeout(ctx, microsoftSettleTimeout)
	defer cancel()
	for attempt := range microsoftPollAttempts {
		if attempt > 0 && !sleepFor(ctx, microsoftPollInterval) {
			break
		}
		now, err = c.packageRollout(ctx, payload.microsoftScope, payload.SubmissionID)
		if err == nil && payload.done(now) {
			break
		}
	}
	return now, err
}

// MicrosoftUpdateRolloutArgs changes how many customers get the new packages.
type MicrosoftUpdateRolloutArgs struct {
	AppID      string            `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	FlightID   microsoftFlightID `json:"flight_id,omitempty" jsonschema:"the ID of a package flight, to act on its packages instead of the app's own"`
	Percentage float64           `json:"percentage" jsonschema:"the percentage of people with the app who get the new packages, from 1 to 100"`
	Confirm    string            `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftUpdateRollout(ctx context.Context, c *MicrosoftClient, args MicrosoftUpdateRolloutArgs) (WriteResult, error) {
	const tool = "update_rollout"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	if err := checkPercentage(args.Percentage); err != nil {
		return WriteResult{}, err
	}
	return c.changeRollout(ctx, tool, args.AppID, args.FlightID, "set", args.Percentage)
}

// MicrosoftEndRolloutArgs halts or finalizes a rollout.
type MicrosoftEndRolloutArgs struct {
	AppID    string            `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	FlightID microsoftFlightID `json:"flight_id,omitempty" jsonschema:"the ID of a package flight, to act on its packages instead of the app's own"`
	Confirm  string            `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftHaltRollout(ctx context.Context, c *MicrosoftClient, args MicrosoftEndRolloutArgs) (WriteResult, error) {
	const tool = "halt_rollout"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return c.changeRollout(ctx, tool, args.AppID, args.FlightID, "halt", 0)
}

func runMicrosoftFinalizeRollout(ctx context.Context, c *MicrosoftClient, args MicrosoftEndRolloutArgs) (WriteResult, error) {
	const tool = "finalize_rollout"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return c.changeRollout(ctx, tool, args.AppID, args.FlightID, "finalize", 0)
}

// --- CLI front-end ---

var (
	microsoftRolloutArgs         MicrosoftRolloutArgs
	microsoftRolloutFormat       string
	microsoftUpdateRolloutArgs   MicrosoftUpdateRolloutArgs
	microsoftHaltRolloutArgs     MicrosoftEndRolloutArgs
	microsoftFinalizeRolloutArgs MicrosoftEndRolloutArgs
)

var microsoftRolloutCmd = &cobra.Command{
	Use:         "rollout",
	Short:       "Show how far the newest packages are rolled out",
	Annotations: mcpTool("rollout"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftRolloutArgs, microsoftRolloutFormat, runMicrosoftRollout)
	},
}

var microsoftUpdateRolloutCmd = &cobra.Command{
	Use:         "set",
	Short:       "Change the percentage of a running rollout (previews first; --confirm to apply)",
	Example:     "  rollout microsoft rollout set --app 9NBLGGH4R315 --percentage 50",
	Annotations: mcpTool("update_rollout"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftUpdateRolloutArgs, runMicrosoftUpdateRollout)
	},
}

var microsoftHaltRolloutCmd = &cobra.Command{
	Use:         "halt",
	Short:       "Stop handing out the new packages (previews first; takes two confirmations)",
	Annotations: mcpTool("halt_rollout"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftHaltRolloutArgs, runMicrosoftHaltRollout)
	},
}

var microsoftFinalizeRolloutCmd = &cobra.Command{
	Use:         "finalize",
	Short:       "Give the new packages to everybody (previews first; takes two confirmations)",
	Annotations: mcpTool("finalize_rollout"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftFinalizeRolloutArgs, runMicrosoftFinalizeRollout)
	},
}

func init() {
	addMicrosoftAppFlag(microsoftRolloutCmd, &microsoftRolloutArgs.AppID)
	addMicrosoftFlightFlag(microsoftRolloutCmd, &microsoftRolloutArgs.FlightID)
	addFormatFlag(microsoftRolloutCmd, &microsoftRolloutFormat)

	addMicrosoftAppFlag(microsoftUpdateRolloutCmd, &microsoftUpdateRolloutArgs.AppID)
	addMicrosoftFlightFlag(microsoftUpdateRolloutCmd, &microsoftUpdateRolloutArgs.FlightID)
	microsoftUpdateRolloutCmd.Flags().Float64Var(&microsoftUpdateRolloutArgs.Percentage, "percentage", 0, "share of the people with the app who get the new packages, from 1 to 100")
	addConfirmFlag(microsoftUpdateRolloutCmd, &microsoftUpdateRolloutArgs.Confirm)

	for cmd, args := range map[*cobra.Command]*MicrosoftEndRolloutArgs{
		microsoftHaltRolloutCmd:     &microsoftHaltRolloutArgs,
		microsoftFinalizeRolloutCmd: &microsoftFinalizeRolloutArgs,
	} {
		addMicrosoftAppFlag(cmd, &args.AppID)
		addMicrosoftFlightFlag(cmd, &args.FlightID)
		addConfirmFlag(cmd, &args.Confirm)
	}
	microsoftRolloutCmd.AddCommand(microsoftUpdateRolloutCmd, microsoftHaltRolloutCmd, microsoftFinalizeRolloutCmd)
}
