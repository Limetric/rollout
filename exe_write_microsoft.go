package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// How a confirmed write to an MSI or EXE app is applied. The API saves one
// listing, one set of images or one module at a time and has no transaction, so
// every step records how to take it back, and the whole draft is read and
// compared at the end. Submitting is separate, and the only final step.

const (
	dispatchExeDraft  = "exe-draft"
	dispatchExeSubmit = "exe-submit"
)

// exePayload is the staged intent: the edits, and the draft they were previewed
// against. A submission has no edits.
type exePayload struct {
	TenantID string         `json:"tenant_id"`
	ClientID string         `json:"client_id"`
	SellerID string         `json:"seller_id"`
	AppID    string         `json:"app_id"`
	Digest   string         `json:"digest"`
	Edits    microsoftEdits `json:"edits"`
}

func (c *MicrosoftClient) exePayload(appID, digest string, edits microsoftEdits) (json.RawMessage, error) {
	data, err := json.Marshal(exePayload{
		TenantID: c.cfg.TenantID, ClientID: c.cfg.ClientID, SellerID: c.cfg.SellerID,
		AppID: appID, Digest: digest, Edits: edits,
	})
	if err != nil {
		return nil, fmt.Errorf("encode the staged write: %w", err)
	}
	return data, nil
}

// checkExeAccount refuses a write staged under another sign-in.
func (c *MicrosoftClient) checkExeAccount(p exePayload) error {
	if !strings.EqualFold(p.TenantID, c.cfg.TenantID) || !strings.EqualFold(p.ClientID, c.cfg.ClientID) || p.SellerID != c.cfg.SellerID {
		return errors.New("this was previewed with a different Partner Center sign-in or seller ID" + exeStale)
	}
	return nil
}

const exeStale = " — nothing was changed; run the command again for a fresh preview"

// exeTarget is the draft of an MSI or EXE app, as something to edit.
func (c *MicrosoftClient) exeTarget(ctx context.Context, tool, appID string) openTarget {
	return func() (*microsoftTarget, error) {
		appID, err := resolveExeAppID(appID)
		if err != nil {
			return nil, err
		}
		if err := c.requireExeReady(ctx, appID); err != nil {
			return nil, toolError(tool, err)
		}
		draft, err := c.readExeDraft(ctx, appID)
		if err != nil {
			return nil, toolError(tool, err)
		}
		return &microsoftTarget{
			schema: exeSchema, sub: draft.content, matches: c.exeImageMatcher(ctx, draft),
			preview: func(tool, heading string, edits microsoftEdits, warnings []string, scopedDelete bool) (WriteResult, error) {
				return c.previewExeWrite(tool, appID, heading, draft, edits, warnings, scopedDelete)
			},
		}, nil
	}
}

// exeImageMatcher recognizes a file among the draft's images. The API gives
// neither a name nor a hash, so an image of the same size is downloaded and
// compared. One that cannot be fetched counts as different.
func (c *MicrosoftClient) exeImageMatcher(ctx context.Context, draft *exeDraft) func(MicrosoftImage, *microsoftFile) bool {
	hashes := map[string]string{}
	return func(image MicrosoftImage, file *microsoftFile) bool {
		asset := draft.assets[image.ID]
		if asset.Size.Width != file.Width || asset.Size.Height != file.Height {
			return false
		}
		hash, known := hashes[asset.ID]
		if !known {
			hash = c.hashAsset(ctx, asset.URL)
			hashes[asset.ID] = hash
		}
		return hash == file.SHA256
	}
}

