package main

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// A staged Microsoft Store write is a list of edits against the published
// submission. The preview applies them to a local copy, and confirming applies
// the same edits to the clone, so both go through microsoftEdits.apply.

// microsoftEdits is everything one write changes. It is staged as JSON.
type microsoftEdits struct {
	// Listings is keyed by locale, spelled as in the submission.
	Listings map[string]*microsoftListingEdit `json:"listings,omitempty"`
	// Properties maps a top-level submission field to its new value.
	Properties map[string]any `json:"properties,omitempty"`
	// ExcludeMarkets and IncludeMarkets turn sales in a market off and on.
	ExcludeMarkets []string `json:"exclude_markets,omitempty"`
	IncludeMarkets []string `json:"include_markets,omitempty"`
	// Trailers, when SetTrailers is true, is the complete new list.
	SetTrailers bool                   `json:"set_trailers,omitempty"`
	Trailers    []microsoftTrailerItem `json:"trailers,omitempty"`
	// Packages, when set, is the complete new set of packages.
	Packages *microsoftPackagesEdit `json:"packages,omitempty"`
	Prices   *microsoftPriceEdit    `json:"prices,omitempty"`
}

type microsoftListingEdit struct {
	// Add creates the locale.
	Add bool `json:"add,omitempty"`
	// Fields maps a baseListing field to a string or a list of strings. An
	// empty value clears the field.
	Fields map[string]any `json:"fields,omitempty"`
	// Images maps an image type to its complete new sequence.
	Images map[string][]microsoftImageItem `json:"images,omitempty"`
}

// microsoftImageItem is either an image the listing already has or a new file.
type microsoftImageItem struct {
	// Keep is the 1-based position among the listing's images of this type. A
	// position rather than an ID, because nothing promises that a clone keeps
	// its image IDs; the clone is checked to hold the same sequence first.
	Keep    int            `json:"keep,omitempty"`
	File    *microsoftFile `json:"file,omitempty"`
	Caption string         `json:"caption,omitempty"`
	// SetCaption gives a kept image the caption above. Without it, the caption
	// stays as it is.
	SetCaption bool `json:"set_caption,omitempty"`
}

// microsoftTrailerItem is either an existing trailer, by position, or a new one.
type microsoftTrailerItem struct {
	Keep  int            `json:"keep,omitempty"`
	Video *microsoftFile `json:"video,omitempty"`
	// Assets is keyed by locale.
	Assets map[string]microsoftTrailerAsset `json:"assets,omitempty"`
}

type microsoftTrailerAsset struct {
	Title     string         `json:"title"`
	Thumbnail *microsoftFile `json:"thumbnail"`
}

func (e *microsoftEdits) listing(locale string) *microsoftListingEdit {
	if e.Listings == nil {
		e.Listings = map[string]*microsoftListingEdit{}
	}
	if e.Listings[locale] == nil {
		e.Listings[locale] = &microsoftListingEdit{}
	}
	return e.Listings[locale]
}

// files lists the local files the edits upload, each once.
func (e *microsoftEdits) files() []*microsoftFile {
	var out []*microsoftFile
	seen := map[string]bool{}
	add := func(f *microsoftFile) {
		if f != nil && !seen[f.Name] {
			seen[f.Name] = true
			out = append(out, f)
		}
	}
	for _, locale := range slices.Sorted(maps.Keys(e.Listings)) {
		images := e.Listings[locale].Images
		for _, kind := range slices.Sorted(maps.Keys(images)) {
			for _, item := range images[kind] {
				add(item.File)
			}
		}
	}
	for _, trailer := range e.Trailers {
		add(trailer.Video)
		for _, locale := range slices.Sorted(maps.Keys(trailer.Assets)) {
			add(trailer.Assets[locale].Thumbnail)
		}
	}
	if e.Packages != nil {
		for _, item := range e.Packages.Items {
			if item.File != nil {
				add(&item.File.microsoftFile)
			}
		}
	}
	return out
}

