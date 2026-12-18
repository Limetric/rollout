package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Partner Center keeps everything about a packaged app — listings, media,
// properties, prices and packages — in one submission document. An update
// clones the published submission, changes the clone and commits it.
//
// The document is handled as raw JSON rather than through typed structs: an
// update sends the whole thing back, so a field this code does not know about
// has to survive the round trip.

type microsoftSubmission map[string]any

const (
	microsoftPendingCommit = "PendingCommit"
	microsoftCommitStarted = "CommitStarted"
	microsoftCommitFailed  = "CommitFailed"
	microsoftNotAvailable  = "NotAvailable"
)

var microsoftAppIDPattern = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// resolveMicrosoftAppID validates an app ID, which becomes part of a URL path.
func resolveMicrosoftAppID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", fmt.Errorf("an app ID is required — pass --app with the Store ID that `rollout microsoft apps` shows")
	}
	if guidPattern.MatchString(id) {
		return "", fmt.Errorf("%s is the product ID of an MSI or EXE app — use the commands under `rollout microsoft exe`, or pass the Store ID of a packaged app", id)
	}
	if !microsoftAppIDPattern.MatchString(id) {
		return "", fmt.Errorf("%q is not a Store ID — it looks like 9NBLGGH4R315; `rollout microsoft apps` lists them", id)
	}
	return id, nil
}

func (c *MicrosoftClient) getApplication(ctx context.Context, appID string) (microsoftApplication, error) {
	var app microsoftApplication
	err := c.do(ctx, http.MethodGet, "applications/"+appID, nil, nil, &app)
	if isMicrosoftNotFound(err) {
		return app, fmt.Errorf("no packaged (MSIX) app %s in this account — `rollout microsoft apps` lists them; MSI and EXE apps are under `rollout microsoft exe`: %w", appID, err)
	}
	return app, err
}

// submissionCall sends a request whose response is a whole submission.
func (c *MicrosoftClient) submissionCall(ctx context.Context, method, path string, body any) (microsoftSubmission, error) {
	var raw json.RawMessage
	if err := c.do(ctx, method, path, nil, body, &raw); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return microsoftSubmission{}, nil
	}
	sub, err := decodeMicrosoftSubmission(raw)
	if err != nil {
		return nil, fmt.Errorf("decode the submission: %w", err)
	}
	if packages, ok := sub[microsoftFlightPackagesKey]; ok {
		sub[microsoftPackagesKey] = packages
		delete(sub, microsoftFlightPackagesKey)
	}
	return sub, nil
}

func (c *MicrosoftClient) getSubmission(ctx context.Context, scope microsoftScope, submissionID string) (microsoftSubmission, error) {
	return c.submissionCall(ctx, http.MethodGet, scope.submissionPath(submissionID), nil)
}

// decodeMicrosoftSubmission keeps numbers as written, so that sending a
// submission back does not reformat them.
func decodeMicrosoftSubmission(data []byte) (microsoftSubmission, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var sub microsoftSubmission
	err := dec.Decode(&sub)
	return sub, err
}

func (s microsoftSubmission) clone() (microsoftSubmission, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return decodeMicrosoftSubmission(data)
}

func (s microsoftSubmission) text(key string) string { return jsonText(s[key]) }

func jsonText(v any) string { s, _ := v.(string); return s }

func jsonObject(v any) map[string]any { m, _ := v.(map[string]any); return m }

func jsonList(v any) []any { l, _ := v.([]any); return l }

// locales lists the listing keys as the submission spells them.
func (s microsoftSubmission) locales() []string {
	return slices.Sorted(maps.Keys(jsonObject(s["listings"])))
}

// findLocale matches a locale the way the Store does, ignoring case: Partner
// Center writes en-us where most tools write en-US.
func (s microsoftSubmission) findLocale(locale string) (string, bool) {
	for _, key := range s.locales() {
		if strings.EqualFold(key, strings.TrimSpace(locale)) {
			return key, true
		}
	}
	return "", false
}

