package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// How a confirmed Microsoft Store write is applied: clone the published
// submission, edit the clone, upload new files, read it all back, commit once.
// Any failure before the commit deletes the clone, and only the clone.

// dispatchMicrosoftSubmission is the route for packaged-app submissions.
const dispatchMicrosoftSubmission = "submission"

// microsoftPayload is the staged intent: the edits, and the published state the
// preview described. It holds no draft, because none exists yet.
type microsoftPayload struct {
	microsoftAccount
	microsoftScope
	// Flights are all of the app's, for a write to one of them.
	Flights []microsoftFlight `json:"flights,omitempty"`
	// BaseID and BaseDigest identify the published submission and its content.
	// BaseID is empty for the first submission of a flight.
	BaseID     string         `json:"base_submission_id"`
	BaseDigest string         `json:"base_digest"`
	Edits      microsoftEdits `json:"edits"`
}

// microsoftAccount binds a staged write to the sign-in it was previewed with.
type microsoftAccount struct {
	TenantID string `json:"tenant_id"`
	ClientID string `json:"client_id"`
}

func (c *MicrosoftClient) account() microsoftAccount {
	return microsoftAccount{TenantID: c.cfg.TenantID, ClientID: c.cfg.ClientID}
}

const microsoftStale = " — nothing was changed; run the command again for a fresh preview"

func (c *MicrosoftClient) checkAccount(staged microsoftAccount) error {
	if !strings.EqualFold(staged.TenantID, c.cfg.TenantID) || !strings.EqualFold(staged.ClientID, c.cfg.ClientID) {
		return errors.New("this was previewed with a different Partner Center sign-in" + microsoftStale)
	}
	return nil
}

// packagedTarget is the published version of a packaged app, as something to
// edit.
func (c *MicrosoftClient) packagedTarget(ctx context.Context, tool, appID string) openTarget {
	return func() (*microsoftTarget, error) {
		appID, err := resolveMicrosoftAppID(appID)
		if err != nil {
			return nil, err
		}
		base, err := c.writableBase(ctx, microsoftScope{AppID: appID})
		if err != nil {
			return nil, toolError(tool, err)
		}
		return &microsoftTarget{
			schema: packagedSchema, sub: base.sub, matches: MicrosoftImage.holds,
			preview: func(tool, heading string, edits microsoftEdits, warnings []string, scopedDelete bool) (WriteResult, error) {
				return c.previewMicrosoftWrite(tool, heading, base, edits, warnings, scopedDelete)
			},
		}, nil
	}
}

// previewMicrosoftWrite stages edits, or reports that there is nothing to do.
func (c *MicrosoftClient) previewMicrosoftWrite(tool, heading string, base *microsoftBase, edits microsoftEdits, warnings []string, scopedDelete bool) (WriteResult, error) {
	if err := base.accepts(edits); err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	after, err := base.sub.clone()
	if err != nil {
		return WriteResult{}, err
	}
	if err := edits.apply(after); err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	if len(contentDifferences(base.sub, after)) == 0 {
		return WriteResult{Detail: "the published version already matches — nothing to do"}, nil
	}
	digest, err := base.sub.digest()
	if err != nil {
		return WriteResult{}, err
	}
	payload, err := json.Marshal(microsoftPayload{
		microsoftAccount: c.account(), microsoftScope: base.microsoftScope, Flights: base.flights,
		BaseID: base.publishedID(), BaseDigest: digest, Edits: edits,
	})
	if err != nil {
		return WriteResult{}, fmt.Errorf("encode the staged %s payload: %w", tool, err)
	}

	var summary strings.Builder
	fmt.Fprintf(&summary, "%s of %s:", heading, base.name())
	for _, line := range edits.describeEdits(packagedSchema, base.sub, after) {
		fmt.Fprintf(&summary, "\n  %s", line)
	}
	for _, warning := range warnings {
		fmt.Fprintf(&summary, "\n  warning: %s", warning)
	}
	summary.WriteString("\n" + base.describeEffects(after, time.Now()))

	note := "Confirming creates a new submission from the published one, makes these changes, and sends it to certification. Everything else stays as published."
	if base.publishedID() == "" {
		note = "Confirming creates the first submission of this flight and sends it to certification."
	}
	p, err := stageWrite(pendingWrite{
		Platform: microsoftPlatformName, Tool: tool, PackageName: base.AppID,
		Summary: summary.String(), Dispatch: dispatchMicrosoftSubmission, Payload: payload,
		ApplyNote:    note,
		ScopedDelete: scopedDelete,
		// Taking away a lot of media needs two confirmations whichever command
		// does it: the Store may hold the only copy. So do packages that reach
		// every customer at once, because nothing takes them back, and an app that
		// becomes free.
		RequiresDouble: edits.dropsMedia(base.sub) || edits.Packages.reachesEveryone() || edits.Packages.withdraws(base) > 1 ||
			edits.Prices.makesFree(),
		RolloutFraction: edits.Packages.fraction(),
	})
	if err != nil {
		return WriteResult{}, err
	}
	return previewResult(p), nil
}