// apply makes the edits in place, leaving everything they do not name alone.
func (e *microsoftEdits) apply(sub microsoftSubmission) error {
	for _, locale := range slices.Sorted(maps.Keys(e.Listings)) {
		edit := e.Listings[locale]
		if edit.Add {
			listings := jsonObject(sub["listings"])
			if listings == nil {
				return fmt.Errorf("the submission has no listings")
			}
			if _, exists := sub.findLocale(locale); exists {
				return fmt.Errorf("the %s listing already exists", locale)
			}
			listings[locale] = map[string]any{"baseListing": map[string]any{"images": []any{}}, "platformOverrides": map[string]any{}}
		}
		base := sub.baseListing(locale)
		if base == nil {
			return fmt.Errorf("the submission has no %s listing", locale)
		}
		for field, value := range edit.Fields {
			base[field] = value
		}
		for _, kind := range slices.Sorted(maps.Keys(edit.Images)) {
			images, err := arrangeImages(jsonList(base["images"]), kind, edit.Images[kind])
			if err != nil {
				return fmt.Errorf("%s: %w", locale, err)
			}
			base["images"] = images
		}
	}
	for field, value := range e.Properties {
		sub[field] = value
	}
	if err := e.applyMarkets(sub); err != nil {
		return err
	}
	if e.Prices != nil {
		if err := e.Prices.apply(sub); err != nil {
			return err
		}
	}
	if e.SetTrailers {
		if err := e.applyTrailers(sub); err != nil {
			return err
		}
	}
	if e.Packages == nil {
		sub.setRollout(0)
		return nil
	}
	sub.setRollout(e.Packages.Percentage)
	return e.Packages.apply(sub)
}

func (e *microsoftEdits) applyMarkets(sub microsoftSubmission) error {
	if len(e.ExcludeMarkets) == 0 && len(e.IncludeMarkets) == 0 {
		return nil
	}
	pricing := jsonObject(sub["pricing"])
	if pricing == nil {
		return fmt.Errorf("the submission has no pricing section, which is where market availability is kept")
	}
	markets := jsonObject(pricing["marketSpecificPricings"])
	if markets == nil {
		markets = map[string]any{}
		pricing["marketSpecificPricings"] = markets
	}
	for _, market := range e.ExcludeMarkets {
		markets[market] = microsoftNotAvailable
	}
	for _, market := range e.IncludeMarkets {
		delete(markets, market)
	}
	return nil
}

// arrangeImages rebuilds a listing's images so that one type holds exactly the
// given sequence. Images of other types keep their order. Ones left out stay in
// the list marked PendingDelete, which is how the API is told to remove them.
func arrangeImages(images []any, kind string, items []microsoftImageItem) ([]any, error) {
	var others, current, removed []any
	for _, item := range images {
		image := jsonObject(item)
		if jsonText(image["imageType"]) != kind || image["fileStatus"] == "PendingDelete" {
			others = append(others, item)
			continue
		}
		current = append(current, item)
	}
	kept := map[int]bool{}
	out := others
	for _, item := range items {
		if item.File != nil {
			out = append(out, map[string]any{
				"fileName": item.File.Name, "fileStatus": "PendingUpload",
				"description": item.Caption, "imageType": kind,
			})
			continue
		}
		if item.Keep < 1 || item.Keep > len(current) || kept[item.Keep] {
			return nil, fmt.Errorf("%s image %d is not there to keep", kind, item.Keep)
		}
		kept[item.Keep] = true
		image := current[item.Keep-1]
		if item.SetCaption {
			captioned := maps.Clone(jsonObject(image))
			captioned["description"] = item.Caption
			image = captioned
		}
		out = append(out, image)
	}
	for i, item := range current {
		if !kept[i+1] {
			image := maps.Clone(jsonObject(item))
			image["fileStatus"] = "PendingDelete"
			removed = append(removed, image)
		}
	}
	return append(out, removed...), nil
}

func (e *microsoftEdits) applyTrailers(sub microsoftSubmission) error {
	current := jsonList(sub["trailers"])
	out := []any{}
	for _, item := range e.Trailers {
		if item.Video == nil {
			if item.Keep < 1 || item.Keep > len(current) {
				return fmt.Errorf("trailer %d is not there to keep", item.Keep)
			}
			out = append(out, current[item.Keep-1])
			continue
		}
		assets := map[string]any{}
		for locale, asset := range item.Assets {
			assets[locale] = map[string]any{
				"title":     asset.Title,
				"imageList": []any{map[string]any{"fileName": asset.Thumbnail.Name, "description": asset.Title}},
			}
		}
		out = append(out, map[string]any{"videoFileName": item.Video.Name, "trailerAssets": assets})
	}
	sub["trailers"] = out
	return nil
}

