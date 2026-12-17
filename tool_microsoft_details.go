package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// Microsoft Store app-level properties: category, declarations, visibility,
// market availability and publication timing. Prices and packages live in the
// same submission but are not touched here.

// microsoftDetailFields maps each property to its argument name, in the order a
// preview shows them.
var microsoftDetailFields = []struct{ name, key string }{
	{"category", "applicationCategory"},
	{"visibility", "visibility"},
	{"publish_mode", "targetPublishMode"},
	{"publish_at", "targetPublishDate"},
	{"certification_notes", "notesForCertification"},
	{"hardware_preferences", "hardwarePreferences"},
	{"automatic_backup", "automaticBackupEnabled"},
	{"removable_media", "canInstallOnRemovableMedia"},
	{"game_dvr", "isGameDvrEnabled"},
	{"external_purchases", "hasExternalInAppProducts"},
	{"accessibility_tested", "meetAccessibilityGuidelines"},
}

// MicrosoftDetailsArgs reads the published app properties.
type MicrosoftDetailsArgs struct {
	AppID string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
}

// MicrosoftDetailsResult is the published app properties.
type MicrosoftDetailsResult struct {
	MicrosoftAppState
	Category           string `json:"category,omitempty"`
	Visibility         string `json:"visibility,omitempty"`
	PublishMode        string `json:"publish_mode,omitempty"`
	PublishAt          string `json:"publish_at,omitempty"`
	CertificationNotes string `json:"certification_notes,omitempty"`
	// ExcludedMarkets are the markets the app is not sold in. MarketsWithPrice
	// have a price of their own, which market changes never touch.
	ExcludedMarkets  []string `json:"excluded_markets"`
	MarketsWithPrice []string `json:"markets_with_own_price"`

	HardwarePreferences []string `json:"hardware_preferences"`
	AutomaticBackup     bool     `json:"automatic_backup"`
	RemovableMedia      bool     `json:"removable_media"`
	GameDVR             bool     `json:"game_dvr"`
	ExternalPurchases   bool     `json:"external_purchases"`
	AccessibilityTested bool     `json:"accessibility_tested"`
}

func (r MicrosoftDetailsResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows([]MicrosoftDetailsResult{r}), []string{"app_id", "name", "category", "visibility", "publish_mode", "publish_at"}
}

func runMicrosoftDetails(ctx context.Context, c *MicrosoftClient, args MicrosoftDetailsArgs) (MicrosoftDetailsResult, error) {
	state, sub, err := c.readPublished(ctx, args.AppID)
	if err != nil {
		return MicrosoftDetailsResult{}, toolError("details", err)
	}
	flag := func(key string) bool { on, _ := sub[key].(bool); return on }
	out := MicrosoftDetailsResult{
		MicrosoftAppState: state,
		Category:          sub.text("applicationCategory"), Visibility: sub.text("visibility"),
		PublishMode: sub.text("targetPublishMode"), CertificationNotes: sub.text("notesForCertification"),
		HardwarePreferences: []string{},
		AutomaticBackup:     flag("automaticBackupEnabled"), RemovableMedia: flag("canInstallOnRemovableMedia"),
		GameDVR: flag("isGameDvrEnabled"), ExternalPurchases: flag("hasExternalInAppProducts"),
		AccessibilityTested: flag("meetAccessibilityGuidelines"),
	}
	if out.PublishMode == "SpecificDate" {
		out.PublishAt = sub.text("targetPublishDate")
	}
	for _, item := range jsonList(sub["hardwarePreferences"]) {
		out.HardwarePreferences = append(out.HardwarePreferences, jsonText(item))
	}
	excluded, ownPrice := sub.marketCodes()
	out.ExcludedMarkets = append([]string{}, excluded...)
	out.MarketsWithPrice = append([]string{}, ownPrice...)
	return out, nil
}

