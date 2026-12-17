package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
)

// Listing text of MSI and EXE apps. Reads and writes both work on the draft,
// which is all the API shows.

// ExeDraftState says what a read of an MSI or EXE app describes.
type ExeDraftState struct {
	AppID string `json:"app_id"`
	// ActiveSubmissionID is the submission in progress. The draft cannot be
	// changed until it is through.
	ActiveSubmissionID string `json:"active_submission_id,omitempty"`
	// ReadyToSubmit is whether Partner Center considers the draft complete.
	ReadyToSubmit bool   `json:"ready_to_submit"`
	Message       string `json:"message,omitempty"`
}

func (s ExeDraftState) completeness() string { return s.Message }

const exeDraftMessage = "this is the draft — the API cannot show the published version of an MSI or EXE app"

// readExe loads the draft and its state for a read.
func (c *MicrosoftClient) readExe(ctx context.Context, appID string) (ExeDraftState, *exeDraft, error) {
	state, err := c.readExeState(ctx, appID)
	if err != nil {
		return ExeDraftState{}, nil, err
	}
	draft, err := c.readExeDraft(ctx, state.AppID)
	return state, draft, err
}

func (c *MicrosoftClient) readExeState(ctx context.Context, appID string) (ExeDraftState, error) {
	appID, err := resolveExeAppID(appID)
	if err != nil {
		return ExeDraftState{}, err
	}
	status, err := c.exeStatus(ctx, appID)
	if err != nil {
		return ExeDraftState{}, err
	}
	state := ExeDraftState{AppID: appID, ReadyToSubmit: status.IsReady, Message: exeDraftMessage}
	if status.active {
		state.ActiveSubmissionID = status.SubmissionID
		state.Message += fmt.Sprintf("; submission %s is in progress", status.SubmissionID)
	}
	return state, nil
}

