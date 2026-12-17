package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// Microsoft Store listing text: reading it, and changing one locale.

// MicrosoftListingArgs reads the published store listing.
type MicrosoftListingArgs struct {
	AppID  string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Locale string `json:"locale,omitempty" jsonschema:"only this locale; omit for all of them"`
}

// MicrosoftListing is one locale's published listing text. The field names are
// the ones update_listing and sync_listing take.
type MicrosoftListing struct {
	Locale              string   `json:"locale"`
	Title               string   `json:"title,omitempty"`
	Description         string   `json:"description,omitempty"`
	ShortDescription    string   `json:"short_description,omitempty"`
	ReleaseNotes        string   `json:"release_notes,omitempty"`
	Features            []string `json:"features,omitempty"`
	Keywords            []string `json:"keywords,omitempty"`
	ShortTitle          string   `json:"short_title,omitempty"`
	SortTitle           string   `json:"sort_title,omitempty"`
	VoiceTitle          string   `json:"voice_title,omitempty"`
	DevelopedBy         string   `json:"developed_by,omitempty"`
	Copyright           string   `json:"copyright,omitempty"`
	LicenseTerms        string   `json:"license_terms,omitempty"`
	MinimumHardware     []string `json:"minimum_hardware,omitempty"`
	RecommendedHardware []string `json:"recommended_hardware,omitempty"`
	// Images counts the listing's images; `images` lists them.
	Images int `json:"images"`
}

// MicrosoftListingResult is the published listing text.
type MicrosoftListingResult struct {
	MicrosoftAppState
	Listings []MicrosoftListing `json:"listings"`
}

func (r MicrosoftListingResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows(r.Listings), []string{"locale", "title", "short_description", "release_notes", "images"}
}

func runMicrosoftListing(ctx context.Context, c *MicrosoftClient, args MicrosoftListingArgs) (MicrosoftListingResult, error) {
	state, sub, err := c.readPublished(ctx, args.AppID, nil)
	if err != nil {
		return MicrosoftListingResult{}, toolError("listing", err)
	}
	out := MicrosoftListingResult{MicrosoftAppState: state, Listings: []MicrosoftListing{}}
	locales, err := selectLocales(sub, args.Locale)
	if err != nil {
		return MicrosoftListingResult{}, err
	}
	for _, locale := range locales {
		var listing MicrosoftListing
		if err := packagedSchema.readFields(sub.baseListing(locale), &listing); err != nil {
			return MicrosoftListingResult{}, fmt.Errorf("read the %s listing: %w", locale, err)
		}
		listing.Locale, listing.Images = locale, len(sub.listingImages(locale))
		out.Listings = append(out.Listings, listing)
	}
	return out, nil
}