// hashAsset returns the hash of a stored image, or nothing when it cannot be
// read. The request carries no Partner Center token.
func (c *MicrosoftClient) hashAsset(ctx context.Context, address string) string {
	if !strings.HasPrefix(address, "https://") && !isLoopbackURL(address) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return ""
	}
	resp, err := c.upload.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	hash := sha256.New()
	if n, err := io.Copy(hash, io.LimitReader(resp.Body, maxMicrosoftImageBytes+1)); err != nil || n > maxMicrosoftImageBytes || resp.StatusCode != http.StatusOK {
		return ""
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// previewExeWrite stages edits to the draft, or reports that there is nothing
// to do.
func (c *MicrosoftClient) previewExeWrite(tool, appID, heading string, draft *exeDraft, edits microsoftEdits, warnings []string, scopedDelete bool) (WriteResult, error) {
	after, err := draft.edited(edits)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	if len(jsonDifferences(draft.canonical(), exeCanonical(after))) == 0 {
		return WriteResult{Detail: "the draft already matches — nothing to do"}, nil
	}
	digest, err := jsonDigest(draft.canonical())
	if err != nil {
		return WriteResult{}, err
	}
	payload, err := c.exePayload(appID, digest, edits)
	if err != nil {
		return WriteResult{}, err
	}
	var summary strings.Builder
	fmt.Fprintf(&summary, "%s in the draft:", heading)
	for _, line := range edits.describeEdits(exeSchema, draft.content, after) {
		fmt.Fprintf(&summary, "\n  %s", line)
	}
	for _, warning := range warnings {
		fmt.Fprintf(&summary, "\n  warning: %s", warning)
	}
	p, err := stageWrite(pendingWrite{
		Platform: microsoftPlatformName, Tool: tool, PackageName: appID,
		Summary: summary.String(), Dispatch: dispatchExeDraft, Payload: payload,
		ApplyNote:      "Confirming saves this in the app's draft, which Partner Center shows too, and stops there: customers see it only after the draft is submitted and certified.",
		ScopedDelete:   scopedDelete,
		RequiresDouble: edits.dropsMedia(draft.content),
	})
	if err != nil {
		return WriteResult{}, err
	}
	return previewResult(p), nil
}

// edited is the draft's content with the edits made.
func (d *exeDraft) edited(edits microsoftEdits) (microsoftSubmission, error) {
	after, err := d.content.clone()
	if err != nil {
		return nil, err
	}
	if err := edits.apply(after); err != nil {
		return nil, err
	}
	for locale := range edits.Listings {
		logos := 0
		for _, image := range after.listingImages(locale) {
			if image.Type != exeScreenshot {
				logos++
			}
		}
		if logos > maxExeLogos {
			return nil, fmt.Errorf("%s would have %d logos; the Store takes %d, a square one and a poster", locale, logos, maxExeLogos)
		}
	}
	return after, nil
}

// --- applying ---

func (c *MicrosoftClient) applyExeDraft(ctx context.Context, payload exePayload) (*applyOutcome, error) {
	if err := c.checkExeAccount(payload); err != nil {
		return nil, err
	}
	if err := c.requireExeReady(ctx, payload.AppID); err != nil {
		return nil, err
	}
	before, err := c.readExeDraft(ctx, payload.AppID)
	if err != nil {
		return nil, err
	}
	digest, err := jsonDigest(before.canonical())
	if err != nil {
		return nil, err
	}
	if digest != payload.Digest {
		return nil, errors.New("the draft changed since the preview" + exeStale)
	}
	for _, file := range payload.Edits.files() {
		if _, err := file.read(); err != nil {
			return nil, err
		}
	}
	w := &exeWrite{client: c, appID: payload.AppID, before: before, edits: payload.Edits}
	if w.after, err = before.edited(payload.Edits); err != nil {
		return nil, err
	}
	status, unverified, err := w.run(ctx)
	if err != nil {
		return nil, w.takeBack(ctx, err)
	}
	detail := "Saved in the draft. Nothing was submitted: when the draft is complete, send it to certification with `rollout microsoft exe submission submit --app " + payload.AppID + "`."
	if !status.IsReady {
		detail += " Partner Center is still processing the change."
	}
	if len(unverified) > 0 {
		detail += fmt.Sprintf(" Partner Center gave images a new ID, and rollout could not check that they are the right ones: look at %s in Partner Center before you submit.", listSome(unverified))
	}
	return &applyOutcome{Detail: detail}, nil
}

// read loads a staged file, refusing one that changed since the preview.
func (f *microsoftFile) read() ([]byte, error) {
	data, err := os.ReadFile(f.Path)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", f.Path, err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != f.SHA256 {
		return nil, fmt.Errorf("%q changed since the preview — run the command again for a fresh one", f.Path)
	}
	return data, nil
}

