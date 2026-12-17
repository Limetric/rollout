package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

// App-level properties and availability of MSI and EXE apps, in the draft.
// Pricing is shown and never changed.

// ExeDetailsArgs reads the app properties in the draft.
type ExeDetailsArgs struct {
	AppID string `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
}

// ExeDetailsResult is the app properties in the draft.
type ExeDetailsResult struct {
	ExeDraftState
	Category              string   `json:"category,omitempty"`
	Subcategory           string   `json:"subcategory,omitempty"`
	Website               string   `json:"website,omitempty"`
	SupportContact        string   `json:"support_contact,omitempty"`
	PrivacyPolicyRequired bool     `json:"privacy_policy_required"`
	PrivacyPolicyURL      string   `json:"privacy_policy_url,omitempty"`
	CertificationNotes    string   `json:"certification_notes,omitempty"`
	DependsOnDrivers      bool     `json:"depends_on_drivers"`
	AccessibilityTested   bool     `json:"accessibility_tested"`
	PenAndInk             bool     `json:"pen_and_ink"`
	RequiredHardware      []string `json:"required_hardware"`
	RecommendedHardware   []string `json:"recommended_hardware"`
	Discoverability       string   `json:"discoverability,omitempty"`
	Markets               []string `json:"markets"`
	FutureMarkets         bool     `json:"future_markets"`
	Pricing               string   `json:"pricing,omitempty"`
	FreeTrial             string   `json:"free_trial,omitempty"`
}

func (r ExeDetailsResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows([]ExeDetailsResult{r}), []string{"app_id", "category", "subcategory", "discoverability", "pricing", "ready_to_submit"}
}

func runExeDetails(ctx context.Context, c *MicrosoftClient, args ExeDetailsArgs) (ExeDetailsResult, error) {
	state, draft, err := c.readExe(ctx, args.AppID)
	if err != nil {
		return ExeDetailsResult{}, toolError("exe_details", err)
	}
	content := draft.content
	flag := func(key string) bool { on, _ := content[key].(bool); return on }
	required, recommended := exeHardware(content[exeHardwareKey])
	return ExeDetailsResult{
		ExeDraftState: state,
		Category:      content.text("properties/category"), Subcategory: content.text("properties/subcategory"),
		Website: content.text("properties/website"), SupportContact: content.text("properties/supportContactInfo"),
		PrivacyPolicyRequired: flag("properties/isPrivacyPolicyRequired"), PrivacyPolicyURL: content.text("properties/privacyPolicyUrl"),
		CertificationNotes:  content.text("properties/certificationNotes"),
		DependsOnDrivers:    flag("properties/productDeclarations/dependsOnDriversOrNT"),
		AccessibilityTested: flag("properties/productDeclarations/accessibilitySupport"),
		PenAndInk:           flag("properties/productDeclarations/penAndInkSupport"),
		RequiredHardware:    append([]string{}, required...), RecommendedHardware: append([]string{}, recommended...),
		Discoverability: content.text("availability/discoverability"), Markets: append([]string{}, exeMarkets(content[exeMarketsKey])...),
		FutureMarkets: flag("availability/enableInFutureMarkets"),
		Pricing:       content.text("availability/pricing"), FreeTrial: content.text("availability/freeTrial"),
	}, nil
}

var exeHardwareNames = []string{"Touch", "Keyboard", "Mouse", "Camera", "NFC_HCE", "NFC_Proximity", "Bluetooth_LE", "Telephony", "Microphone"}

// exeHardware lists what a hardware field marks as required and recommended.
func exeHardware(value any) (required, recommended []string) {
	for _, item := range jsonList(value) {
		object := jsonObject(item)
		if _, on := lookupFold(object, "isRequired"); on == true {
			required = append(required, hardwareName(item))
		}
		if _, on := lookupFold(object, "isRecommended"); on == true {
			recommended = append(recommended, hardwareName(item))
		}
	}
	return required, recommended
}

// ExeUpdateDetailsArgs changes app properties in the draft.
type ExeUpdateDetailsArgs struct {
	AppID                 string   `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	Category              string   `json:"category,omitempty" jsonschema:"the category as the API spells it, such as DeveloperTools; needs a subcategory with it"`
	Subcategory           string   `json:"subcategory,omitempty" jsonschema:"the subcategory as the API spells it, such as Database"`
	Website               string   `json:"website,omitempty" jsonschema:"the app's website"`
	SupportContact        string   `json:"support_contact,omitempty" jsonschema:"a web or email address for support"`
	PrivacyPolicyRequired *bool    `json:"privacy_policy_required,omitempty" jsonschema:"declare whether the app handles personal information, which requires a privacy policy"`
	PrivacyPolicyURL      string   `json:"privacy_policy_url,omitempty" jsonschema:"the address of the privacy policy"`
	CertificationNotes    string   `json:"certification_notes,omitempty" jsonschema:"notes for the certification testers, at most 2000 characters"`
	DependsOnDrivers      *bool    `json:"depends_on_drivers,omitempty" jsonschema:"declare that the app depends on drivers or NT services"`
	AccessibilityTested   *bool    `json:"accessibility_tested,omitempty" jsonschema:"declare that the app was tested against accessibility guidelines"`
	PenAndInk             *bool    `json:"pen_and_ink,omitempty" jsonschema:"declare that the app supports pen and ink input"`
	RequiredHardware      []string `json:"required_hardware,omitempty" jsonschema:"the complete list, from Touch, Keyboard, Mouse, Camera, NFC_HCE, NFC_Proximity, Bluetooth_LE, Telephony and Microphone"`
	RecommendedHardware   []string `json:"recommended_hardware,omitempty" jsonschema:"the complete list, from the same names"`
	Discoverability       string   `json:"discoverability,omitempty" jsonschema:"discoverable shows the app in the Store; deeplink_only hides it from everyone without the link"`
	FutureMarkets         *bool    `json:"future_markets,omitempty" jsonschema:"offer the app in markets Microsoft adds later"`
	ExcludeMarkets        []string `json:"exclude_markets,omitempty" jsonschema:"stop offering the app in these markets, as two-letter country codes"`
	IncludeMarkets        []string `json:"include_markets,omitempty" jsonschema:"offer the app in these markets too"`
	Clear                 []string `json:"clear,omitempty" jsonschema:"fields to empty: website, support_contact, privacy_policy_url, certification_notes, required_hardware or recommended_hardware"`
	Confirm               string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

const maxExeCertificationNotes = 2000

var (
	exeCategoryPattern = regexp.MustCompile(`^[A-Za-z0-9_&-]+$`)
	exeClearable       = map[string]string{
		"website": "properties/website", "support_contact": "properties/supportContactInfo",
		"privacy_policy_url": "properties/privacyPolicyUrl", "certification_notes": "properties/certificationNotes",
	}
)

func checkWebAddress(name, value string) error {
	if u, err := url.Parse(value); err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		value, _, _ = strings.Cut(value, "?") // what follows may be a secret
		return fmt.Errorf("%s %q is not a web address such as https://example.com", name, value)
	}
	return nil
}