// dropsMedia reports whether the edits take away more published media than one
// item: two or more images or trailers anywhere in the app, or the last of a
// kind. A replaced item counts, because its original is gone just the same.
func (e *microsoftEdits) dropsMedia(before microsoftSubmission) bool {
	dropped, emptied := 0, false
	count := func(had, kept, left int) {
		dropped += had - kept
		emptied = emptied || had > 0 && left == 0
	}
	if e.SetTrailers {
		kept := 0
		for _, item := range e.Trailers {
			if item.Video == nil {
				kept++
			}
		}
		count(len(jsonList(before["trailers"])), kept, len(e.Trailers))
	}
	for locale, edit := range e.Listings {
		images := jsonList(before.baseListing(locale)["images"])
		for kind, items := range edit.Images {
			kept := 0
			for _, item := range items {
				if item.File == nil {
					kept++
				}
			}
			count(len(imagesOfType(images, kind)), kept, len(items))
		}
	}
	return dropped > 1 || emptied
}

// --- what each kind of app has ---

// microsoftSchema is what one kind of app lets an edit change. Packaged apps and
// MSI/EXE apps differ in their fields, limits and image types, and share the
// code that validates, arranges and describes them.
type microsoftSchema struct {
	fields  []microsoftListingField
	details []microsoftDetailField
	images  []microsoftImageRule
	// elsewhere explains the listing fields people will ask for that cannot be
	// changed here.
	elsewhere map[string]string
	// required names the fields a new listing cannot do without.
	required []string
	// describe renders the changes to details that are no plain values, by key.
	describe map[string]func(from, to any) []string
}

// microsoftTarget is what a write changes: the published version of a packaged
// app, or the draft of an MSI or EXE app.
type microsoftTarget struct {
	schema *microsoftSchema
	// sub is the current content, in the shape of a packaged app's submission.
	sub microsoftSubmission
	// matches reports whether an image already there is known to be the file.
	matches func(MicrosoftImage, *microsoftFile) bool
	// preview stages the edits, or reports that there is nothing to do.
	preview func(tool, heading string, edits microsoftEdits, warnings []string, scopedDelete bool) (WriteResult, error)
}

// openTarget loads a target. Handlers call it once their own arguments are
// known to be good, because it makes the first request.
type openTarget func() (*microsoftTarget, error)

// microsoftDetailField is one app-level property: its argument name, and its
// key in the content an edit is applied to.
type microsoftDetailField struct{ name, key string }

const elsewherePrivacy = "can only be changed in Partner Center, under Properties — the API ignores it for packaged apps"

var packagedSchema = &microsoftSchema{
	fields: microsoftListingFields, details: microsoftDetailFields, images: microsoftImageRules,
	elsewhere: map[string]string{"privacy_policy": elsewherePrivacy, "support_contact": elsewherePrivacy, "website": elsewherePrivacy},
	required:  []string{"title", "description"},
}

// microsoftListingField describes one editable text field of a listing.
type microsoftListingField struct {
	// Name is how arguments, JSON files and sync directories spell it.
	Name string
	// Key is the API's name.
	Key  string
	List bool
	// Limit is the most characters, per item for a list. Zero means Microsoft
	// publishes none.
	Limit int
	// Items is the most entries in a list.
	Items int
	// Words is the most different words across all entries of a list.
	Words int
	// Required says why the field cannot be empty. Empty means it can.
	Required string
}

const (
	requiredByStore = "the Store requires one"
	requiredTitle   = "it has to be one of the names reserved for the app"
)