// exeWrite is one confirmed write in progress.
type exeWrite struct {
	client *MicrosoftClient
	appID  string
	before *exeDraft
	edits  microsoftEdits
	// after is what the draft should hold in the end. Uploading fills in the
	// IDs of new images.
	after microsoftSubmission
	// uploaded holds the hash of each new image, by its ID.
	uploaded map[string]string
	// undo holds what takes each finished step back.
	undo []func(context.Context) error
}

// step runs one change and remembers how to take it back, unless it
// demonstrably never happened.
func (w *exeWrite) step(ctx context.Context, do, undo func(context.Context) error) error {
	err := do(ctx)
	if err == nil || ambiguousMicrosoftError(err) {
		w.undo = append(w.undo, undo)
	}
	return err
}

// run makes every change, then compares the draft with what was asked for.
// It also returns the images that could not be compared.
func (w *exeWrite) run(ctx context.Context) (exeStatus, []string, error) {
	var status exeStatus
	var err error
	for _, locale := range slices.Sorted(maps.Keys(w.edits.Listings)) {
		if err = w.saveListing(ctx, locale); err != nil {
			return status, nil, fmt.Errorf("%s: %w", locale, err)
		}
		if status, err = w.settle(ctx, false); err != nil {
			return status, nil, fmt.Errorf("%s: %w", locale, err)
		}
	}
	if changes := w.edits.Properties; len(changes) > 0 {
		previous := map[string]any{}
		for path, value := range changes {
			previous[path] = orEmpty(w.before.content[path], value)
		}
		err = w.step(ctx, w.patch(w.before.patch(changes)), w.patch(w.before.patch(previous)))
		if err != nil {
			return status, nil, fmt.Errorf("save the properties: %w", err)
		}
		if status, err = w.settle(ctx, false); err != nil {
			return status, nil, err
		}
	}
	saved, err := w.client.readExeDraft(ctx, w.appID)
	if err != nil {
		return status, nil, fmt.Errorf("read the draft back: %w", err)
	}
	unverified := w.alignImages(ctx, w.after, saved)
	if diff := jsonDifferences(exeCanonical(w.after), saved.canonical()); len(diff) > 0 {
		return status, nil, fmt.Errorf("the draft was not saved as sent; it differs in %s", listSome(diff))
	}
	return status, unverified, nil
}

// orEmpty is the previous value of a field, or the empty value of its type when
// it had none.
func orEmpty(previous, next any) any {
	if previous != nil {
		return previous
	}
	switch next.(type) {
	case bool:
		return false
	case []any:
		return []any{}
	default:
		return ""
	}
}

// patch is a step that updates the metadata.
func (w *exeWrite) patch(body map[string]any) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := w.client.exeCall(ctx, http.MethodPatch, w.appID, "/metadata", body, nil)
		return err
	}
}

// settle waits until Partner Center has processed a step, and fails when it
// reports a problem. The draft had none before this write, except that a
// listing is incomplete between being added and getting its images.
func (w *exeWrite) settle(ctx context.Context, incomplete bool) (exeStatus, error) {
	status, err := w.client.awaitExeReady(ctx, w.appID)
	if err != nil {
		return status, err
	}
	if status.active {
		return status, fmt.Errorf("submission %s was started in the meantime", status.SubmissionID)
	}
	if problems := exeProblems(status.notes); problems != "" && !status.IsReady && !incomplete {
		return status, fmt.Errorf("the change was refused: %s", withoutSignatures(problems))
	}
	return status, nil
}

func (w *exeWrite) saveListing(ctx context.Context, locale string) error {
	edit := w.edits.Listings[locale]
	spell := func(values map[string]any) map[string]any {
		out := map[string]any{"language": locale}
		for key, value := range values {
			out[w.before.spelled["listings/"+key]] = value
		}
		return out
	}
	if len(edit.Fields) > 0 || edit.Add {
		body := map[string]any{"listings": spell(edit.Fields)}
		undo := map[string]any{"listingsToRemove": []string{locale}}
		if edit.Add {
			body["listingsToAdd"] = []string{locale}
		} else {
			previous := map[string]any{}
			for key, value := range edit.Fields {
				previous[key] = orEmpty(w.before.content.baseListing(locale)[key], value)
			}
			undo = map[string]any{"listings": spell(previous)}
		}
		if err := w.step(ctx, w.patch(body), w.patch(undo)); err != nil {
			return fmt.Errorf("save the listing text: %w", err)
		}
	}
	if len(edit.Images) == 0 {
		return nil
	}
	if len(w.undo) > 0 {
		// The API takes no change while it is still processing the last one.
		if _, err := w.settle(ctx, edit.Add); err != nil {
			return err
		}
	}
	set, err := w.uploadNew(ctx, locale, edit)
	if err != nil {
		return err
	}
	// A listing that was added is taken back as a whole.
	undo := func(context.Context) error { return nil }
	if !edit.Add {
		undo = w.commitImages(locale, w.imageSet(w.before.content, locale, nil))
	}
	if err := w.step(ctx, w.commitImages(locale, set), undo); err != nil {
		return fmt.Errorf("save the images: %w", err)
	}
	return nil
}