// changes validates the arguments that need no look at the draft, and returns
// the new values by module path.
func (a ExeUpdateDetailsArgs) changes() (map[string]any, error) {
	out := map[string]any{}
	for name, value := range map[string]string{"category": a.Category, "subcategory": a.Subcategory} {
		if value == "" {
			continue
		}
		if !exeCategoryPattern.MatchString(value) {
			return nil, fmt.Errorf("%s %q is not in the API's form, which has no spaces, like DeveloperTools", name, value)
		}
		out["properties/"+name] = value
	}
	if a.Category != "" && a.Subcategory == "" {
		return nil, fmt.Errorf("a new category needs a subcategory of its own — pass --subcategory as well")
	}
	for name, value := range map[string]string{"website": a.Website, "privacy_policy_url": a.PrivacyPolicyURL} {
		if value == "" {
			continue
		}
		if err := checkWebAddress(name, value); err != nil {
			return nil, err
		}
		out[exeClearable[name]] = value
	}
	if a.SupportContact != "" {
		if address, err := mail.ParseAddress(a.SupportContact); err != nil || address.Address != a.SupportContact {
			if checkWebAddress("", a.SupportContact) != nil {
				return nil, fmt.Errorf("support_contact %q is neither a web address nor an email address", a.SupportContact)
			}
		}
		out["properties/supportContactInfo"] = a.SupportContact
	}
	if a.CertificationNotes != "" {
		if n := utf8.RuneCountInString(a.CertificationNotes); n > maxExeCertificationNotes {
			return nil, fmt.Errorf("certification_notes is %d characters; the limit is %d", n, maxExeCertificationNotes)
		}
		out["properties/certificationNotes"] = a.CertificationNotes
	}
	if a.Discoverability != "" {
		value, err := oneOf("discoverability", a.Discoverability, []string{"DISCOVERABLE", "DEEPLINK_ONLY"})
		if err != nil {
			return nil, err
		}
		out["availability/discoverability"] = value
	}
	for path, value := range map[string]*bool{
		"properties/isPrivacyPolicyRequired":                  a.PrivacyPolicyRequired,
		"properties/productDeclarations/dependsOnDriversOrNT": a.DependsOnDrivers,
		"properties/productDeclarations/accessibilitySupport": a.AccessibilityTested,
		"properties/productDeclarations/penAndInkSupport":     a.PenAndInk,
		"availability/enableInFutureMarkets":                  a.FutureMarkets,
	} {
		if value != nil {
			out[path] = *value
		}
	}
	for _, name := range a.Clear {
		path, ok := exeClearable[name]
		if !ok {
			if name == "required_hardware" || name == "recommended_hardware" {
				continue // handled with the rest of the hardware
			}
			return nil, fmt.Errorf("%q cannot be cleared — only %s, required_hardware and recommended_hardware can", name, strings.Join(slices.Sorted(maps.Keys(exeClearable)), ", "))
		}
		if _, set := out[path]; set {
			return nil, fmt.Errorf("%s is both set and cleared", name)
		}
		out[path] = ""
	}
	return out, nil
}