// The limits are the ones Microsoft documents for the same fields in Partner
// Center: https://learn.microsoft.com/en-us/windows/apps/publish/publish-your-app/msix/add-and-edit-store-listing-info
var microsoftListingFields = []microsoftListingField{
	{Name: "title", Key: "title", Required: requiredTitle},
	{Name: "description", Key: "description", Limit: 10000, Required: requiredByStore},
	{Name: "short_description", Key: "shortDescription", Limit: 1000},
	{Name: "release_notes", Key: "releaseNotes", Limit: 1500},
	{Name: "features", Key: "features", List: true, Limit: 200, Items: 20},
	{Name: "keywords", Key: "keywords", List: true},
	{Name: "short_title", Key: "shortTitle", Limit: 50},
	{Name: "sort_title", Key: "sortTitle", Limit: 255},
	{Name: "voice_title", Key: "voiceTitle", Limit: 255},
	{Name: "developed_by", Key: "devStudio"},
	{Name: "copyright", Key: "copyrightAndTrademarkInfo"},
	{Name: "license_terms", Key: "licenseTerms"},
	{Name: "minimum_hardware", Key: "minimumHardware", List: true, Limit: 200, Items: 11},
	{Name: "recommended_hardware", Key: "recommendedHardware", List: true, Limit: 200, Items: 11},
}

func (s *microsoftSchema) field(name string) (microsoftListingField, error) {
	var names []string
	for _, field := range s.fields {
		if field.Name == name {
			return field, nil
		}
		names = append(names, field.Name)
	}
	if why := s.elsewhere[name]; why != "" {
		return microsoftListingField{}, fmt.Errorf("%s %s", name, why)
	}
	return microsoftListingField{}, fmt.Errorf("unknown listing field %q — use one of %s", name, strings.Join(names, ", "))
}

// check validates a value for one locale.
func (f microsoftListingField) check(locale string, value any) error {
	items, list := value.([]string)
	if !list {
		items = []string{value.(string)}
	}
	if f.Items > 0 && len(items) > f.Items {
		return fmt.Errorf("%s %s has %d entries; the limit is %d", locale, f.Name, len(items), f.Items)
	}
	for i, item := range items {
		at := f.Name
		if list {
			at = fmt.Sprintf("%s entry %d", f.Name, i+1)
			if strings.TrimSpace(item) == "" {
				return fmt.Errorf("%s %s is empty", locale, at)
			}
		}
		if n := utf8.RuneCountInString(item); f.Limit > 0 && n > f.Limit {
			return fmt.Errorf("%s %s is %d characters; the limit is %d", locale, at, n, f.Limit)
		}
	}
	if f.Required != "" && items[0] == "" {
		return fmt.Errorf("%s %s cannot be cleared — %s", locale, f.Name, f.Required)
	}
	if f.Words > 0 {
		words := map[string]bool{}
		for _, word := range strings.Fields(strings.ToLower(strings.Join(items, " "))) {
			words[word] = true
		}
		if len(words) > f.Words {
			return fmt.Errorf("%s %s use %d different words in total; the limit is %d", locale, f.Name, len(words), f.Words)
		}
	}
	return nil
}

// setField validates a listing field and records it as an edit. An empty value
// clears the field.
func (e *microsoftListingEdit) setField(locale string, field microsoftListingField, value any) error {
	if err := field.check(locale, value); err != nil {
		return err
	}
	if e.Fields == nil {
		e.Fields = map[string]any{}
	}
	if items, ok := value.([]string); ok {
		// The JSON shape, so that a preview and a decoded payload behave alike.
		list := make([]any, 0, len(items))
		for _, item := range items {
			list = append(list, item)
		}
		value = list
	}
	e.Fields[field.Key] = value
	return nil
}

var (
	microsoftLocalePattern   = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
	microsoftMarketPattern   = regexp.MustCompile(`^[A-Z]{2}$`)
	microsoftCategoryPattern = regexp.MustCompile(`^[A-Za-z0-9]+(_[A-Za-z0-9]+)?$`)
)

// --- describing a change ---