// ExeListingArgs reads the listing text in the draft.
type ExeListingArgs struct {
	AppID  string `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	Locale string `json:"locale,omitempty" jsonschema:"only this locale; omit for all of them"`
}

// ExeListing is one locale's listing text in the draft. The field names are the
// ones update_exe_listing and sync_exe_listing take.
type ExeListing struct {
	Locale           string   `json:"locale"`
	Description      string   `json:"description,omitempty"`
	ShortDescription string   `json:"short_description,omitempty"`
	ReleaseNotes     string   `json:"release_notes,omitempty"`
	Features         []string `json:"features,omitempty"`
	Keywords         []string `json:"keywords,omitempty"`
	SortTitle        string   `json:"sort_title,omitempty"`
	DevelopedBy      string   `json:"developed_by,omitempty"`
	Copyright        string   `json:"copyright,omitempty"`
	LicenseTerms     string   `json:"license_terms,omitempty"`
	ContactInfo      string   `json:"contact_info,omitempty"`
	// Images counts the listing's images; `exe images` lists them.
	Images int `json:"images"`
}

// ExeListingResult is the listing text in the draft.
type ExeListingResult struct {
	ExeDraftState
	Listings []ExeListing `json:"listings"`
}

func (r ExeListingResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows(r.Listings), []string{"locale", "short_description", "release_notes", "images"}
}

func runExeListing(ctx context.Context, c *MicrosoftClient, args ExeListingArgs) (ExeListingResult, error) {
	state, draft, err := c.readExe(ctx, args.AppID)
	if err != nil {
		return ExeListingResult{}, toolError("exe_listing", err)
	}
	locales, err := selectLocales(draft.content, args.Locale)
	if err != nil {
		return ExeListingResult{}, err
	}
	out := ExeListingResult{ExeDraftState: state, Listings: []ExeListing{}}
	for _, locale := range locales {
		var listing ExeListing
		if err := exeSchema.readFields(draft.content.baseListing(locale), &listing); err != nil {
			return ExeListingResult{}, fmt.Errorf("read the %s listing: %w", locale, err)
		}
		listing.Locale, listing.Images = locale, len(draft.content.listingImages(locale))
		out.Listings = append(out.Listings, listing)
	}
	return out, nil
}

// ExeUpdateListingArgs changes one locale's listing text in the draft.
type ExeUpdateListingArgs struct {
	AppID            string   `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	Locale           string   `json:"locale" jsonschema:"the locale to change, such as en-us"`
	Description      string   `json:"description,omitempty" jsonschema:"the description, at most 10000 characters"`
	ShortDescription string   `json:"short_description,omitempty" jsonschema:"the short description, at most 1000 characters"`
	ReleaseNotes     string   `json:"release_notes,omitempty" jsonschema:"what is new in this version, at most 1500 characters"`
	Features         []string `json:"features,omitempty" jsonschema:"the complete feature list, at most 20 of 200 characters each"`
	Keywords         []string `json:"keywords,omitempty" jsonschema:"the complete list of search terms, at most 7 of 30 characters each"`
	SortTitle        string   `json:"sort_title,omitempty" jsonschema:"an alternative name for sorting"`
	DevelopedBy      string   `json:"developed_by,omitempty" jsonschema:"the developer name shown as Developed by, at most 255 characters"`
	Copyright        string   `json:"copyright,omitempty" jsonschema:"copyright and trademark information, at most 200 characters"`
	LicenseTerms     string   `json:"license_terms,omitempty" jsonschema:"applicable license terms, at most 10000 characters"`
	ContactInfo      string   `json:"contact_info,omitempty" jsonschema:"contact information, at most 200 characters"`
	Clear            []string `json:"clear,omitempty" jsonschema:"names of fields to empty, such as release_notes; leaving a field out never clears it"`
	FromFile         string   `json:"from_file,omitempty" jsonschema:"read fields from a JSON file that uses these same names"`
	Confirm          string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runExeUpdateListing(ctx context.Context, c *MicrosoftClient, args ExeUpdateListingArgs) (WriteResult, error) {
	const tool = "update_exe_listing"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return updateListing(tool, exeSchema, microsoftListingRequest{
		locale: args.Locale, clear: args.Clear, fromFile: args.FromFile,
		texts: map[string]string{
			"description": args.Description, "short_description": args.ShortDescription, "release_notes": args.ReleaseNotes,
			"sort_title": args.SortTitle, "developed_by": args.DevelopedBy, "copyright": args.Copyright,
			"license_terms": args.LicenseTerms, "contact_info": args.ContactInfo,
		},
		lists: map[string][]string{"features": args.Features, "keywords": args.Keywords},
	}, c.exeTarget(ctx, tool, args.AppID))
}

// ExeSyncListingArgs reconciles a metadata directory with the draft. Its fields
// are those of MicrosoftSyncListingArgs, which it is converted to.
type ExeSyncListingArgs struct {
	AppID         string   `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	Dir           string   `json:"dir" jsonschema:"the metadata directory: <locale>/description.txt, <locale>/images/Screenshot/*.png"`
	Locales       []string `json:"locales,omitempty" jsonschema:"only these locales; omit for every locale directory"`
	Images        bool     `json:"images,omitempty" jsonschema:"also sync images; text only by default"`
	DeleteMissing bool     `json:"delete_missing,omitempty" jsonschema:"remove images from the draft that the directory does not contain; needs images"`
	AddLocales    bool     `json:"add_locales,omitempty" jsonschema:"create listings for directories whose locale the app does not have yet"`
	Confirm       string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runExeSyncListing(ctx context.Context, c *MicrosoftClient, args ExeSyncListingArgs) (WriteResult, error) {
	const tool = "sync_exe_listing"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return syncListing(tool, exeSchema, MicrosoftSyncListingArgs(args), c.exeTarget(ctx, tool, args.AppID))
}

// --- CLI front-end ---

var (
	exeListingArgs       ExeListingArgs
	exeListingFormat     string
	exeUpdateListingArgs ExeUpdateListingArgs
	exeSyncListingArgs   ExeSyncListingArgs
)

var microsoftExeCmd = &cobra.Command{
	Use:   "exe",
	Short: "Manage MSI and EXE apps, whose changes go to a draft",
	Long: `Manage MSI and EXE apps. They have an API of their own, which needs the
account's seller ID (see ` + "`rollout config microsoft set-seller-id`" + `) and names
apps by product ID.

Changes are saved in the app's draft. ` + "`submission submit`" + ` sends the draft to
certification.`,
}

var exeListingCmd = &cobra.Command{
	Use:         "listing",
	Short:       "Show the listing text in the draft by locale",
	Annotations: mcpTool("exe_listing"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, exeListingArgs, exeListingFormat, runExeListing)
	},
}

var exeSetListingCmd = &cobra.Command{
	Use:   "set",
	Short: "Change one locale's listing text in the draft (previews first; --confirm to apply)",
	Long: `Preview a change to one locale's listing text. Fields you leave out keep their
value; to empty one, name it in --clear.

Confirming saves the change in the draft and does not submit it.`,
	Example: `  rollout microsoft exe listing set --app 12345678-1234-1234-1234-123456789012 \
    --locale en-us --release-notes "Faster startup"`,
	Annotations: mcpTool("update_exe_listing"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := refuseEmptyFlags(cmd); err != nil {
			return err
		}
		return runMicrosoftWrite(cmd, exeUpdateListingArgs, runExeUpdateListing)
	},
}

var exeSyncListingCmd = &cobra.Command{
	Use:   "sync",
	Short: "Reconcile a metadata directory with the draft (previews first; --confirm to apply)",
	Long: `Preview the changes from a metadata directory with one folder per locale:

metadata/microsoft/
└── en-us/
    ├── description.txt
    ├── release_notes.txt
    ├── license_terms.txt
    ├── features.txt          one per line
    ├── keywords.txt          one per line
    └── images/
        ├── StoreLogoSquare.png
        └── Screenshot/
            ├── 01.png
            └── 02.png

Files you leave out change nothing, and an empty file clears its field. Image
files are ordered by name. Confirming saves the changes in the draft and does not
submit it.`,
	Example:     "  rollout microsoft exe listing sync --app 12345678-1234-1234-1234-123456789012 --dir metadata/microsoft --images",
	Annotations: mcpTool("sync_exe_listing"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, exeSyncListingArgs, runExeSyncListing)
	},
}

func addExeAppFlag(cmd *cobra.Command, dst *string) {
	cmd.Flags().StringVar(dst, "app", "", "product ID of the app, a GUID from its address in Partner Center")
}

func init() {
	addExeAppFlag(exeListingCmd, &exeListingArgs.AppID)
	exeListingCmd.Flags().StringVar(&exeListingArgs.Locale, "locale", "", "only this locale")
	addFormatFlag(exeListingCmd, &exeListingFormat)

	a := &exeUpdateListingArgs
	addExeAppFlag(exeSetListingCmd, &a.AppID)
	f := exeSetListingCmd.Flags()
	f.StringVar(&a.Locale, "locale", "", "the locale to change, such as en-us")
	f.StringVar(&a.Description, "description", "", "description (at most 10000 characters)")
	f.StringVar(&a.ShortDescription, "short-description", "", "short description (at most 1000 characters)")
	f.StringVar(&a.ReleaseNotes, "release-notes", "", "what is new in this version (at most 1500 characters)")
	f.StringArrayVar(&a.Features, "feature", nil, "a product feature; repeat for the complete list")
	f.StringArrayVar(&a.Keywords, "keyword", nil, "a search term; repeat for the complete list (at most 7)")
	f.StringVar(&a.SortTitle, "sort-title", "", "alternative name for sorting")
	f.StringVar(&a.DevelopedBy, "developed-by", "", "developer name shown as Developed by")
	f.StringVar(&a.Copyright, "copyright", "", "copyright and trademark information")
	f.StringVar(&a.LicenseTerms, "license-terms", "", "applicable license terms")
	f.StringVar(&a.ContactInfo, "contact-info", "", "contact information")
	f.StringSliceVar(&a.Clear, "clear", nil, "fields to empty, such as release_notes,keywords")
	f.StringVar(&a.FromFile, "from-file", "", "read the fields from a JSON file")
	addConfirmFlag(exeSetListingCmd, &a.Confirm)

	s := &exeSyncListingArgs
	addExeAppFlag(exeSyncListingCmd, &s.AppID)
	f = exeSyncListingCmd.Flags()
	f.StringVar(&s.Dir, "dir", "", "metadata directory with one folder per locale")
	f.StringSliceVar(&s.Locales, "locale", nil, "only these locales")
	f.BoolVar(&s.Images, "images", false, "also sync images")
	f.BoolVar(&s.DeleteMissing, "delete-missing", false, "with --images, remove images the directory does not have")
	f.BoolVar(&s.AddLocales, "add-locales", false, "create listings for locales the app does not have yet")
	addConfirmFlag(exeSyncListingCmd, &s.Confirm)

	exeListingCmd.AddCommand(exeSetListingCmd, exeSyncListingCmd)
	microsoftExeCmd.AddCommand(exeListingCmd, exeImagesCmd, exeDetailsCmd, exePackagesCmd, exeSubmissionCmd)
}