// hardware works out the new hardware list, or nil when it was not asked to
// change. The API has one entry per device with two flags.
func (a ExeUpdateDetailsArgs) hardware(content microsoftSubmission) ([]any, error) {
	required, recommended := exeHardware(content[exeHardwareKey])
	has := func(list []string, name string) bool {
		return slices.ContainsFunc(list, func(n string) bool { return strings.EqualFold(n, name) })
	}
	changed := false
	for _, set := range []struct {
		name  string
		given []string
		list  *[]string
	}{{"required_hardware", a.RequiredHardware, &required}, {"recommended_hardware", a.RecommendedHardware, &recommended}} {
		clearing := slices.Contains(a.Clear, set.name)
		if len(set.given) > 0 && clearing {
			return nil, fmt.Errorf("%s is both set and cleared", set.name)
		}
		if len(set.given) == 0 && !clearing {
			continue
		}
		was := *set.list
		*set.list = nil
		for _, item := range set.given {
			name, err := oneOf(set.name, item, exeHardwareNames)
			if err != nil {
				return nil, err
			}
			if !has(*set.list, name) {
				*set.list = append(*set.list, name)
			}
		}
		if len(was) != len(*set.list) || slices.ContainsFunc(was, func(name string) bool { return !has(*set.list, name) }) {
			changed = true
		}
	}
	if !changed {
		return nil, nil
	}
	// An entry that exists keeps whatever else it holds.
	entries := map[string]map[string]any{}
	names := slices.Clone(exeHardwareNames)
	for _, item := range jsonList(content[exeHardwareKey]) {
		name := hardwareName(item)
		if name != "" && !has(names, name) {
			names = append(names, name)
		}
		entries[strings.ToLower(name)] = maps.Clone(jsonObject(item))
	}
	var out []any
	for _, name := range names {
		entry := entries[strings.ToLower(name)]
		if entry == nil {
			entry = map[string]any{"hardwareItemType": name}
		}
		for key, on := range map[string]bool{"isRequired": has(required, name), "isRecommended": has(recommended, name)} {
			spelled, _ := lookupFold(entry, key)
			entry[spelled] = on
		}
		out = append(out, entry)
	}
	sortByHardware(out)
	return out, nil
}

// markets applies the requested market changes to the draft's list, or returns
// nil when they change nothing.
func (a ExeUpdateDetailsArgs) markets(content microsoftSubmission) ([]any, error) {
	current := exeMarkets(content[exeMarketsKey])
	next := slices.Clone(current)
	for _, code := range a.IncludeMarkets {
		code = strings.ToUpper(strings.TrimSpace(code))
		if !microsoftMarketPattern.MatchString(code) {
			return nil, fmt.Errorf("market %q is not a two-letter country code", code)
		}
		if !slices.Contains(next, code) {
			next = append(next, code)
		}
	}
	for _, code := range a.ExcludeMarkets {
		code = strings.ToUpper(strings.TrimSpace(code))
		if !microsoftMarketPattern.MatchString(code) {
			return nil, fmt.Errorf("market %q is not a two-letter country code", code)
		}
		if slices.ContainsFunc(a.IncludeMarkets, func(other string) bool { return strings.EqualFold(strings.TrimSpace(other), code) }) {
			return nil, fmt.Errorf("market %s is both excluded and included", code)
		}
		next = slices.DeleteFunc(next, func(other string) bool { return other == code })
	}
	slices.Sort(next)
	if slices.Equal(current, next) {
		return nil, nil
	}
	if len(next) == 0 {
		return nil, fmt.Errorf("that would leave no market at all, and the Store requires one")
	}
	return anyList(next), nil
}

