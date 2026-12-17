package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// MSI and EXE apps have an API of their own. It shows and changes one shared
// draft, the same one Partner Center edits: there is no way to read the
// published version, to discard the draft, or to learn who changed it. A write
// here therefore changes the draft and stops, and sending the draft to
// certification is a command of its own.

const microsoftExePath = "/submission/v1/product/"

// resolveExeAppID validates a product ID, which becomes part of a URL path.
func resolveExeAppID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("an app ID is required — pass --app with the product ID from the app's address in Partner Center")
	}
	if !guidPattern.MatchString(id) {
		return "", fmt.Errorf("%q is not the product ID of an MSI or EXE app, which looks like 12345678-1234-1234-1234-123456789012 — copy it from the app's address in Partner Center; packaged apps use the commands without `exe`", id)
	}
	return strings.ToLower(id), nil
}

// ExeNote is one problem or warning Partner Center reports.
type ExeNote struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Target is the part of the draft it is about, such as listings.
	Target string `json:"target,omitempty"`
}

func (n ExeNote) isWarning() bool { return strings.EqualFold(n.Code, "warning") }

// exeProblems renders the notes that are not mere warnings.
func exeProblems(notes []ExeNote) string {
	var parts []string
	for _, note := range notes {
		if note.isWarning() {
			continue
		}
		text := note.Message
		if text == "" {
			text = note.Code
		}
		if note.Target != "" {
			text = note.Target + ": " + text
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "; ")
}

// exeEnvelope is the body of every response.
type exeEnvelope struct {
	IsSuccess    *bool           `json:"isSuccess"`
	Errors       []ExeNote       `json:"errors"`
	ResponseData json.RawMessage `json:"responseData"`
}

// signedQueryPattern finds the query of an address inside a text.
var signedQueryPattern = regexp.MustCompile(`(https?://[^\s"'<>?]+)\?[^\s"'<>]*`)

// withoutSignatures drops the query of every address in a text. Assets and
// uploads are addressed by signed storage URLs, which must not end up in an
// error, a preview or the audit log.
func withoutSignatures(text string) string { return signedQueryPattern.ReplaceAllString(text, "$1") }

func newExeError(resp *http.Response, envelope exeEnvelope, body []byte) error {
	out := &microsoftAPIError{Status: resp.StatusCode, CorrelationID: resp.Header.Get("X-Correlation-ID"), exe: true}
	if out.Message = exeProblems(envelope.Errors); out.Message != "" {
		out.Code = envelope.Errors[slices.IndexFunc(envelope.Errors, func(n ExeNote) bool { return !n.isWarning() })].Code
	} else {
		var plain *microsoftAPIError
		if errors.As(parseMicrosoftAPIError(resp, body), &plain) {
			out.Code, out.Message = plain.Code, plain.Message
		}
	}
	out.Message = withoutSignatures(out.Message)
	return out
}

// exeCall issues one request to the MSI/EXE API and decodes its responseData
// into out. path is relative to the product.
func (c *MicrosoftClient) exeCall(ctx context.Context, method, appID, path string, body, out any) ([]ExeNote, error) {
	if err := c.cfg.validateExe(); err != nil {
		return nil, err
	}
	call := microsoftCall{
		client: c.exe, method: method, url: c.cfg.ExeBaseURL + microsoftExePath + appID + path,
		headers: map[string]string{"X-Seller-Account-Id": c.cfg.SellerID},
		parseError: func(resp *http.Response, body []byte) error {
			var envelope exeEnvelope
			_ = json.Unmarshal(body, &envelope)
			return newExeError(resp, envelope, body)
		},
	}
	var envelope exeEnvelope
	call.checkBody = func(resp *http.Response, body []byte) error {
		envelope = exeEnvelope{}
		if err := json.Unmarshal(body, &envelope); err != nil || envelope.IsSuccess == nil {
			return fmt.Errorf("unexpected answer from %s: it is not in the form Microsoft documents", call.url)
		}
		if !*envelope.IsSuccess {
			return newExeError(resp, envelope, body)
		}
		return nil
	}
	if _, err := call.send(ctx, body); err != nil {
		if isMicrosoftNotFound(err) && !strings.HasPrefix(path, "/submission/") {
			return nil, fmt.Errorf("no MSI or EXE app %s in the account with seller ID %s: %w", appID, c.cfg.SellerID, err)
		}
		return nil, err
	}
	if out != nil && len(envelope.ResponseData) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(envelope.ResponseData)))
		dec.UseNumber()
		if err := dec.Decode(out); err != nil {
			return nil, fmt.Errorf("decode %s response: %w", call.url, err)
		}
	}
	return envelope.Errors, nil
}