func (c *MicrosoftClient) platformName() string { return microsoftPlatformName }

// applyMutation applies a confirmed write.
func (c *MicrosoftClient) applyMutation(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	switch p.Dispatch {
	case dispatchMicrosoftSubmission:
		return applyStaged(ctx, p, c.applySubmission)
	case dispatchMicrosoftRollout:
		return applyStaged(ctx, p, c.applyRollout)
	case dispatchMicrosoftFlight:
		return applyStaged(ctx, p, c.applyFlight)
	case dispatchExeDraft:
		return applyStaged(ctx, p, c.applyExeDraft)
	case dispatchExePackage:
		return applyStaged(ctx, p, c.applyExePackage)
	case dispatchExeSubmit:
		return applyStaged(ctx, p, c.applyExeSubmit)
	default:
		return nil, fmt.Errorf("unknown Microsoft Store operation %q — it was staged by another version of rollout; run the command again", p.Dispatch)
	}
}

func applyStaged[P any](ctx context.Context, p *PendingMutation, apply func(context.Context, P) (*applyOutcome, error)) (*applyOutcome, error) {
	var payload P
	d := json.NewDecoder(bytes.NewReader(p.Payload))
	// A newer version may have staged a change that this one does not know.
	// Leaving it out would send off something else than was previewed.
	d.DisallowUnknownFields()
	if err := d.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode the staged write: %w — it may have been staged by another version of rollout; run the command again", err)
	}
	return apply(ctx, payload)
}

func (c *MicrosoftClient) applySubmission(ctx context.Context, payload microsoftPayload) (*applyOutcome, error) {
	if err := c.checkAccount(payload.microsoftAccount); err != nil {
		return nil, err
	}
	base, err := c.writableBase(ctx, payload.microsoftScope)
	if err != nil {
		return nil, err
	}
	digest, err := base.sub.digest()
	if err != nil {
		return nil, err
	}
	if base.publishedID() != payload.BaseID || digest != payload.BaseDigest {
		return nil, errors.New("the published version changed since the preview" + microsoftStale)
	}
	if err := base.checkAudience(payload.Flights); err != nil {
		return nil, fmt.Errorf("%w%s", err, microsoftStale)
	}
	if err := base.accepts(payload.Edits); err != nil {
		return nil, err
	}
	if err := c.checkPrices(ctx, base, payload.Edits.Prices); err != nil {
		return nil, err
	}

	// Files are packed first: a missing or changed one is the likeliest
	// failure, and at this point there is no draft to clean up.
	var archive string
	if files := payload.Edits.files(); len(files) > 0 {
		if archive, err = packMicrosoftFiles(files); err != nil {
			return nil, err
		}
		defer os.Remove(archive)
	}

	draft, err := c.createSubmission(ctx, payload.microsoftScope)
	if err != nil {
		return nil, err
	}
	draftID := draft.text("id")
	outcome := &applyOutcome{EditID: draftID}

	if err := c.prepareDraft(ctx, payload, base.sub, draft, archive); err != nil {
		return outcome, c.discardDraft(ctx, payload.microsoftScope, draftID, err)
	}
	// Uploading, and finding out about a lost answer, can take long enough for
	// somebody to change the flights.
	committed, err := c.commitSubmission(ctx, payload.microsoftScope, draftID, func() error {
		if err := c.loadAudience(ctx, &base.microsoftProduct); err != nil {
			return err
		}
		return base.checkAudience(payload.Flights)
	})
	switch {
	case err != nil && committed:
		return outcome, fmt.Errorf("%w — do not repeat the change until `rollout microsoft submission status %s` shows what became of submission %s", err, payload.flags(), draftID)
	case err != nil:
		return outcome, c.discardDraft(ctx, payload.microsoftScope, draftID, err)
	}
	status := c.awaitProcessing(ctx, payload.microsoftScope, draftID)
	if status.Status == microsoftCommitFailed {
		return outcome, c.discardDraft(ctx, payload.microsoftScope, draftID,
			fmt.Errorf("the submission was refused: %s", describeStatusNotes(status.StatusDetails.Errors)))
	}
	followUp := fmt.Sprintf("follow it with `rollout microsoft submission status %s`", payload.flags())
	switch microsoftStage(status.Status) {
	case "rejected", "publication_failed", "canceled":
		return outcome, fmt.Errorf("submission %s was sent but ended as %s: %s — %s", draftID, status.Status, describeStatusNotes(status.StatusDetails.Errors), followUp)
	case "draft", "unknown":
		outcome.Detail = fmt.Sprintf("Submission %s was committed and Partner Center is still checking it — %s.", draftID, followUp)
	default:
		outcome.Detail = fmt.Sprintf("Submission %s was sent to Partner Center, which reports %s — %s.", draftID, status.Status, followUp)
	}
	return outcome, nil
}