// exeAssetSet is the body that replaces a listing's images.
type exeAssetSet struct {
	Language    string        `json:"language"`
	StoreLogos  []exeAssetRef `json:"storeLogos"`
	Screenshots []exeAssetRef `json:"screenshots"`
}

type exeAssetRef struct {
	ID  string `json:"id"`
	URL string `json:"assetUrl"`
}

// imageSet lists a locale's images in order, with the addresses of those in
// uploaded and of those that were there before.
func (w *exeWrite) imageSet(content microsoftSubmission, locale string, uploaded map[string]string) exeAssetSet {
	set := exeAssetSet{Language: locale, StoreLogos: []exeAssetRef{}, Screenshots: []exeAssetRef{}}
	for _, image := range content.listingImages(locale) {
		ref := exeAssetRef{ID: image.FileName, URL: uploaded[image.FileName]}
		if ref.URL == "" {
			ref.URL = w.before.assets[image.FileName].URL
		}
		if image.Type == exeScreenshot {
			set.Screenshots = append(set.Screenshots, ref)
		} else {
			set.StoreLogos = append(set.StoreLogos, ref)
		}
	}
	return set
}

func (w *exeWrite) commitImages(locale string, set exeAssetSet) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := w.client.exeCall(ctx, http.MethodPut, w.appID, "/listings/assets/commit", map[string]any{"listingAssets": set}, nil)
		return err
	}
}

// exeUploadSlot is where one new image goes.
type exeUploadSlot struct {
	ID        string         `json:"id"`
	Primary   string         `json:"primaryAssetUploadUrl"`
	Secondary string         `json:"secondaryAssetUploadUrl"`
	Method    string         `json:"httpMethod"`
	Headers   map[string]any `json:"httpHeaders"`
}

// uploadNew uploads a locale's new images and returns its complete new set. It
// changes nothing in the draft: images count once the set is committed.
func (w *exeWrite) uploadNew(ctx context.Context, locale string, edit *microsoftListingEdit) (exeAssetSet, error) {
	files := map[string]*microsoftFile{}
	for _, items := range edit.Images {
		for _, item := range items {
			if item.File != nil {
				files[item.File.Name] = item.File
			}
		}
	}
	var fresh []map[string]any
	counts := map[string]int{}
	for _, item := range jsonList(w.after.baseListing(locale)["images"]) {
		image := jsonObject(item)
		if image["fileStatus"] == "PendingUpload" {
			fresh = append(fresh, image)
			counts[exeUploadType(image)]++
		}
	}
	if len(fresh) == 0 {
		return w.imageSet(w.after, locale, nil), nil
	}
	var created struct {
		ListingAssets struct {
			StoreLogos  []exeUploadSlot `json:"storeLogos"`
			Screenshots []exeUploadSlot `json:"screenshots"`
		} `json:"listingAssets"`
	}
	body := map[string]any{"language": locale, "createAssetRequest": counts}
	if _, err := w.client.exeCall(ctx, http.MethodPost, w.appID, "/listings/assets/create", body, &created); err != nil {
		return exeAssetSet{}, fmt.Errorf("prepare the image upload: %w", err)
	}
	slots := map[string][]exeUploadSlot{"Logo": created.ListingAssets.StoreLogos, "Screenshot": created.ListingAssets.Screenshots}
	uploaded := map[string]string{}
	for _, image := range fresh {
		file, kind := files[jsonText(image["fileName"])], exeUploadType(image)
		if len(slots[kind]) == 0 || slots[kind][0].ID == "" {
			return exeAssetSet{}, fmt.Errorf("prepare the image upload: Partner Center returned too few places for a %s", kind)
		}
		slot := slots[kind][0]
		slots[kind] = slots[kind][1:]
		address, err := w.client.uploadAsset(ctx, slot, file)
		if err != nil {
			return exeAssetSet{}, fmt.Errorf("%s %q: %w", jsonText(image["imageType"]), file.Path, err)
		}
		uploaded[slot.ID] = address
		image["fileName"], image["fileStatus"] = slot.ID, "Uploaded"
		image["width"], image["height"] = file.Width, file.Height
		if w.uploaded == nil {
			w.uploaded = map[string]string{}
		}
		w.uploaded[slot.ID] = file.SHA256
	}
	return w.imageSet(w.after, locale, uploaded), nil
}