// --- status ---

// exeStatus is whether the draft could be submitted as it is.
type exeStatus struct {
	IsReady bool `json:"isReady"`
	// SubmissionID is the submission the API considers in progress. submission
	// says how it is doing, and active whether it really still is.
	SubmissionID string `json:"ongoingSubmissionId"`
	submission   exeSubmissionStatus
	active       bool
	notes        []ExeNote
}

func (c *MicrosoftClient) exeStatus(ctx context.Context, appID string) (exeStatus, error) {
	var status exeStatus
	notes, err := c.exeCall(ctx, http.MethodGet, appID, "/status", nil, &status)
	if err != nil {
		return status, fmt.Errorf("read the status of the draft: %w", err)
	}
	status.notes = notes
	if status.SubmissionID == "" {
		return status, nil
	}
	if status.submission, err = c.exeSubmissionStatus(ctx, appID, status.SubmissionID); err != nil {
		return status, fmt.Errorf("read the status of submission %s: %w", status.SubmissionID, err)
	}
	stage := status.submission.stage()
	status.active = stage != "published" && stage != "failed"
	return status, nil
}

var exeSubmissionIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

type exeSubmissionStatus struct {
	PublishingStatus string `json:"publishingStatus"`
	HasFailed        bool   `json:"hasFailed"`
	notes            []ExeNote
}

func (c *MicrosoftClient) exeSubmissionStatus(ctx context.Context, appID, submissionID string) (exeSubmissionStatus, error) {
	var status exeSubmissionStatus
	if !exeSubmissionIDPattern.MatchString(submissionID) {
		return status, fmt.Errorf("%q is not a submission ID", submissionID)
	}
	notes, err := c.exeCall(ctx, http.MethodGet, appID, "/submission/"+submissionID+"/status", nil, &status)
	status.notes = notes
	return status, err
}

// stage sorts the API's few statuses. It does not say whether a submission in
// progress is being certified or already being published.
func (s exeSubmissionStatus) stage() string {
	switch strings.ToUpper(s.PublishingStatus) {
	case "INPROGRESS":
		return "in_progress"
	case "PUBLISHED":
		return "published"
	case "FAILED":
		if s.HasFailed {
			return "failed"
		}
		return "retrying"
	}
	return "unknown"
}

// exePollAttempts is how often a draft that is still being processed is looked
// at, microsoftPollInterval apart.
var exePollAttempts = 20

// awaitExeReady waits for Partner Center to finish processing the draft. It
// stops early at a submission in progress and at a reported problem, since
// neither goes away by waiting. Running out of time is not an error.
func (c *MicrosoftClient) awaitExeReady(ctx context.Context, appID string) (exeStatus, error) {
	for attempt := 1; ; attempt++ {
		status, err := c.exeStatus(ctx, appID)
		if err != nil || status.active || status.IsReady || exeProblems(status.notes) != "" || attempt >= exePollAttempts {
			return status, err
		}
		if !sleepFor(ctx, microsoftPollInterval) {
			return status, ctx.Err()
		}
	}
}

// requireExeReady refuses a draft that cannot take a change or be submitted.
func (c *MicrosoftClient) requireExeReady(ctx context.Context, appID string) error {
	status, err := c.awaitExeReady(ctx, appID)
	if err != nil {
		return err
	}
	if status.active {
		return fmt.Errorf("submission %s is still in progress (%s), and the draft cannot be changed or submitted until it is through", status.SubmissionID, status.submission.PublishingStatus)
	}
	if status.IsReady {
		return nil
	}
	if problems := withoutSignatures(exeProblems(status.notes)); problems != "" {
		return fmt.Errorf("the draft is incomplete, and Partner Center takes no change through the API until this is fixed there: %s", problems)
	}
	return errors.New("the draft is not ready — Partner Center is still processing it, or something is missing that it does not name; look at the app in Partner Center, or try again in a few minutes")
}

// --- the draft ---

// The kinds of images, named as for packaged apps so that one directory can
// serve both. The API has a single list for logos and tells them apart by shape.
const (
	exeScreenshot  = "Screenshot"
	exeSquareLogo  = "StoreLogoSquare"
	exePosterLogo  = "StoreLogo9x16"
	exeUnknownLogo = "StoreLogo"
	maxExeLogos    = 2
)