// describeEdits lists what the edits change between two submissions, one line
// each. It compares rather than repeating the request, so fields that already
// hold the requested value are left out.
func (e *microsoftEdits) describeEdits(schema *microsoftSchema, before, after microsoftSubmission) []string {
	var out []string
	for _, locale := range slices.Sorted(maps.Keys(e.Listings)) {
		edit := e.Listings[locale]
		if edit.Add {
			out = append(out, fmt.Sprintf("%s: new listing", locale))
		}
		was, is := before.baseListing(locale), after.baseListing(locale)
		for _, field := range schema.fields {
			if _, ok := edit.Fields[field.Key]; !ok {
				continue
			}
			if from, to := fieldText(was[field.Key]), fieldText(is[field.Key]); from != to {
				out = append(out, describeChange(listingChange{Locale: locale, Field: field.Name, From: from, To: to}))
			}
		}
		for _, kind := range slices.Sorted(maps.Keys(edit.Images)) {
			out = append(out, describeImageSet(locale, kind, jsonList(was["images"]), edit.Images[kind])...)
		}
	}
	for _, field := range schema.details {
		if _, ok := e.Properties[field.key]; !ok {
			continue
		}
		if describe := schema.describe[field.key]; describe != nil {
			out = append(out, describe(before[field.key], after[field.key])...)
			continue
		}
		from, to := fieldText(before[field.key]), fieldText(after[field.key])
		switch {
		case from == to:
		case field.name == "certification_notes":
			// Testers are often given a login here, and a preview ends up in
			// the audit log.
			out = append(out, fmt.Sprintf("%s: %d → %d characters (text not shown)", field.name, utf8.RuneCountInString(from), utf8.RuneCountInString(to)))
		default:
			out = append(out, fmt.Sprintf("%s: %s → %s", field.name, truncate(from, 60), truncate(to, 60)))
		}
	}
	if len(e.ExcludeMarkets) > 0 {
		out = append(out, "stop selling in: "+strings.Join(e.ExcludeMarkets, ", "))
	}
	if len(e.IncludeMarkets) > 0 {
		out = append(out, "start selling, at the base price, in: "+strings.Join(e.IncludeMarkets, ", "))
	}
	if e.Prices != nil {
		out = append(out, e.Prices.describe(before)...)
	}
	if e.SetTrailers {
		out = append(out, e.describeTrailers(jsonList(before["trailers"]))...)
	}
	if e.Packages != nil {
		out = append(out, e.Packages.describe(before)...)
	}
	return out
}

// fieldText renders a field value for a preview line.
func fieldText(v any) string {
	switch v := canonicalJSON(v).(type) {
	case nil:
		return ""
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			parts = append(parts, fmt.Sprint(item))
		}
		return strings.Join(parts, " | ")
	default:
		return fmt.Sprint(v)
	}
}

func describeImageSet(locale, kind string, images []any, items []microsoftImageItem) []string {
	current := imagesOfType(images, kind)
	out := []string{fmt.Sprintf("%s %s, in order:", locale, kind)}
	kept := map[int]bool{}
	for i, item := range items {
		if item.File != nil {
			out = append(out, fmt.Sprintf("  %d. upload %s", i+1, item.File.describe()))
			continue
		}
		kept[item.Keep] = true
		line := fmt.Sprintf("  %d. keep %s", i+1, current[item.Keep-1].label())
		if item.Keep != i+1 {
			line += fmt.Sprintf(" (was %d)", item.Keep)
		}
		if item.SetCaption {
			line += ", caption " + truncate(item.Caption, 60)
		}
		out = append(out, line)
	}
	for i, image := range current {
		if !kept[i+1] {
			out = append(out, fmt.Sprintf("  REMOVE %s", image.label()))
		}
	}
	return out
}

func (e *microsoftEdits) describeTrailers(current []any) []string {
	out := []string{"trailers, in order:"}
	kept := map[int]bool{}
	for i, item := range e.Trailers {
		if item.Video == nil {
			kept[item.Keep] = true
			out = append(out, fmt.Sprintf("  %d. keep %s", i+1, readTrailer(current[item.Keep-1], item.Keep).label()))
			continue
		}
		out = append(out, fmt.Sprintf("  %d. upload %s", i+1, item.Video.describe()))
		for _, locale := range slices.Sorted(maps.Keys(item.Assets)) {
			asset := item.Assets[locale]
			out = append(out, fmt.Sprintf("     %s: title %q, thumbnail %s", locale, asset.Title, asset.Thumbnail.describe()))
		}
	}
	for i := range current {
		if !kept[i+1] {
			out = append(out, fmt.Sprintf("  REMOVE %s", readTrailer(current[i], i+1).label()))
		}
	}
	return out
}