func exeUploadType(image map[string]any) string {
	if image["imageType"] == exeScreenshot {
		return "Screenshot"
	}
	return "Logo"
}

// uploadAsset sends one file to its place and returns the address it ended up
// at, which the commit asks for. The second address is for when the first
// fails.
func (c *MicrosoftClient) uploadAsset(ctx context.Context, slot exeUploadSlot, file *microsoftFile) (string, error) {
	if slot.Method != "" && !strings.EqualFold(slot.Method, http.MethodPut) {
		return "", fmt.Errorf("the upload has to be a %s request, which rollout does not support", slot.Method)
	}
	data, err := file.read()
	if err != nil {
		return "", err
	}
	headers := map[string]string{"x-ms-blob-type": "BlockBlob"}
	for name, value := range slot.Headers {
		// Only a header that comes with a value has to have that one.
		if text := jsonText(value); text != "" {
			headers[name] = text
		}
	}
	for _, address := range []string{slot.Primary, slot.Secondary} {
		if address == "" {
			continue
		}
		target, parseErr := parseSignedURL(address)
		if parseErr != nil {
			err = parseErr
			continue
		}
		if err = c.putBlob(ctx, target.String(), headers, data); err == nil {
			return address, nil
		}
	}
	if err == nil {
		err = errors.New("no address to upload it to came back from Partner Center")
	}
	return "", err
}

// alignImages accepts new IDs for images. Nothing promises that an image keeps
// the ID it was uploaded or kept under, so one that is gone from the draft
// matches an unfamiliar one in the same place, unless its size or content is
// different. It returns the images whose content could not be read, which are
// accepted but have to be reported.
func (w *exeWrite) alignImages(ctx context.Context, want microsoftSubmission, got *exeDraft) []string {
	var unverified []string
	for _, locale := range slices.Sorted(maps.Keys(w.edits.Listings)) {
		present := map[string]bool{}
		byKind := map[string][]MicrosoftImage{}
		for _, image := range got.content.listingImages(locale) {
			present[image.FileName] = true
			byKind[image.Type] = append(byKind[image.Type], image)
		}
		at := map[string]int{}
		for _, item := range jsonList(want.baseListing(locale)["images"]) {
			image := jsonObject(item)
			if image["fileStatus"] == "PendingDelete" {
				continue
			}
			id, kind := jsonText(image["fileName"]), jsonText(image["imageType"])
			position := at[kind]
			at[kind]++
			if present[id] || position >= len(byKind[kind]) {
				continue
			}
			candidate := byKind[kind][position].FileName
			if _, known := w.before.assets[candidate]; known {
				continue
			}
			size := w.before.assets[id].Size
			if width, ok := image["width"].(int); ok {
				size.Width, size.Height = width, image["height"].(int)
			}
			if size != got.assets[candidate].Size {
				continue
			}
			hash := w.uploaded[id]
			if hash == "" {
				hash = w.client.hashAsset(ctx, w.before.assets[id].URL)
			}
			switch found := w.client.hashAsset(ctx, got.assets[candidate].URL); {
			case hash == "" || found == "":
				unverified = append(unverified, fmt.Sprintf("%s %s %d", locale, kind, position+1))
			case hash != found:
				continue
			}
			image["fileName"] = candidate
		}
	}
	return unverified
}