// readFields fills a result struct whose JSON names are the field names.
func (s *microsoftSchema) readFields(listing map[string]any, out any) error {
	fields := map[string]any{}
	for _, field := range s.fields {
		if value := listing[field.Key]; value != nil {
			fields[field.Name] = value
		}
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// selectLocales narrows a read to one locale. An app that was never published
// has none, which is not an error.
func selectLocales(sub microsoftSubmission, locale string) ([]string, error) {
	if sub == nil || locale == "" {
		return sub.locales(), nil
	}
	key, err := sub.requireLocale(locale)
	if err != nil {
		return nil, err
	}
	return []string{key}, nil
}

// MicrosoftUpdateListingArgs changes one locale's listing text.
type MicrosoftUpdateListingArgs struct {
	AppID               string   `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Locale              string   `json:"locale" jsonschema:"the locale to change, such as en-us"`
	Title               string   `json:"title,omitempty" jsonschema:"the display name, which must be one of the names reserved for the app"`
	Description         string   `json:"description,omitempty" jsonschema:"the description, at most 10000 characters"`
	ShortDescription    string   `json:"short_description,omitempty" jsonschema:"the short description, at most 1000 characters"`
	ReleaseNotes        string   `json:"release_notes,omitempty" jsonschema:"what is new in this version, at most 1500 characters"`
	Features            []string `json:"features,omitempty" jsonschema:"the complete feature list, at most 20 of 200 characters each"`
	Keywords            []string `json:"keywords,omitempty" jsonschema:"the complete list of search terms"`
	ShortTitle          string   `json:"short_title,omitempty" jsonschema:"a shorter name, at most 50 characters"`
	SortTitle           string   `json:"sort_title,omitempty" jsonschema:"an alternative name for sorting, at most 255 characters"`
	VoiceTitle          string   `json:"voice_title,omitempty" jsonschema:"an alternative name for voice commands, at most 255 characters"`
	DevelopedBy         string   `json:"developed_by,omitempty" jsonschema:"the developer name shown as Developed by"`
	Copyright           string   `json:"copyright,omitempty" jsonschema:"copyright and trademark information"`
	LicenseTerms        string   `json:"license_terms,omitempty" jsonschema:"additional license terms"`
	MinimumHardware     []string `json:"minimum_hardware,omitempty" jsonschema:"the complete minimum hardware list, at most 11 of 200 characters each"`
	RecommendedHardware []string `json:"recommended_hardware,omitempty" jsonschema:"the complete recommended hardware list, at most 11 of 200 characters each"`
	Clear               []string `json:"clear,omitempty" jsonschema:"names of fields to empty, such as release_notes; leaving a field out never clears it"`
	FromFile            string   `json:"from_file,omitempty" jsonschema:"read fields from a JSON file that uses these same names"`
	Confirm             string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

// microsoftListingRequest is a change to one locale's text, with the values
// given directly keyed by field name.
type microsoftListingRequest struct {
	locale   string
	texts    map[string]string
	lists    map[string][]string
	clear    []string
	fromFile string
}

func (a MicrosoftUpdateListingArgs) request() microsoftListingRequest {
	return microsoftListingRequest{
		locale: a.Locale, clear: a.Clear, fromFile: a.FromFile,
		texts: map[string]string{
			"title": a.Title, "description": a.Description, "short_description": a.ShortDescription,
			"release_notes": a.ReleaseNotes, "short_title": a.ShortTitle, "sort_title": a.SortTitle,
			"voice_title": a.VoiceTitle, "developed_by": a.DevelopedBy, "copyright": a.Copyright,
			"license_terms": a.LicenseTerms,
		},
		lists: map[string][]string{
			"features": a.Features, "keywords": a.Keywords,
			"minimum_hardware": a.MinimumHardware, "recommended_hardware": a.RecommendedHardware,
		},
	}
}

// fields gathers the requested values by name from the arguments, the file and
// the list of fields to clear.
func (r microsoftListingRequest) fields(schema *microsoftSchema) (map[string]any, error) {
	out := map[string]any{}
	if r.fromFile != "" {
		data, err := os.ReadFile(expandHome(r.fromFile))
		if err != nil {
			return nil, fmt.Errorf("read listing file %q: %w", r.fromFile, err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("parse listing file %q: %w", r.fromFile, err)
		}
		for name, value := range raw {
			field, err := schema.field(name)
			if err != nil {
				return nil, fmt.Errorf("listing file %q: %w", r.fromFile, err)
			}
			if out[name], err = field.decode(value); err != nil {
				return nil, fmt.Errorf("listing file %q: %w", r.fromFile, err)
			}
		}
	}
	for name, value := range r.texts {
		if value != "" {
			out[name] = value
		}
	}
	for name, value := range r.lists {
		if len(value) > 0 {
			out[name] = value
		}
	}
	for _, name := range r.clear {
		field, err := schema.field(name)
		if err != nil {
			return nil, err
		}
		if _, set := out[name]; set {
			return nil, fmt.Errorf("%s is both set and cleared", name)
		}
		if out[name] = any(""); field.List {
			out[name] = []string{}
		}
	}
	return out, nil
}

// decode reads a JSON value as the field's type. An empty value is a request to
// clear the field, and null is neither that nor a value.
func (f microsoftListingField) decode(data json.RawMessage) (any, error) {
	if f.List {
		var items []string
		if err := json.Unmarshal(data, &items); err != nil || items == nil {
			return nil, fmt.Errorf("%s must be a list of strings", f.Name)
		}
		return items, nil
	}
	var text *string
	if err := json.Unmarshal(data, &text); err != nil || text == nil {
		return nil, fmt.Errorf("%s must be a string", f.Name)
	}
	return *text, nil
}

func runMicrosoftUpdateListing(ctx context.Context, c *MicrosoftClient, args MicrosoftUpdateListingArgs) (WriteResult, error) {
	const tool = "update_listing"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return updateListing(tool, packagedSchema, args.request(), c.packagedTarget(ctx, tool, args.AppID))
}

// updateListing previews a change to one locale's text.
func updateListing(tool string, schema *microsoftSchema, request microsoftListingRequest, open openTarget) (WriteResult, error) {
	fields, err := request.fields(schema)
	if err != nil {
		return WriteResult{}, err
	}
	if len(fields) == 0 {
		return WriteResult{}, fmt.Errorf("nothing to change — pass a listing field, --from-file or --clear")
	}
	target, err := open()
	if err != nil {
		return WriteResult{}, err
	}
	locale, err := target.sub.requireLocale(request.locale)
	if err != nil {
		return WriteResult{}, err
	}
	var edits microsoftEdits
	for _, field := range schema.fields {
		if value, ok := fields[field.Name]; ok {
			if err := edits.listing(locale).setField(locale, field, value); err != nil {
				return WriteResult{}, err
			}
		}
	}
	return target.preview(tool, "Update the "+locale+" listing", edits, nil, false)
}

// --- CLI front-end ---

var (
	microsoftListingArgs       MicrosoftListingArgs
	microsoftListingFormat     string
	microsoftUpdateListingArgs MicrosoftUpdateListingArgs
)

var microsoftListingCmd = &cobra.Command{
	Use:         "listing",
	Short:       "Show the published store listing text by locale",
	Annotations: mcpTool("listing"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftListingArgs, microsoftListingFormat, runMicrosoftListing)
	},
}

var microsoftSetListingCmd = &cobra.Command{
	Use:   "set",
	Short: "Change one locale's listing text (previews first; --confirm to apply)",
	Long: `Preview a change to one locale's listing text. Fields you leave out keep their
published value; to empty one, name it in --clear.

Confirming sends a new submission to certification.`,
	Example: `  rollout microsoft listing set --app 9NBLGGH4R315 --locale en-us \
    --release-notes "Faster startup" --feature "Works offline" --feature "Dark mode"
  rollout microsoft listing set --app 9NBLGGH4R315 --locale en-us --from-file listing.json
  rollout microsoft listing set --app 9NBLGGH4R315 --locale en-us --clear short_title`,
	Annotations: mcpTool("update_listing"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := refuseEmptyFlags(cmd); err != nil {
			return err
		}
		return runMicrosoftWrite(cmd, microsoftUpdateListingArgs, runMicrosoftUpdateListing)
	},
}

func init() {
	addMicrosoftAppFlag(microsoftListingCmd, &microsoftListingArgs.AppID)
	microsoftListingCmd.Flags().StringVar(&microsoftListingArgs.Locale, "locale", "", "only this locale")
	addFormatFlag(microsoftListingCmd, &microsoftListingFormat)

	a := &microsoftUpdateListingArgs
	addMicrosoftAppFlag(microsoftSetListingCmd, &a.AppID)
	f := microsoftSetListingCmd.Flags()
	f.StringVar(&a.Locale, "locale", "", "the locale to change, such as en-us")
	f.StringVar(&a.Title, "title", "", "display name; one of the names reserved for the app")
	f.StringVar(&a.Description, "description", "", "description (at most 10000 characters)")
	f.StringVar(&a.ShortDescription, "short-description", "", "short description (at most 1000 characters)")
	f.StringVar(&a.ReleaseNotes, "release-notes", "", "what is new in this version (at most 1500 characters)")
	f.StringArrayVar(&a.Features, "feature", nil, "a product feature; repeat for the complete list")
	f.StringArrayVar(&a.Keywords, "keyword", nil, "a search term; repeat for the complete list")
	f.StringVar(&a.ShortTitle, "short-title", "", "shorter name (at most 50 characters)")
	f.StringVar(&a.SortTitle, "sort-title", "", "alternative name for sorting (at most 255 characters)")
	f.StringVar(&a.VoiceTitle, "voice-title", "", "alternative name for voice commands (at most 255 characters)")
	f.StringVar(&a.DevelopedBy, "developed-by", "", "developer name shown as Developed by")
	f.StringVar(&a.Copyright, "copyright", "", "copyright and trademark information")
	f.StringVar(&a.LicenseTerms, "license-terms", "", "additional license terms")
	f.StringArrayVar(&a.MinimumHardware, "minimum-hardware", nil, "a minimum hardware requirement; repeat for the complete list")
	f.StringArrayVar(&a.RecommendedHardware, "recommended-hardware", nil, "a recommended hardware requirement; repeat for the complete list")
	f.StringSliceVar(&a.Clear, "clear", nil, "fields to empty, such as release_notes,keywords")
	f.StringVar(&a.FromFile, "from-file", "", "read the fields from a JSON file")
	addConfirmFlag(microsoftSetListingCmd, &a.Confirm)
	microsoftListingCmd.AddCommand(microsoftSetListingCmd)
}