// createSubmission clones the published submission into a new draft.
func (c *MicrosoftClient) createSubmission(ctx context.Context, scope microsoftScope) (microsoftSubmission, error) {
	draft, err := c.submissionCall(ctx, http.MethodPost, scope.path()+"/submissions", nil)
	if err != nil {
		if ambiguousMicrosoftError(err) {
			// The draft may exist, but nothing proves that one found now is
			// this call's, so it is not touched.
			return nil, fmt.Errorf("create a submission: %w — the request may still have worked; if `rollout microsoft submission status %s` shows a draft you did not start, delete it in Partner Center", err, scope.flags())
		}
		return nil, fmt.Errorf("create a submission: %w", err)
	}
	if draft.text("id") == "" {
		return nil, fmt.Errorf("a submission was created but the answer does not say which — look for a draft in Partner Center and delete it before trying again")
	}
	return draft, nil
}

// prepareDraft takes a fresh clone to the point where it can be committed.
func (c *MicrosoftClient) prepareDraft(ctx context.Context, payload microsoftPayload, base, draft microsoftSubmission, archive string) error {
	if payload.BaseID == "" {
		// Nothing says what the first submission of a flight starts with. The
		// edits name every package it keeps, which leaves the publication time.
		draft["targetPublishMode"] = base["targetPublishMode"]
	} else if diff := contentDifferences(base, draft); len(diff) > 0 {
		return fmt.Errorf("the new submission is not a copy of the published one; it differs in %s", listSome(diff))
	}
	if err := payload.Edits.apply(draft); err != nil {
		return err
	}
	body := payload.updateBody(draft)
	path := payload.submissionPath(draft.text("id"))
	if _, err := c.submissionCall(ctx, http.MethodPut, path, payload.wire(body)); err != nil {
		return fmt.Errorf("update the submission: %w", err)
	}
	if archive != "" {
		if err := c.uploadArchive(ctx, draft.text("fileUploadUrl"), archive); err != nil {
			return err
		}
	}
	// Committing is final, so what will be committed is read back in full
	// rather than assumed from the update's success.
	saved, err := c.submissionCall(ctx, http.MethodGet, path, nil)
	if err != nil {
		return fmt.Errorf("read the submission back: %w", err)
	}
	if status := saved.text("status"); status != microsoftPendingCommit {
		return fmt.Errorf("the submission is %s instead of a draft", status)
	}
	if diff := submissionDifferences(body, payload.updateBody(saved)); len(diff) > 0 {
		return fmt.Errorf("the submission was not saved as sent; it differs in %s", listSome(diff))
	}
	return nil
}

func listSome(items []string) string {
	const most = 5
	if len(items) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(items[:most], ", "), len(items)-most)
	}
	return strings.Join(items, ", ")
}