// takeBack undoes the finished steps after cause, newest first, and reports
// whether the draft is what it was. It runs even when the caller's context is
// what ended the write.
func (w *exeWrite) takeBack(ctx context.Context, cause error) error {
	if len(w.undo) == 0 {
		return fmt.Errorf("%w — the draft was not changed", cause)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	var failed error
	for _, undo := range slices.Backward(w.undo) {
		// The API takes no change while it is still processing the last one.
		_, _ = w.client.awaitExeReady(ctx, w.appID)
		if err := undo(ctx); err != nil && failed == nil {
			failed = err
		}
	}
	const check = "check the draft in Partner Center before you submit it"
	_, _ = w.client.awaitExeReady(ctx, w.appID)
	now, err := w.client.readExeDraft(ctx, w.appID)
	if err != nil {
		return fmt.Errorf("%w — whether the draft was put back is unknown (%v); %s", cause, err, check)
	}
	unverified := w.alignImages(ctx, w.before.content, now)
	if diff := jsonDifferences(w.before.canonical(), now.canonical()); len(diff) > 0 {
		reason := ""
		if failed != nil {
			reason = fmt.Sprintf(" (%v)", failed)
		}
		return fmt.Errorf("%w — the draft could not be put back completely%s and still differs in %s; %s", cause, reason, listSome(diff), check)
	}
	if len(unverified) > 0 {
		return fmt.Errorf("%w — the draft was put back, but whether %s is the same image could not be checked; %s", cause, listSome(unverified), check)
	}
	return fmt.Errorf("%w — the draft was put back as it was", cause)
}

// --- submitting ---

// exeSubmission is everything a submission sends.
type exeSubmission struct {
	draft    *exeDraft
	packages []exePackage
}

func (c *MicrosoftClient) readExeSubmission(ctx context.Context, appID string) (*exeSubmission, error) {
	if err := c.requireExeReady(ctx, appID); err != nil {
		return nil, err
	}
	draft, err := c.readExeDraft(ctx, appID)
	if err != nil {
		return nil, err
	}
	packages, err := c.exePackages(ctx, appID, draft.unknown)
	if err != nil {
		return nil, err
	}
	return &exeSubmission{draft: draft, packages: packages}, nil
}

func (s *exeSubmission) digest() (string, error) {
	return jsonDigest(map[string]any{"draft": s.draft.canonical(), "packages": s.packages, "unknown": s.draft.unknown})
}

// describe lists the whole draft. The API cannot show the published version,
// so nothing can be marked as changed.
func (s *exeSubmission) describe() []string {
	content := s.draft.content
	var out []string
	for _, locale := range content.locales() {
		out = append(out, locale+":")
		base := content.baseListing(locale)
		for _, field := range exeListingFields {
			if text := fieldText(base[field.Key]); text != "" {
				out = append(out, fmt.Sprintf("  %s: %s", field.Name, shorten(text)))
			}
		}
		if requirements := jsonList(base["requirements"]); len(requirements) > 0 {
			out = append(out, "  requirements: "+plural(len(requirements), "item"))
		}
		for _, image := range content.listingImages(locale) {
			size := s.draft.assets[image.ID].Size
			out = append(out, fmt.Sprintf("  %s %d: %s (%d×%d)", image.Type, image.Position, image.FileName, size.Width, size.Height))
		}
	}
	for _, field := range exeDetailFields {
		value := content[field.key]
		switch field.key {
		case exeMarketsKey:
			markets := exeMarkets(value)
			out = append(out, fmt.Sprintf("markets (%d): %s", len(markets), strings.Join(markets, ", ")))
		case exeHardwareKey:
			required, recommended := exeHardware(value)
			out = append(out, "required_hardware: "+orNone(strings.Join(required, ", ")), "recommended_hardware: "+orNone(strings.Join(recommended, ", ")))
		case "properties/certificationNotes":
			out = append(out, fmt.Sprintf("certification_notes: %d characters (text not shown)", utf8.RuneCountInString(jsonText(value))))
		default:
			out = append(out, field.name+": "+orNone(shorten(fieldText(value))))
		}
	}
	for _, item := range jsonList(content["properties/systemRequirementDetails"]) {
		object := jsonObject(item)
		_, minimum := lookupFold(object, "minimumRequirement")
		_, recommended := lookupFold(object, "recommendedRequirement")
		if jsonText(minimum)+jsonText(recommended) != "" {
			out = append(out, fmt.Sprintf("system requirement %s: minimum %s, recommended %s", hardwareName(item), orNone(jsonText(minimum)), orNone(jsonText(recommended))))
		}
	}
	out = append(out, "pricing: "+orNone(content.text("availability/pricing")), "free_trial: "+orNone(content.text("availability/freeTrial")))
	for _, pkg := range s.packages {
		out = append(out, fmt.Sprintf("package %s %s for %s: %s", pkg.Type, strings.Join(pkg.Architectures, "/"), strings.Join(pkg.Languages, ", "), withoutQuery(pkg.URL)))
	}
	if len(s.packages) == 0 {
		out = append(out, "packages: none")
	}
	if len(s.draft.unknown) > 0 {
		out = append(out, "set too, but not known to rollout (values not shown): "+strings.Join(slices.Sorted(maps.Keys(s.draft.unknown)), ", "))
	}
	return out
}

// shorten keeps long texts from burying the rest of a preview.
func shorten(text string) string {
	const most = 300
	text = strings.ReplaceAll(text, "\n", " ")
	if n := utf8.RuneCountInString(text); n > most {
		return fmt.Sprintf("%s… (%d characters in total)", string([]rune(text)[:most]), n)
	}
	return text
}

// applyExeSubmit sends the draft to certification, once.
func (c *MicrosoftClient) applyExeSubmit(ctx context.Context, payload exePayload) (*applyOutcome, error) {
	if err := c.checkExeAccount(payload); err != nil {
		return nil, err
	}
	submission, err := c.readExeSubmission(ctx, payload.AppID)
	if err != nil {
		return nil, err
	}
	digest, err := submission.digest()
	if err != nil {
		return nil, err
	}
	if digest != payload.Digest {
		return nil, errors.New("the draft changed since the preview" + exeStale)
	}
	earlier, err := c.exeStatus(ctx, payload.AppID)
	if err != nil {
		return nil, err
	}
	if earlier.active {
		return nil, fmt.Errorf("submission %s was started in the meantime — nothing was submitted", earlier.SubmissionID)
	}

	follow := "`rollout microsoft exe submission status --app " + payload.AppID
	var created struct {
		SubmissionID string `json:"submissionId"`
		OngoingID    string `json:"ongoingSubmissionId"`
	}
	_, err = c.exeCall(ctx, http.MethodPost, payload.AppID, "/submit", nil, &created)
	if err != nil && !ambiguousMicrosoftError(err) {
		return nil, fmt.Errorf("submit the draft: %w — nothing was submitted", err)
	}
	id := created.SubmissionID
	if id == "" && created.OngoingID != earlier.SubmissionID {
		id = created.OngoingID
	}
	if id == "" {
		// The answer got lost, or does not say. Submitting again could only
		// collide with the first one, so the API is asked what is in progress.
		if id = c.findExeSubmission(context.WithoutCancel(ctx), payload.AppID, earlier.SubmissionID); id == "" {
			if err == nil {
				err = errors.New("the answer names no submission")
			}
			return nil, fmt.Errorf("whether the draft was submitted is unknown: %w — do not submit again until %s` or Partner Center shows what became of it", err, follow)
		}
	}
	follow += " --submission " + id + "`"
	outcome := &applyOutcome{EditID: id}
	status, err := c.exeSubmissionStatus(context.WithoutCancel(ctx), payload.AppID, id)
	if err == nil && status.stage() == "failed" {
		return outcome, fmt.Errorf("submission %s was created but failed: %s — follow it with %s", id, orNone(withoutSignatures(exeProblems(status.notes))), follow)
	}
	outcome.Detail = fmt.Sprintf("Submission %s was sent to certification, which can take several days. Follow it with %s.", id, follow)
	return outcome, nil
}

// findExeSubmission watches for a submission other than the earlier one.
func (c *MicrosoftClient) findExeSubmission(ctx context.Context, appID, earlier string) string {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for range microsoftPollAttempts {
		if !sleepFor(ctx, microsoftPollInterval) {
			return ""
		}
		if status, err := c.exeStatus(ctx, appID); err == nil && status.SubmissionID != "" && status.SubmissionID != earlier {
			return status.SubmissionID
		}
	}
	return ""
}