// Microsoft documents how many images of each kind there can be, and for logos
// their proportions:
// https://learn.microsoft.com/en-us/windows/apps/publish/publish-your-app/msi/screenshots-and-images
var exeImageRules = []microsoftImageRule{
	{kind: exeScreenshot, count: 10},
	{kind: exeSquareLogo, ratio: [2]int{1, 1}, count: 1, required: true},
	{kind: exePosterLogo, ratio: [2]int{2, 3}, count: 1},
}

// exeListingFields are the listing texts, with the limits from
// https://learn.microsoft.com/en-us/windows/apps/publish/store-submission-api
var exeListingFields = []microsoftListingField{
	{Name: "description", Key: "description", Limit: 10000, Required: requiredByStore},
	{Name: "short_description", Key: "shortDescription", Limit: 1000},
	{Name: "release_notes", Key: "whatsNew", Limit: 1500},
	{Name: "features", Key: "productFeatures", List: true, Limit: 200, Items: 20},
	{Name: "keywords", Key: "searchTerms", List: true, Limit: 30, Items: 7, Words: 21},
	{Name: "sort_title", Key: "sortTitle"},
	{Name: "developed_by", Key: "developedBy", Limit: 255},
	{Name: "copyright", Key: "copyright", Limit: 200},
	{Name: "license_terms", Key: "additionalLicenseTerms", Limit: 10000, Required: requiredByStore},
	{Name: "contact_info", Key: "contactInfo", Limit: 200},
}

// exeModuleKeys are the app-level fields by module. A slash leads into the
// nested object.
var exeModuleKeys = map[string][]string{
	"properties": {
		"category", "subcategory", "website", "supportContactInfo", "isPrivacyPolicyRequired", "privacyPolicyUrl",
		"certificationNotes", "isSystemFeatureRequired", "systemRequirementDetails",
		"productDeclarations/dependsOnDriversOrNT", "productDeclarations/accessibilitySupport", "productDeclarations/penAndInkSupport",
	},
	"availability": {"markets", "discoverability", "enableInFutureMarkets", "pricing", "freeTrial"},
}

// exeDetailFields are the app-level fields a write can change.
var exeDetailFields = []microsoftDetailField{
	{"category", "properties/category"},
	{"subcategory", "properties/subcategory"},
	{"website", "properties/website"},
	{"support_contact", "properties/supportContactInfo"},
	{"privacy_policy_required", "properties/isPrivacyPolicyRequired"},
	{"privacy_policy_url", "properties/privacyPolicyUrl"},
	{"certification_notes", "properties/certificationNotes"},
	{"depends_on_drivers", "properties/productDeclarations/dependsOnDriversOrNT"},
	{"accessibility_tested", "properties/productDeclarations/accessibilitySupport"},
	{"pen_and_ink", "properties/productDeclarations/penAndInkSupport"},
	{"required_hardware and recommended_hardware", exeHardwareKey},
	{"discoverability", "availability/discoverability"},
	{"future_markets", "availability/enableInFutureMarkets"},
	{"markets", exeMarketsKey},
}

const (
	exeMarketsKey  = "availability/markets"
	exeHardwareKey = "properties/isSystemFeatureRequired"
)

const elsewhereExe = "can only be changed in Partner Center for MSI and EXE apps"

var exeSchema = &microsoftSchema{
	fields: exeListingFields, details: exeDetailFields, images: exeImageRules,
	elsewhere: map[string]string{
		"title": elsewhereExe, "minimum_hardware": elsewhereExe, "recommended_hardware": elsewhereExe,
		"website":         "belongs to the app, not to a listing — use `rollout microsoft exe details set`",
		"support_contact": "belongs to the app, not to a listing — use `rollout microsoft exe details set`",
		"privacy_policy":  "belongs to the app, not to a listing — use `rollout microsoft exe details set`",
	},
	required: []string{"description", "license_terms"},
	describe: map[string]func(from, to any) []string{exeMarketsKey: describeExeMarkets, exeHardwareKey: describeExeHardware},
}