// requireLocale is findLocale with an error that names the choices.
func (s microsoftSubmission) requireLocale(locale string) (string, error) {
	if strings.TrimSpace(locale) == "" {
		return "", fmt.Errorf("a locale is required — this app has %s", strings.Join(s.locales(), ", "))
	}
	key, ok := s.findLocale(locale)
	if !ok {
		return "", fmt.Errorf("this app has no %s listing — it has %s; `listing sync --add-locales` can add one", locale, strings.Join(s.locales(), ", "))
	}
	return key, nil
}

func (s microsoftSubmission) baseListing(locale string) map[string]any {
	return jsonObject(jsonObject(jsonObject(s["listings"])[locale])["baseListing"])
}

// --- comparison ---

// microsoftSettableKeys are the submission fields an update sends. Everything
// else in the response is the submission's own identity and state.
var microsoftSettableKeys = []string{
	"applicationCategory", "pricing", "visibility", "targetPublishMode", "targetPublishDate",
	"listings", "hardwarePreferences", "automaticBackupEnabled", "canInstallOnRemovableMedia",
	"isGameDvrEnabled", "gamingOptions", "hasExternalInAppProducts", "meetAccessibilityGuidelines",
	"notesForCertification", "applicationPackages", "packageDeliveryOptions", "enterpriseLicensing",
	"allowMicrosoftDecideAppAvailabilityToFutureDeviceFamilies", "allowTargetFutureDeviceFamilies", "trailers",
}

// microsoftIgnoredKeys are dropped by name at any depth before comparing two
// submissions. Partner Center assigns or ignores all of them, so a difference
// says nothing about what the submission will publish.
var microsoftIgnoredKeys = map[string]bool{
	"id": true, "videoFileId": true,
	"sales": true, "isAdvancedPricingModel": true,
	"packageRolloutStatus": true, "fallbackSubmissionId": true,
	"privacyPolicy": true, "supportContact": true, "websiteUrl": true,
}

// canonical reduces a submission to what it would publish, so that the
// published one, its clone and the draft read back can be compared.
func (s microsoftSubmission) canonical() map[string]any {
	out := map[string]any{}
	for _, key := range microsoftSettableKeys {
		value := s[key]
		if key == microsoftPackagesKey {
			value = canonicalPackages(jsonList(value))
		}
		if key == "targetPublishDate" {
			value = nil
			// The date is a placeholder in every other mode.
			if s.text("targetPublishMode") == "SpecificDate" {
				value = s.text(key)
				if at, err := time.Parse(time.RFC3339, s.text(key)); err == nil {
					value = at.UTC().Format(time.RFC3339)
				}
			}
		}
		if v := canonicalJSON(value); v != nil {
			out[key] = v
		}
	}
	if listings := jsonObject(out["listings"]); listings != nil {
		lower := make(map[string]any, len(listings))
		for locale, listing := range listings {
			lower[strings.ToLower(locale)] = listing
		}
		out["listings"] = lower
	}
	return out
}