// MicrosoftUpdateDetailsArgs changes app properties.
type MicrosoftUpdateDetailsArgs struct {
	AppID               string   `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Category            string   `json:"category,omitempty" jsonschema:"the category as the API spells it, such as BooksAndReference_EReader"`
	Visibility          string   `json:"visibility,omitempty" jsonschema:"public, private or hidden"`
	PublishMode         string   `json:"publish_mode,omitempty" jsonschema:"immediate publishes after certification; manual waits for you in Partner Center"`
	PublishAt           string   `json:"publish_at,omitempty" jsonschema:"hold publication until this time, such as 2027-03-01T09:00:00Z"`
	CertificationNotes  string   `json:"certification_notes,omitempty" jsonschema:"notes for the certification testers, such as a test account"`
	HardwarePreferences []string `json:"hardware_preferences,omitempty" jsonschema:"the complete list, from Touch, Keyboard, Mouse, Camera, NfcHce, Nfc, BluetoothLE and Telephony"`
	AutomaticBackup     *bool    `json:"automatic_backup,omitempty" jsonschema:"let Windows back up the app's data to OneDrive"`
	RemovableMedia      *bool    `json:"removable_media,omitempty" jsonschema:"allow installation on removable storage"`
	GameDVR             *bool    `json:"game_dvr,omitempty" jsonschema:"allow recording and broadcasting of game clips"`
	ExternalPurchases   *bool    `json:"external_purchases,omitempty" jsonschema:"declare that the app sells through something other than the Store"`
	AccessibilityTested *bool    `json:"accessibility_tested,omitempty" jsonschema:"declare that the app was tested against accessibility guidelines"`
	ExcludeMarkets      []string `json:"exclude_markets,omitempty" jsonschema:"stop selling in these markets, as two-letter country codes"`
	IncludeMarkets      []string `json:"include_markets,omitempty" jsonschema:"sell again, at the base price, in these excluded markets"`
	Clear               []string `json:"clear,omitempty" jsonschema:"fields to empty: certification_notes or hardware_preferences"`
	Confirm             string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

var (
	microsoftVisibilities = []string{"Public", "Private", "Hidden"}
	microsoftHardware     = []string{"Touch", "Keyboard", "Mouse", "Camera", "NfcHce", "Nfc", "BluetoothLE", "Telephony"}
)

// oneOf matches a value against a fixed list, ignoring case.
func oneOf(name, value string, allowed []string) (string, error) {
	for _, item := range allowed {
		if strings.EqualFold(item, strings.TrimSpace(value)) {
			return item, nil
		}
	}
	return "", fmt.Errorf("%s cannot be %q — use one of %s", name, value, strings.Join(allowed, ", "))
}

// properties validates the arguments that map to a submission field.
func (a MicrosoftUpdateDetailsArgs) properties(now time.Time) (map[string]any, error) {
	out := map[string]any{}
	var err error
	if a.Category != "" {
		if !microsoftCategoryPattern.MatchString(a.Category) {
			return nil, fmt.Errorf("category %q is not in the API's form, which joins category and subcategory like BooksAndReference_EReader", a.Category)
		}
		out["applicationCategory"] = a.Category
	}
	if a.Visibility != "" {
		if out["visibility"], err = oneOf("visibility", a.Visibility, microsoftVisibilities); err != nil {
			return nil, err
		}
	}
	if a.PublishMode != "" && a.PublishAt != "" {
		return nil, fmt.Errorf("pass either publish_mode or publish_at — a time is a mode of its own")
	}
	if a.PublishMode != "" {
		if out["targetPublishMode"], err = oneOf("publish_mode", a.PublishMode, []string{"Immediate", "Manual"}); err != nil {
			return nil, err
		}
	}
	if a.PublishAt != "" {
		at, err := time.Parse(time.RFC3339, a.PublishAt)
		if err != nil {
			return nil, fmt.Errorf("publish_at %q is not a time with a zone, such as 2027-03-01T09:00:00Z", a.PublishAt)
		}
		if !at.After(now) {
			return nil, fmt.Errorf("publish_at %s is in the past", a.PublishAt)
		}
		out["targetPublishMode"], out["targetPublishDate"] = "SpecificDate", at.UTC().Format(time.RFC3339)
	}
	if a.CertificationNotes != "" {
		out["notesForCertification"] = a.CertificationNotes
	}
	if len(a.HardwarePreferences) > 0 {
		list := []any{}
		for _, item := range a.HardwarePreferences {
			name, err := oneOf("hardware_preferences", item, microsoftHardware)
			if err != nil {
				return nil, err
			}
			if !slices.Contains(list, any(name)) {
				list = append(list, name)
			}
		}
		out["hardwarePreferences"] = list
	}
	for key, value := range map[string]*bool{
		"automaticBackupEnabled": a.AutomaticBackup, "canInstallOnRemovableMedia": a.RemovableMedia,
		"isGameDvrEnabled": a.GameDVR, "hasExternalInAppProducts": a.ExternalPurchases,
		"meetAccessibilityGuidelines": a.AccessibilityTested,
	} {
		if value != nil {
			out[key] = *value
		}
	}
	for _, name := range a.Clear {
		var key string
		var empty any
		switch name {
		case "certification_notes":
			key, empty = "notesForCertification", ""
		case "hardware_preferences":
			key, empty = "hardwarePreferences", []any{}
		default:
			return nil, fmt.Errorf("%q cannot be cleared — only certification_notes and hardware_preferences can", name)
		}
		if _, set := out[key]; set {
			return nil, fmt.Errorf("%s is both set and cleared", name)
		}
		out[key] = empty
	}
	return out, nil
}

// marketEdits resolves the requested market changes against the published ones,
// dropping those already in effect.
func marketEdits(sub microsoftSubmission, exclude, include []string) (off, on []string, err error) {
	excluded, ownPrice := sub.marketCodes()
	clean := func(codes []string) ([]string, error) {
		var out []string
		for _, code := range codes {
			code = strings.ToUpper(strings.TrimSpace(code))
			if !microsoftMarketPattern.MatchString(code) {
				return nil, fmt.Errorf("market %q is not a two-letter country code", code)
			}
			if !slices.Contains(out, code) {
				out = append(out, code)
			}
		}
		slices.Sort(out)
		return out, nil
	}
	if exclude, err = clean(exclude); err != nil {
		return nil, nil, err
	}
	if include, err = clean(include); err != nil {
		return nil, nil, err
	}
	// Without a base price, only markets with their own one sell the app.
	noBase := jsonObject(sub["pricing"])["priceId"] == microsoftNotAvailable
	for _, code := range exclude {
		switch {
		case slices.Contains(include, code):
			return nil, nil, fmt.Errorf("market %s is both excluded and included", code)
		case slices.Contains(ownPrice, code):
			return nil, nil, fmt.Errorf("market %s has its own price, which excluding it would erase — change that market in Partner Center", code)
		case !slices.Contains(excluded, code) && !noBase:
			off = append(off, code)
		}
	}
	for _, code := range include {
		if slices.Contains(excluded, code) || noBase && !slices.Contains(ownPrice, code) {
			on = append(on, code)
		}
	}
	if len(on) > 0 && noBase {
		return nil, nil, fmt.Errorf("the app has no base price to sell at in %s — set one in Partner Center", strings.Join(on, ", "))
	}
	return off, on, nil
}

func runMicrosoftUpdateDetails(ctx context.Context, c *MicrosoftClient, args MicrosoftUpdateDetailsArgs) (WriteResult, error) {
	const tool = "update_details"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	appID, err := resolveMicrosoftAppID(args.AppID)
	if err != nil {
		return WriteResult{}, err
	}
	edits := microsoftEdits{}
	if edits.Properties, err = args.properties(time.Now()); err != nil {
		return WriteResult{}, err
	}
	if len(edits.Properties) == 0 && len(args.ExcludeMarkets) == 0 && len(args.IncludeMarkets) == 0 {
		return WriteResult{}, fmt.Errorf("nothing to change — pass at least one property")
	}
	base, err := c.writableBase(ctx, appID)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	if edits.ExcludeMarkets, edits.IncludeMarkets, err = marketEdits(base.sub, args.ExcludeMarkets, args.IncludeMarkets); err != nil {
		return WriteResult{}, err
	}
	return c.previewMicrosoftWrite(tool, appID, "Update the properties", base, edits, nil, false)
}

// --- CLI front-end ---

var (
	microsoftDetailsArgs       MicrosoftDetailsArgs
	microsoftDetailsFormat     string
	microsoftUpdateDetailsArgs MicrosoftUpdateDetailsArgs
)

var microsoftDetailsCmd = &cobra.Command{
	Use:         "details",
	Short:       "Show category, declarations, visibility, markets and publication timing",
	Annotations: mcpTool("details"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftDetailsArgs, microsoftDetailsFormat, runMicrosoftDetails)
	},
}

var microsoftSetDetailsCmd = &cobra.Command{
	Use:   "set",
	Short: "Change app properties (previews first; --confirm to apply)",
	Long: `Preview a change to the app's properties. Whatever you leave out keeps its
published value.

The website, support contact and privacy policy of a packaged app can only be
changed in Partner Center: the API ignores them.`,
	Example: `  rollout microsoft details set --app 9NBLGGH4R315 --category Productivity
  rollout microsoft details set --app 9NBLGGH4R315 --publish-mode manual --game-dvr=false
  rollout microsoft details set --app 9NBLGGH4R315 --exclude-market BR,IN`,
	Annotations: mcpTool("update_details"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := refuseEmptyFlags(cmd); err != nil {
			return err
		}
		args := microsoftUpdateDetailsArgs
		// A boolean flag is false whether it was given or not; only a given one
		// is a change.
		for name, dst := range map[string]**bool{
			"automatic-backup": &args.AutomaticBackup, "removable-media": &args.RemovableMedia,
			"game-dvr": &args.GameDVR, "external-purchases": &args.ExternalPurchases,
			"accessibility-tested": &args.AccessibilityTested,
		} {
			if cmd.Flags().Changed(name) {
				on, err := cmd.Flags().GetBool(name)
				if err != nil {
					return err
				}
				*dst = &on
			}
		}
		return runMicrosoftWrite(cmd, args, runMicrosoftUpdateDetails)
	},
}

func init() {
	addMicrosoftAppFlag(microsoftDetailsCmd, &microsoftDetailsArgs.AppID)
	addFormatFlag(microsoftDetailsCmd, &microsoftDetailsFormat)

	a := &microsoftUpdateDetailsArgs
	addMicrosoftAppFlag(microsoftSetDetailsCmd, &a.AppID)
	f := microsoftSetDetailsCmd.Flags()
	f.StringVar(&a.Category, "category", "", "category as the API spells it, such as BooksAndReference_EReader")
	f.StringVar(&a.Visibility, "visibility", "", "public, private or hidden")
	f.StringVar(&a.PublishMode, "publish-mode", "", "immediate (after certification) or manual (in Partner Center)")
	f.StringVar(&a.PublishAt, "publish-at", "", "hold publication until this time, such as 2027-03-01T09:00:00Z")
	f.StringVar(&a.CertificationNotes, "certification-notes", "", "notes for the certification testers")
	f.StringSliceVar(&a.HardwarePreferences, "hardware-preference", nil, "complete list, such as Touch,Keyboard")
	f.Bool("automatic-backup", false, "let Windows back up the app's data to OneDrive")
	f.Bool("removable-media", false, "allow installation on removable storage")
	f.Bool("game-dvr", false, "allow recording and broadcasting of game clips")
	f.Bool("external-purchases", false, "declare that the app sells through something other than the Store")
	f.Bool("accessibility-tested", false, "declare that the app was tested against accessibility guidelines")
	f.StringSliceVar(&a.ExcludeMarkets, "exclude-market", nil, "markets to stop selling in, as two-letter country codes")
	f.StringSliceVar(&a.IncludeMarkets, "include-market", nil, "excluded markets to sell in again, at the base price")
	f.StringSliceVar(&a.Clear, "clear", nil, "fields to empty: certification_notes, hardware_preferences")
	addConfirmFlag(microsoftSetDetailsCmd, &a.Confirm)
	microsoftDetailsCmd.AddCommand(microsoftSetDetailsCmd)
}