// discardDraft deletes a submission this process created, after cause. It runs
// even when the caller's context is what ended the write. A submission that is
// not a draft anymore is left alone: someone sent it off in Partner Center.
func (c *MicrosoftClient) discardDraft(ctx context.Context, scope microsoftScope, submissionID string, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	status, err := c.submissionStatus(ctx, scope, submissionID)
	if err == nil && status.Status != microsoftPendingCommit && status.Status != microsoftCommitFailed {
		return fmt.Errorf("%w — submission %s is now %s, so it was left alone; check it in Partner Center", cause, submissionID, status.Status)
	}
	if err == nil {
		err = c.do(ctx, http.MethodDelete, scope.submissionPath(submissionID), nil, nil, nil)
	}
	if err == nil || isMicrosoftNotFound(err) {
		return fmt.Errorf("%w — nothing was published, and the draft was deleted", cause)
	}
	return fmt.Errorf("%w — nothing was published, but draft %s could not be deleted (%v); delete it in Partner Center before trying again", cause, submissionID, err)
}

// ambiguousMicrosoftError reports whether a failed write may have taken effect
// anyway. A refusal did not, and neither did a request that was never sent for
// want of a token.
func ambiguousMicrosoftError(err error) bool {
	var authErr *microsoftAuthError
	if errors.As(err, &authErr) {
		return false
	}
	var apiErr *microsoftAPIError
	if errors.As(err, &apiErr) {
		return !apiErr.isClientError() || apiErr.Status == http.StatusRequestTimeout
	}
	return true
}

// Polling intervals, replaced in tests.
var (
	microsoftPollInterval = 3 * time.Second
	microsoftPollAttempts = 10
	// microsoftSettleTimeout bounds finding out what became of a request whose
	// answer was lost, which goes on after the caller has given up.
	microsoftSettleTimeout = time.Minute
)

// commitSubmission commits a draft once. When the answer gets lost, the
// submission's own status settles whether the commit happened, and only a draft
// that is demonstrably still one is committed again. check runs right before
// each attempt, and an error from it stops the commit.
//
// committed is true when the commit happened or may have. Together with an
// error it means the latter, and the draft has to be left alone.
func (c *MicrosoftClient) commitSubmission(ctx context.Context, scope microsoftScope, submissionID string, check func() error) (committed bool, err error) {
	for attempt := 1; ; attempt++ {
		if err := check(); err != nil {
			return false, err
		}
		err = c.do(ctx, http.MethodPost, scope.submissionPath(submissionID)+"/commit", nil, nil, nil)
		if err == nil {
			return true, nil
		}
		if attempt == 1 && !ambiguousMicrosoftError(err) {
			return false, fmt.Errorf("commit the submission: %w", err)
		}
		// Finding out must not depend on a context that may be what cut the
		// commit short.
		status, known := c.settledStatus(context.WithoutCancel(ctx), scope, submissionID)
		switch {
		case known && status != microsoftPendingCommit:
			return true, nil
		case !known || attempt == 2 || ctx.Err() != nil:
			return true, fmt.Errorf("the answer to the commit was lost, so whether submission %s was sent to certification is unknown: %w", submissionID, err)
		}
	}
}

// settledStatus watches a submission for a while, returning early once it is no
// longer a draft. known is false when its status could not be read at the end.
func (c *MicrosoftClient) settledStatus(ctx context.Context, scope microsoftScope, submissionID string) (status string, known bool) {
	ctx, cancel := context.WithTimeout(ctx, microsoftSettleTimeout)
	defer cancel()
	for range microsoftPollAttempts {
		if !sleepFor(ctx, microsoftPollInterval) {
			return "", false
		}
		s, err := c.submissionStatus(ctx, scope, submissionID)
		status, known = s.Status, err == nil && s.Status != ""
		if known && status != microsoftPendingCommit {
			return status, true
		}
	}
	return status, known
}

// awaitProcessing watches a committed submission until Partner Center has
// accepted or refused its content, and returns the last status it saw. That
// check can take longer than a caller wants to wait, so running out of time is
// not a failure.
func (c *MicrosoftClient) awaitProcessing(ctx context.Context, scope microsoftScope, submissionID string) microsoftSubmissionStatus {
	last := microsoftSubmissionStatus{Status: microsoftCommitStarted}
	for range microsoftPollAttempts {
		if !sleepFor(ctx, microsoftPollInterval) {
			break
		}
		status, err := c.submissionStatus(ctx, scope, submissionID)
		if err != nil || status.Status == "" {
			break
		}
		last = status
		if status.Status != microsoftPendingCommit && status.Status != microsoftCommitStarted {
			break
		}
	}
	return last
}

// sleepFor waits, and reports false when the context ended first.
func sleepFor(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}