// canonicalJSON drops ignored and empty values and settles number and newline
// spelling. It returns nil for a value that is empty.
func canonicalJSON(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, value := range v {
			if microsoftIgnoredKeys[key] {
				continue
			}
			if key == "images" {
				value = imagesByType(jsonList(value))
			}
			// A file that is merely present needs no mention; one waiting to be
			// added or removed does.
			if key == "fileStatus" && (value == "None" || value == "Uploaded") {
				continue
			}
			if value = canonicalJSON(value); value != nil {
				out[key] = value
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		out := make([]any, 0, len(v))
		for _, value := range v {
			if value = canonicalJSON(value); value != nil {
				out = append(out, value)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case string:
		if v = strings.ReplaceAll(v, "\r\n", "\n"); v == "" {
			return nil
		}
		return v
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return v.String()
		}
		return f
	default:
		return v
	}
}

// imagesByType groups a listing's images the way they are shown: order matters
// within a type and not between types. Images being deleted are left out.
func imagesByType(images []any) map[string]any {
	out := map[string]any{}
	for _, item := range images {
		image := jsonObject(item)
		if image == nil || image["fileStatus"] == "PendingDelete" {
			continue
		}
		kind := jsonText(image["imageType"])
		out[kind] = append(jsonList(out[kind]), map[string]any{
			"fileName": image["fileName"], "description": image["description"],
		})
	}
	return out
}

// digest identifies the publishable content of a submission.
func (s microsoftSubmission) digest() (string, error) {
	return jsonDigest(s.canonical())
}

func jsonDigest(canonical map[string]any) (string, error) {
	data, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// submissionDifferences names the fields in which two submissions would publish
// something different, such as listings.en-us.baseListing.description.
func submissionDifferences(a, b microsoftSubmission) []string {
	return jsonDifferences(a.canonical(), b.canonical())
}

// contentDifferences is submissionDifferences without the rollout settings,
// which belong to one submission rather than to the app's content.
func contentDifferences(a, b microsoftSubmission) []string {
	return slices.DeleteFunc(submissionDifferences(a, b), func(path string) bool {
		return path == microsoftRolloutPath || strings.HasPrefix(path, microsoftRolloutPath+".")
	})
}

// jsonDifferences names the paths at which two canonical documents differ.
func jsonDifferences(a, b map[string]any) []string {
	var out []string
	var walk func(path string, a, b any)
	walk = func(path string, a, b any) {
		am, aok := a.(map[string]any)
		bm, bok := b.(map[string]any)
		if (aok || a == nil) && (bok || b == nil) && (aok || bok) {
			keys := map[string]bool{}
			for key := range am {
				keys[key] = true
			}
			for key := range bm {
				keys[key] = true
			}
			for _, key := range slices.Sorted(maps.Keys(keys)) {
				walk(strings.TrimPrefix(path+"."+key, "."), am[key], bm[key])
			}
			return
		}
		// Marshaling sorts map keys, so equal values marshal alike.
		aj, _ := json.Marshal(a)
		bj, _ := json.Marshal(b)
		if !bytes.Equal(aj, bj) {
			out = append(out, path)
		}
	}
	walk("", a, b)
	return out
}

// --- status ---

// microsoftSubmissionStatus is the body of `GET …/status`.
type microsoftSubmissionStatus struct {
	Status        string                 `json:"status"`
	StatusDetails microsoftStatusDetails `json:"statusDetails"`
}

type microsoftStatusDetails struct {
	Errors               []MicrosoftStatusNote          `json:"errors"`
	Warnings             []MicrosoftStatusNote          `json:"warnings"`
	CertificationReports []MicrosoftCertificationReport `json:"certificationReports"`
}

// MicrosoftStatusNote is one problem Partner Center found in a submission.
type MicrosoftStatusNote struct {
	Code    string `json:"code"`
	Details string `json:"details"`
}

// MicrosoftCertificationReport points to the result of a certification run.
type MicrosoftCertificationReport struct {
	Date      string `json:"date"`
	ReportURL string `json:"reportUrl"`
}

func (c *MicrosoftClient) submissionStatus(ctx context.Context, scope microsoftScope, submissionID string) (microsoftSubmissionStatus, error) {
	var status microsoftSubmissionStatus
	err := c.do(ctx, http.MethodGet, scope.submissionPath(submissionID)+"/status", nil, nil, &status)
	return status, err
}

// describeStatusNotes renders problems for an error message.
func describeStatusNotes(notes []MicrosoftStatusNote) string {
	parts := make([]string, 0, len(notes))
	for _, note := range notes {
		parts = append(parts, strings.TrimSpace(note.Code+": "+note.Details))
	}
	if len(parts) == 0 {
		return "Partner Center gave no details"
	}
	return strings.Join(parts, "; ")
}

// microsoftStages sorts Partner Center's statuses into the questions people
// ask: is it being checked, was it refused, is it live?
var microsoftStages = map[string]string{
	"None":                 "draft",
	microsoftPendingCommit: "draft",
	"Canceled":             "canceled",
	microsoftCommitStarted: "pending_certification",
	"PreProcessing":        "pending_certification",
	"Certification":        "pending_certification",
	microsoftCommitFailed:  "rejected",
	"PreProcessingFailed":  "rejected",
	"CertificationFailed":  "rejected",
	"PendingPublication":   "awaiting_publication",
	"Publishing":           "publishing",
	"Release":              "publishing",
	"Published":            "published",
	"PublishFailed":        "publication_failed",
	"ReleaseFailed":        "publication_failed",
}

func microsoftStage(status string) string {
	if stage, ok := microsoftStages[status]; ok {
		return stage
	}
	return "unknown"
}

// MicrosoftPendingSubmission is the submission in progress, which reads report
// next to the published content without opening or changing it.
type MicrosoftPendingSubmission struct {
	SubmissionID string `json:"submission_id"`
	Status       string `json:"status" jsonschema:"the status as Partner Center names it"`
	Stage        string `json:"stage" jsonschema:"draft, pending_certification, rejected, awaiting_publication, publishing, publication_failed, published, canceled or unknown"`
}

// MicrosoftAppState says which submission a read describes.
type MicrosoftAppState struct {
	AppID string `json:"app_id"`
	Name  string `json:"name"`
	MicrosoftFlightRef
	PublishedSubmissionID string                      `json:"published_submission_id,omitempty"`
	Pending               *MicrosoftPendingSubmission `json:"pending_submission,omitempty"`
	// Message says why there is nothing to show.
	Message string `json:"message,omitempty"`
}

func (s MicrosoftAppState) completeness() string {
	if s.Message != "" {
		return s.Message
	}
	if s.Pending != nil {
		return fmt.Sprintf("this is the published version; submission %s is %s and not shown here", s.Pending.SubmissionID, s.Pending.Status)
	}
	return ""
}

// readPublished loads the published submission for a read. The submission is
// nil, with a message in the state, for an app that was never published. Without
// a flight ID it is the app's own submission.
func (c *MicrosoftClient) readPublished(ctx context.Context, appID string, flightID microsoftFlightID) (MicrosoftAppState, microsoftSubmission, error) {
	scope, err := resolveMicrosoftScope(appID, flightID)
	if err != nil {
		return MicrosoftAppState{}, nil, err
	}
	product, err := c.getProduct(ctx, scope)
	if err != nil {
		return MicrosoftAppState{}, nil, err
	}
	state := MicrosoftAppState{AppID: scope.AppID, Name: product.app.PrimaryName, MicrosoftFlightRef: product.flightRef()}
	sub, err := c.readPublishedOf(ctx, product, &state)
	return state, sub, err
}

// readPublishedOf is readPublished for a product that was loaded before. It
// completes the state.
func (c *MicrosoftClient) readPublishedOf(ctx context.Context, product microsoftProduct, state *MicrosoftAppState) (microsoftSubmission, error) {
	scope := product.microsoftScope
	state.PublishedSubmissionID = product.publishedID()
	if id := product.pendingID(); id != "" {
		status, err := c.submissionStatus(ctx, scope, id)
		if err != nil {
			return nil, fmt.Errorf("read the status of submission %s: %w", id, err)
		}
		state.Pending = &MicrosoftPendingSubmission{SubmissionID: id, Status: status.Status, Stage: microsoftStage(status.Status)}
	}
	if state.PublishedSubmissionID == "" {
		state.Message = "this " + scope.noun() + " has no published version yet"
		return nil, nil
	}
	sub, err := c.getSubmission(ctx, scope, state.PublishedSubmissionID)
	if err != nil {
		return nil, fmt.Errorf("read published submission %s: %w", state.PublishedSubmissionID, err)
	}
	return sub, nil
}

// microsoftBase is the published state a write starts from.
type microsoftBase struct {
	microsoftProduct
	sub microsoftSubmission
	// halted holds the positions of the packages whose rollout was halted. They
	// are still part of the submission, but customers do not get them.
	halted []int
	// replaced holds the packages that a halted rollout was to replace. Customers
	// still get them, although the submission does not list them.
	replaced []MicrosoftPackage
}

// writableBase loads the published submission and refuses an app or flight that
// cannot take a new one.
func (c *MicrosoftClient) writableBase(ctx context.Context, scope microsoftScope) (*microsoftBase, error) {
	product, err := c.getProduct(ctx, scope)
	if err != nil {
		return nil, err
	}
	if id := product.pendingID(); id != "" {
		status := "in progress"
		if s, err := c.submissionStatus(ctx, scope, id); err == nil && s.Status != "" {
			status = "in progress (" + s.Status + ")"
		}
		return nil, fmt.Errorf("submission %s is already %s, and the %s can have only one — wait for it to finish, or delete it in Partner Center", id, status, scope.noun())
	}
	published := product.publishedID()
	if err := c.loadAudience(ctx, &product); err != nil {
		return nil, err
	}
	if published == "" && scope.FlightID != "" {
		// A new flight starts empty, and its first submission goes through the
		// API like any other.
		return &microsoftBase{microsoftProduct: product, sub: microsoftSubmission{"targetPublishMode": "Immediate"}}, nil
	}
	if published == "" {
		return nil, errors.New("this app has no published version to update — complete its first submission in Partner Center")
	}
	sub, err := c.getSubmission(ctx, scope, published)
	if err != nil {
		return nil, fmt.Errorf("read published submission %s: %w", published, err)
	}
	if scope.FlightID == "" {
		if err := sub.requireComplete(published); err != nil {
			return nil, err
		}
	}
	base := &microsoftBase{microsoftProduct: product, sub: sub}
	switch stage := sub.rollout().stage(); stage {
	case "none", "finalized":
	case "halted":
		if base.halted, base.replaced, err = c.haltedPackages(ctx, scope, sub); err != nil {
			return nil, err
		}
	case "in_progress":
		return nil, fmt.Errorf("a gradual package rollout is in progress, and the %s takes no update until it is over — `rollout microsoft rollout finalize %s` gives the new packages to everybody, and `rollout microsoft rollout halt %s` stops handing them out", scope.noun(), scope.flags(), scope.flags())
	default:
		return nil, fmt.Errorf("the published submission has a gradual package rollout in the state %q, which an update would cut short — look at it in Partner Center first", sub.rollout().Status)
	}
	return base, nil
}

// requireComplete refuses an app submission that an update cannot be built on.
// A flight's has neither listings nor a price.
func (s microsoftSubmission) requireComplete(id string) error {
	if len(s.locales()) == 0 {
		return fmt.Errorf("published submission %s came back without listings — refusing to build an update on it", id)
	}
	// An update has to send the price along. The API reports the current kind of
	// Partner Center pricing as "Base", refuses that value in an update, and
	// makes the app free when it is missing, so there is no safe way through:
	// https://github.com/microsoft/msstore-cli/issues/195
	if price := jsonText(jsonObject(s["pricing"])["priceId"]); price == "" || price == "Base" {
		return errors.New("the app's price was set with Partner Center's current pricing, which the API can neither read nor keep — any update through it would be refused or change the price, so make this change in Partner Center")
	}
	return nil
}

// haltedPackages compares a halted rollout with the submission before it. It
// finds the positions of the packages that the rollout brought, and the earlier
// packages that it left out.
func (c *MicrosoftClient) haltedPackages(ctx context.Context, scope microsoftScope, sub microsoftSubmission) (halted []int, replaced []MicrosoftPackage, err error) {
	fallback := sub.rollout().Fallback
	var before []MicrosoftPackage
	if fallback != "" && fallback != "0" {
		earlier, err := c.getSubmission(ctx, scope, fallback)
		if err != nil {
			return nil, nil, fmt.Errorf("read submission %s, which customers get since the last package rollout was halted: %w", fallback, err)
		}
		before = earlier.packages()
	}
	has := func(list []MicrosoftPackage, pkg MicrosoftPackage) bool {
		return slices.ContainsFunc(list, func(other MicrosoftPackage) bool {
			return other.FileName == pkg.FileName && other.Version == pkg.Version && other.Architecture == pkg.Architecture
		})
	}
	after := sub.packages()
	for _, pkg := range after {
		if !has(before, pkg) {
			halted = append(halted, pkg.Position)
		}
	}
	for _, pkg := range before {
		if !has(after, pkg) {
			replaced = append(replaced, pkg)
		}
	}
	return halted, replaced, nil
}

// accepts refuses edits that would do more than they say. A submission created
// after a halted rollout starts with the packages that were halted, so one that
// does not deal with the packages would hand them out again, and stop offering
// the ones they were to replace.
func (b *microsoftBase) accepts(edits microsoftEdits) error {
	if edits.Packages == nil && len(b.halted) > 0 {
		return errors.New("the last package rollout was halted, and the published submission still holds its packages — any update would give them to customers again; first replace them with `rollout microsoft packages upload`, or remove them with `rollout microsoft packages delete`")
	}
	if edits.Packages == nil && len(b.replaced) > 0 {
		return errors.New("the last package rollout was halted, and the published submission lacks packages that customers still get — any update would stop offering them; first add them again with `rollout microsoft packages upload`")
	}
	return nil
}

// --- effects ---

// marketCodes returns the markets with their own setting, split into those the
// app is not sold in and those with their own price.
func (s microsoftSubmission) marketCodes() (excluded, ownPrice []string) {
	for market, tier := range jsonObject(jsonObject(s["pricing"])["marketSpecificPricings"]) {
		switch tier {
		case microsoftNotAvailable:
			excluded = append(excluded, market)
		case "Base":
		default:
			ownPrice = append(ownPrice, market)
		}
	}
	sort.Strings(excluded)
	sort.Strings(ownPrice)
	return excluded, ownPrice
}

// describeEffects says who will see the submission after it was edited, and when.
func (b *microsoftBase) describeEffects(after microsoftSubmission, now time.Time) string {
	if b.FlightID == "" {
		return after.describeEffects(now)
	}
	return fmt.Sprintf("Audience: %s\nPublication: %s", b.audience(), after.publication(now))
}

// describeEffects is for an app submission, which says where it is sold.
func (s microsoftSubmission) describeEffects(now time.Time) string {
	excluded, ownPrice := s.marketCodes()
	markets := "every market"
	if jsonObject(s["pricing"])["priceId"] == microsoftNotAvailable {
		markets = "no market by default"
		if len(ownPrice) > 0 {
			markets = "only " + strings.Join(ownPrice, ", ")
		}
	} else if len(excluded) > 0 {
		markets = "every market except " + strings.Join(excluded, ", ")
	}
	return fmt.Sprintf("Markets: %s\nVisibility: %s\nPublication: %s", markets, s.text("visibility"), s.publication(now))
}

// publication says when a submission goes live.
func (s microsoftSubmission) publication(now time.Time) string {
	timing := "goes live as soon as it passes certification"
	switch mode := s.text("targetPublishMode"); mode {
	case "Immediate":
	case "Manual":
		timing = "waits after certification until you publish it in Partner Center"
	case "SpecificDate":
		timing = "goes live at " + s.text("targetPublishDate") + " or after certification, whichever is later"
		if at, err := time.Parse(time.RFC3339, s.text("targetPublishDate")); err == nil && !at.After(now) {
			timing = "goes live as soon as it passes certification (its publication date has passed)"
		}
	default:
		timing = fmt.Sprintf("goes live according to publish mode %q", mode)
	}
	return timing
}