func describeExeMarkets(from, to any) []string {
	was, is := exeMarkets(from), exeMarkets(to)
	without := func(list, other []string) string {
		return strings.Join(slices.DeleteFunc(slices.Clone(list), func(code string) bool { return slices.Contains(other, code) }), ", ")
	}
	var out []string
	if gone := without(was, is); gone != "" {
		out = append(out, "stop offering the app in: "+gone)
	}
	if added := without(is, was); added != "" {
		out = append(out, "start offering the app in: "+added)
	}
	if len(out) > 0 {
		out = append(out, "markets in total: "+strconv.Itoa(len(is)))
	}
	return out
}

func describeExeHardware(from, to any) []string {
	var out []string
	wasRequired, wasRecommended := exeHardware(from)
	isRequired, isRecommended := exeHardware(to)
	for _, set := range []struct {
		name    string
		was, is []string
	}{{"required_hardware", wasRequired, isRequired}, {"recommended_hardware", wasRecommended, isRecommended}} {
		if !slices.Equal(set.was, set.is) {
			out = append(out, fmt.Sprintf("%s: %s → %s", set.name, orNone(strings.Join(set.was, ", ")), orNone(strings.Join(set.is, ", "))))
		}
	}
	return out
}

// exeAsset is an image in the draft. Saving a set of images means sending the
// address of every one that stays.
type exeAsset struct {
	ID   string `json:"id"`
	URL  string `json:"assetUrl"`
	Size struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"imageSize"`
}

func (a exeAsset) logoKind() string {
	switch {
	case a.Size.Width == 0 || a.Size.Height == 0:
		return exeUnknownLogo
	case a.Size.Width == a.Size.Height:
		return exeSquareLogo
	default:
		return exePosterLogo
	}
}

// exeDraft is the draft as the API shows it.
type exeDraft struct {
	// content has the shape of a packaged app's submission, so that both go
	// through the same edits: listings with images, whose file name is the
	// asset's ID, and the app-level fields by module path.
	content microsoftSubmission
	assets  map[string]exeAsset
	// spelled maps a module path to the key the API used for it. Microsoft's
	// documentation and its own client differ in capitals.
	spelled map[string]string
	// unknown holds the fields that rollout has no name for, as JSON text by
	// path. Edits leave them alone, but a submission publishes them too.
	unknown map[string]string
	// groups holds each nested object as it was read, by module path. The API
	// is sent such an object whole, so it has to include what is unknown.
	groups map[string]map[string]any
}

// differences names the fields in which the draft is not what was wanted, and
// the unknown ones from before that are gone.
func (d *exeDraft) differences(want microsoftSubmission, before *exeDraft) []string {
	out := jsonDifferences(exeCanonical(want), d.canonical())
	for _, path := range slices.Sorted(maps.Keys(before.unknown)) {
		if _, ok := d.unknown[path]; !ok {
			out = append(out, path)
		}
	}
	return out
}

// hasUnknown tells whether a field without a name in rollout holds a value.
func (d *exeDraft) hasUnknown(prefix string) bool {
	for path, text := range d.unknown {
		empty := slices.Contains([]string{`""`, "[]", "{}", "false"}, strings.TrimSpace(text))
		if strings.HasPrefix(path, prefix) && !empty {
			return true
		}
	}
	return false
}

// noteUnknown adds the fields of an object that are not among the known ones.
// Addresses lose their query, because a signed one is different on every read.
func noteUnknown(unknown map[string]string, path string, object map[string]any, known ...string) error {
	for key, value := range object {
		if value == nil || slices.ContainsFunc(known, func(k string) bool { return strings.EqualFold(k, key) }) {
			continue
		}
		var text bytes.Buffer
		encoder := json.NewEncoder(&text)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(value); err != nil {
			return fmt.Errorf("read %s.%s: %w", path, key, err)
		}
		unknown[path+"."+key] = withoutSignatures(text.String())
	}
	return nil
}

// canonical is what two drafts are compared by.
func (d *exeDraft) canonical() map[string]any { return exeCanonical(d.content) }

func exeCanonical(content microsoftSubmission) map[string]any {
	out, _ := canonicalJSON(map[string]any(content)).(map[string]any)
	return out
}

// lookupFold finds a key whatever its capitals.
func lookupFold(m map[string]any, key string) (spelled string, value any) {
	if value, ok := m[key]; ok {
		return key, value
	}
	for candidate, value := range m {
		if strings.EqualFold(candidate, key) {
			return candidate, value
		}
	}
	return key, nil
}

// allAtOnce runs reads together and returns the first error in their order. The
// draft is shared with Partner Center and cannot be locked, so the less time
// passes between the requests for its parts, the better they fit together.
func allAtOnce(reads ...func() error) error {
	failed := make([]error, len(reads))
	var group sync.WaitGroup
	for i, read := range reads {
		group.Go(func() { failed[i] = read() })
	}
	group.Wait()
	for _, err := range failed {
		if err != nil {
			return err
		}
	}
	return nil
}

// readExeDraft loads the listings, images and app-level fields.
func (c *MicrosoftClient) readExeDraft(ctx context.Context, appID string) (*exeDraft, error) {
	draft := &exeDraft{content: microsoftSubmission{}, assets: map[string]exeAsset{}, spelled: map[string]string{}, unknown: map[string]string{}, groups: map[string]map[string]any{}}

	var listings struct {
		Listings []map[string]any `json:"listings"`
	}
	var assets struct {
		ListingAssets []struct {
			Language    string     `json:"language"`
			StoreLogos  []exeAsset `json:"storeLogos"`
			Screenshots []exeAsset `json:"screenshots"`
		} `json:"listingAssets"`
	}
	read := func(what, path string, out any) func() error {
		return func() error {
			if _, err := c.exeCall(ctx, http.MethodGet, appID, path, nil, out); err != nil {
				return fmt.Errorf("read the %s: %w", what, err)
			}
			return nil
		}
	}
	reads := []func() error{read("listings", "/metadata/listings", &listings), read("images", "/listings/assets", &assets)}
	modules := map[string]*map[string]any{}
	for module := range exeModuleKeys {
		modules[module] = &map[string]any{}
		reads = append(reads, read(module, "/metadata/"+module, modules[module]))
	}
	if err := allAtOnce(reads...); err != nil {
		return nil, err
	}
	byLocale := map[string]any{}
	for _, raw := range listings.Listings {
		_, language := lookupFold(raw, "language")
		locale := strings.ToLower(jsonText(language))
		if locale == "" {
			return nil, errors.New("read the listings: one came back without its language")
		}
		base := map[string]any{"images": []any{}}
		for _, key := range append(exeListingKeys(), "requirements") {
			spelled, value := lookupFold(raw, key)
			if value != nil || draft.spelled["listings/"+key] == "" {
				draft.spelled["listings/"+key] = spelled
			}
			if value != nil {
				base[key] = value
			}
		}
		if err := noteUnknown(draft.unknown, "listings."+locale, raw, append(exeListingKeys(), "requirements", "language")...); err != nil {
			return nil, err
		}
		byLocale[locale] = map[string]any{"baseListing": base}
	}
	draft.content["listings"] = byLocale

	for _, set := range assets.ListingAssets {
		base := draft.content.baseListing(strings.ToLower(set.Language))
		if base == nil {
			continue // left over from a listing that is gone
		}
		var images []any
		add := func(kind string, asset exeAsset) error {
			if asset.ID == "" {
				return fmt.Errorf("read the images: a %s %s came back without its ID", set.Language, kind)
			}
			draft.assets[asset.ID] = asset
			images = append(images, map[string]any{"id": asset.ID, "fileName": asset.ID, "imageType": kind})
			return nil
		}
		for _, asset := range set.Screenshots {
			if err := add(exeScreenshot, asset); err != nil {
				return nil, err
			}
		}
		for _, asset := range set.StoreLogos {
			if err := add(asset.logoKind(), asset); err != nil {
				return nil, err
			}
		}
		base["images"] = images
	}

	for _, module := range slices.Sorted(maps.Keys(exeModuleKeys)) {
		_, fields := lookupFold(*modules[module], module)
		// The names of a nested object's known fields, by that object.
		known := map[string][]string{}
		for _, key := range exeModuleKeys[module] {
			object := jsonObject(fields)
			parent, name, nested := strings.Cut(key, "/")
			known[""] = append(known[""], parent)
			if !nested {
				name = parent
			} else {
				known[parent] = append(known[parent], name)
				spelled, value := lookupFold(object, parent)
				draft.spelled[module+"/"+parent] = spelled
				object = jsonObject(value)
				draft.groups[module+"/"+parent] = object
			}
			spelled, value := lookupFold(object, name)
			draft.spelled[module+"/"+key] = spelled
			if value != nil {
				draft.content[module+"/"+key] = value
			}
		}
		for parent, names := range known {
			path, object := module, jsonObject(fields)
			if parent != "" {
				_, value := lookupFold(object, parent)
				path, object = module+"."+parent, jsonObject(value)
			}
			if err := noteUnknown(draft.unknown, path, object, names...); err != nil {
				return nil, err
			}
		}
	}
	draft.settleOrder()
	return draft, nil
}

func exeListingKeys() []string {
	keys := make([]string, 0, len(exeListingFields))
	for _, field := range exeListingFields {
		keys = append(keys, field.Key)
	}
	return keys
}

// settleOrder sorts the lists whose order means nothing, so that the API
// returning them differently does not look like a change.
func (d *exeDraft) settleOrder() {
	if markets := exeMarkets(d.content[exeMarketsKey]); len(markets) > 0 {
		d.content[exeMarketsKey] = anyList(markets)
	}
	for _, key := range []string{exeHardwareKey, "properties/systemRequirementDetails"} {
		sortByHardware(jsonList(d.content[key]))
	}
}

func sortByHardware(items []any) {
	slices.SortStableFunc(items, func(a, b any) int {
		return strings.Compare(hardwareName(a), hardwareName(b))
	})
}

func hardwareName(item any) string {
	_, name := lookupFold(jsonObject(item), "hardwareItemType")
	return jsonText(name)
}

// exeMarkets lists the markets in a markets field.
func exeMarkets(value any) []string {
	var out []string
	for _, item := range jsonList(value) {
		if code := strings.ToUpper(jsonText(item)); code != "" && !slices.Contains(out, code) {
			out = append(out, code)
		}
	}
	slices.Sort(out)
	return out
}

func anyList(items []string) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, item)
	}
	return out
}

// patch builds the request body for changed app-level fields. A nested object
// is sent whole, with the fields that stay: nothing says that the API merges
// one it is given in part.
func (d *exeDraft) patch(changes map[string]any) map[string]any {
	body := map[string]any{}
	for _, path := range slices.Sorted(maps.Keys(changes)) {
		module, key, _ := strings.Cut(path, "/")
		object := jsonObject(body[module])
		if object == nil {
			object = map[string]any{}
			body[module] = object
		}
		parent, _, nested := strings.Cut(key, "/")
		if !nested {
			object[d.spelled[path]] = changes[path]
			continue
		}
		whole := map[string]any{}
		maps.Copy(whole, d.groups[module+"/"+parent])
		for _, sibling := range exeModuleKeys[module] {
			if !strings.HasPrefix(sibling, parent+"/") {
				continue
			}
			siblingPath := module + "/" + sibling
			if value, changed := changes[siblingPath]; changed {
				whole[d.spelled[siblingPath]] = value
			}
		}
		object[d.spelled[module+"/"+parent]] = whole
	}
	return body
}

// --- packages ---

// exePackage is an installer in the draft. rollout shows them before a
// submission and never changes them.
type exePackage struct {
	ID            string   `json:"packageId"`
	URL           string   `json:"packageUrl"`
	Type          string   `json:"packageType"`
	Languages     []string `json:"languages"`
	Architectures []string `json:"architectures"`
	// Silent is whether the installer runs silently by itself. One that does
	// not needs Parameters for it.
	Silent     bool   `json:"isSilentInstall"`
	Parameters string `json:"installerParameters"`
	// ErrorsURL explains the installer's error codes.
	ErrorsURL string `json:"genericDocUrl"`
}

// exePackages reads the installers, and adds what rollout has no name for to
// unknown.
func (c *MicrosoftClient) exePackages(ctx context.Context, appID string, unknown map[string]string) ([]exePackage, error) {
	var data struct {
		Packages []json.RawMessage `json:"packages"`
	}
	if _, err := c.exeCall(ctx, http.MethodGet, appID, "/packages", nil, &data); err != nil {
		return nil, fmt.Errorf("read the packages: %w", err)
	}
	packages := make([]exePackage, len(data.Packages))
	for i, raw := range data.Packages {
		var fields map[string]any
		if err := errors.Join(json.Unmarshal(raw, &packages[i]), json.Unmarshal(raw, &fields)); err != nil {
			return nil, fmt.Errorf("read the packages: %w", err)
		}
		err := noteUnknown(unknown, fmt.Sprintf("packages.%d", i+1), fields,
			"packageId", "packageUrl", "packageType", "languages", "architectures", "isSilentInstall", "installerParameters", "genericDocUrl")
		if err != nil {
			return nil, err
		}
	}
	return packages, nil
}

// withoutQuery is an address fit for display.
func withoutQuery(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return "(unreadable address)"
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	return u.String()
}