func runExeUpdateDetails(ctx context.Context, c *MicrosoftClient, args ExeUpdateDetailsArgs) (WriteResult, error) {
	const tool = "update_exe_details"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	changes, err := args.changes()
	if err != nil {
		return WriteResult{}, err
	}
	if len(changes)+len(args.RequiredHardware)+len(args.RecommendedHardware)+len(args.Clear)+len(args.ExcludeMarkets)+len(args.IncludeMarkets) == 0 {
		return WriteResult{}, fmt.Errorf("nothing to change — pass at least one property")
	}
	target, err := c.exeTarget(ctx, tool, args.AppID)()
	if err != nil {
		return WriteResult{}, err
	}
	if hardware, err := args.hardware(target.sub); err != nil {
		return WriteResult{}, err
	} else if hardware != nil {
		changes[exeHardwareKey] = hardware
	}
	if markets, err := args.markets(target.sub); err != nil {
		return WriteResult{}, err
	} else if markets != nil {
		changes[exeMarketsKey] = markets
	}

	after := func(path string) any {
		if value, ok := changes[path]; ok {
			return value
		}
		return target.sub[path]
	}
	if after("properties/isPrivacyPolicyRequired") == true && jsonText(after("properties/privacyPolicyUrl")) == "" {
		return WriteResult{}, fmt.Errorf("an app that requires a privacy policy needs its address — pass --privacy-policy-url")
	}
	return target.preview(tool, "Update the properties", microsoftEdits{Properties: changes}, nil, false)
}

// --- CLI front-end ---

var (
	exeDetailsArgs       ExeDetailsArgs
	exeDetailsFormat     string
	exeUpdateDetailsArgs ExeUpdateDetailsArgs
)

var exeDetailsCmd = &cobra.Command{
	Use:         "details",
	Short:       "Show category, contacts, declarations, hardware and markets in the draft",
	Annotations: mcpTool("exe_details"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, exeDetailsArgs, exeDetailsFormat, runExeDetails)
	},
}

var exeSetDetailsCmd = &cobra.Command{
	Use:   "set",
	Short: "Change app properties in the draft (previews first; --confirm to apply)",
	Long: `Preview a change to the app's properties. Whatever you leave out keeps its value.

Confirming saves the change in the draft and does not submit it. Pricing is never
changed.`,
	Example: `  rollout microsoft exe details set --app 12345678-1234-1234-1234-123456789012 \
    --website https://contoso.com --support-contact help@contoso.com
  rollout microsoft exe details set --app 12345678-1234-1234-1234-123456789012 --exclude-market BR,IN`,
	Annotations: mcpTool("update_exe_details"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := refuseEmptyFlags(cmd); err != nil {
			return err
		}
		args := exeUpdateDetailsArgs
		if err := readBoolFlags(cmd, map[string]**bool{
			"privacy-policy-required": &args.PrivacyPolicyRequired, "depends-on-drivers": &args.DependsOnDrivers,
			"accessibility-tested": &args.AccessibilityTested, "pen-and-ink": &args.PenAndInk, "future-markets": &args.FutureMarkets,
		}); err != nil {
			return err
		}
		return runMicrosoftWrite(cmd, args, runExeUpdateDetails)
	},
}

func init() {
	addExeAppFlag(exeDetailsCmd, &exeDetailsArgs.AppID)
	addFormatFlag(exeDetailsCmd, &exeDetailsFormat)

	a := &exeUpdateDetailsArgs
	addExeAppFlag(exeSetDetailsCmd, &a.AppID)
	f := exeSetDetailsCmd.Flags()
	f.StringVar(&a.Category, "category", "", "category as the API spells it, such as DeveloperTools; needs --subcategory")
	f.StringVar(&a.Subcategory, "subcategory", "", "subcategory as the API spells it, such as Database")
	f.StringVar(&a.Website, "website", "", "the app's website")
	f.StringVar(&a.SupportContact, "support-contact", "", "web or email address for support")
	f.Bool("privacy-policy-required", false, "declare that the app needs a privacy policy")
	f.StringVar(&a.PrivacyPolicyURL, "privacy-policy-url", "", "address of the privacy policy")
	f.StringVar(&a.CertificationNotes, "certification-notes", "", "notes for the certification testers (at most 2000 characters)")
	f.Bool("depends-on-drivers", false, "declare that the app depends on drivers or NT services")
	f.Bool("accessibility-tested", false, "declare that the app was tested against accessibility guidelines")
	f.Bool("pen-and-ink", false, "declare that the app supports pen and ink input")
	f.StringSliceVar(&a.RequiredHardware, "required-hardware", nil, "complete list, such as Touch,Keyboard")
	f.StringSliceVar(&a.RecommendedHardware, "recommended-hardware", nil, "complete list, such as Mouse")
	f.StringVar(&a.Discoverability, "discoverability", "", "discoverable or deeplink_only")
	f.Bool("future-markets", false, "offer the app in markets Microsoft adds later")
	f.StringSliceVar(&a.ExcludeMarkets, "exclude-market", nil, "markets to stop offering the app in, as two-letter country codes")
	f.StringSliceVar(&a.IncludeMarkets, "include-market", nil, "markets to offer the app in as well")
	f.StringSliceVar(&a.Clear, "clear", nil, "fields to empty, such as website,certification_notes")
	addConfirmFlag(exeSetDetailsCmd, &a.Confirm)
	exeDetailsCmd.AddCommand(exeSetDetailsCmd)
}
