package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// The installers of MSI and EXE apps, in the draft.

// ExePackagesArgs reads the installers in the draft.
type ExePackagesArgs struct {
	AppID string `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
}

// ExePackage is one installer in the draft.
type ExePackage struct {
	PackageID           string   `json:"package_id"`
	URL                 string   `json:"url" jsonschema:"where the installer is hosted, without the part after the question mark"`
	Type                string   `json:"type" jsonschema:"exe or msi"`
	Architecture        string   `json:"architecture"`
	Languages           []string `json:"languages"`
	Silent              bool     `json:"silent" jsonschema:"whether the installer is silent without parameters"`
	InstallerParameters string   `json:"installer_parameters,omitempty"`
	ErrorCodesURL       string   `json:"error_codes_url,omitempty"`
	ReturnCodes         []string `json:"return_codes,omitempty" jsonschema:"what the installer's return codes mean; only Partner Center can change them"`
}

// ExePackagesResult is the installers in the draft.
type ExePackagesResult struct {
	ExeDraftState
	Packages []ExePackage `json:"packages"`
}

func (r ExePackagesResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows(r.Packages), []string{"package_id", "type", "architecture", "languages", "url"}
}

func runExePackages(ctx context.Context, c *MicrosoftClient, args ExePackagesArgs) (ExePackagesResult, error) {
	const tool = "exe_packages"
	state, err := c.readExeState(ctx, args.AppID)
	if err != nil {
		return ExePackagesResult{}, toolError(tool, err)
	}
	packages, err := c.exePackages(ctx, state.AppID)
	if err != nil {
		return ExePackagesResult{}, toolError(tool, err)
	}
	out := ExePackagesResult{ExeDraftState: state, Packages: []ExePackage{}}
	for _, pkg := range packages {
		item := ExePackage{
			PackageID: pkg.ID, URL: withoutQueries(pkg.URL), Type: strings.ToLower(pkg.Type), Architecture: strings.Join(pkg.Architectures, ", "),
			Languages: append([]string{}, pkg.Languages...), Silent: pkg.Silent,
			InstallerParameters: withoutQueries(pkg.Parameters), ErrorCodesURL: withoutQueries(pkg.ErrorsURL),
		}
		for _, code := range pkg.returnCodes() {
			item.ReturnCodes = append(item.ReturnCodes, withoutQueries(code))
		}
		out.Packages = append(out.Packages, item)
	}
	return out, nil
}

// ExeAddPackageArgs adds an installer to the draft.
type ExeAddPackageArgs struct {
	AppID               string   `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	URL                 string   `json:"url" jsonschema:"the https address of the installer, hosted by the publisher; it must be versioned, and the file behind it must never change"`
	Architecture        string   `json:"architecture" jsonschema:"Neutral, X86, X64, Arm or Arm64"`
	Languages           []string `json:"languages" jsonschema:"the languages the installer supports, such as en-us"`
	Silent              bool     `json:"silent,omitempty" jsonschema:"set when the installer is silent without any parameters"`
	InstallerParameters string   `json:"installer_parameters,omitempty" jsonschema:"the arguments that make the installer silent, such as /S; required unless silent is set"`
	ErrorCodesURL       string   `json:"error_codes_url,omitempty" jsonschema:"a page that explains the installer's error codes; required for an EXE"`
	Confirm             string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

// ExeUpdatePackageArgs changes an installer in the draft.
type ExeUpdatePackageArgs struct {
	AppID               string   `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	PackageID           string   `json:"package_id,omitempty" jsonschema:"the package to change, as exe_packages shows it; may be left out when the draft has only one"`
	URL                 string   `json:"url,omitempty" jsonschema:"the https address of the new installer, hosted by the publisher; it must be versioned, and the file behind it must never change"`
	Architecture        string   `json:"architecture,omitempty" jsonschema:"Neutral, X86, X64, Arm or Arm64"`
	Languages           []string `json:"languages,omitempty" jsonschema:"the complete list of languages the installer supports"`
	Silent              *bool    `json:"silent,omitempty" jsonschema:"whether the installer is silent without any parameters"`
	InstallerParameters string   `json:"installer_parameters,omitempty" jsonschema:"the arguments that make the installer silent, such as /S"`
	ErrorCodesURL       string   `json:"error_codes_url,omitempty" jsonschema:"a page that explains the installer's error codes"`
	Clear               []string `json:"clear,omitempty" jsonschema:"fields to empty: installer_parameters or error_codes_url"`
	Confirm             string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

// ExeDeletePackageArgs removes an installer from the draft.
type ExeDeletePackageArgs struct {
	AppID     string `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	PackageID string `json:"package_id" jsonschema:"the package to remove, as exe_packages shows it"`
	Confirm   string `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

// fields validates the arguments that need no look at the draft, and returns
// the new values by their documented names.
func (a ExeUpdatePackageArgs) fields() (map[string]any, error) {
	out := map[string]any{}
	if a.URL != "" {
		if err := checkInstallerURL(a.URL); err != nil {
			return nil, err
		}
		out["packageUrl"] = a.URL
	}
	if a.Architecture != "" {
		architecture, err := oneOf("architecture", a.Architecture, exeArchitectures)
		if err != nil {
			return nil, err
		}
		out["architectures"] = []any{architecture}
	}
	if len(a.Languages) > 0 {
		var languages []string
		for _, language := range a.Languages {
			language = strings.ToLower(strings.TrimSpace(language))
			if !microsoftLocalePattern.MatchString(language) {
				return nil, fmt.Errorf("%q is not a language code such as en-us", language)
			}
			if !slices.Contains(languages, language) {
				languages = append(languages, language)
			}
		}
		out["languages"] = anyList(languages)
	}
	if a.Silent != nil {
		out["isSilentInstall"] = *a.Silent
	}
	if a.InstallerParameters != "" {
		out["installerParameters"] = a.InstallerParameters
	}
	if a.ErrorCodesURL != "" {
		if err := checkWebAddress("error_codes_url", a.ErrorCodesURL); err != nil {
			return nil, err
		}
		out["genericDocUrl"] = a.ErrorCodesURL
	}
	for _, name := range a.Clear {
		key, ok := map[string]string{"installer_parameters": "installerParameters", "error_codes_url": "genericDocUrl"}[name]
		if !ok {
			return nil, fmt.Errorf("%q cannot be cleared — only installer_parameters and error_codes_url can", name)
		}
		if _, set := out[key]; set {
			return nil, fmt.Errorf("%s is both set and cleared", name)
		}
		out[key] = ""
	}
	return out, nil
}

// openExePackages reads the packages of a draft that can be changed.
func (c *MicrosoftClient) openExePackages(ctx context.Context, tool, appID string) ([]exePackage, error) {
	if _, err := c.packagesWritable(ctx, appID); err != nil {
		return nil, toolError(tool, err)
	}
	packages, err := c.exePackages(ctx, appID)
	if err != nil {
		return nil, toolError(tool, err)
	}
	return packages, nil
}

// findExePackage picks the package with an ID. The ID may be left out when there
// is no doubt.
func findExePackage(packages []exePackage, id string) (exePackage, error) {
	if len(packages) == 0 {
		return exePackage{}, errors.New("the draft has no packages — add one with `rollout microsoft exe packages add`")
	}
	if slices.ContainsFunc(packages, func(p exePackage) bool { return p.ID == "" }) {
		return exePackage{}, errors.New("a package came back without its ID, so none can be changed — use Partner Center")
	}
	if id == "" && len(packages) == 1 {
		return packages[0], nil
	}
	var names []string
	for _, pkg := range packages {
		if pkg.ID == id {
			return pkg, nil
		}
		names = append(names, pkg.name())
	}
	if id == "" {
		return exePackage{}, fmt.Errorf("the draft has %d packages — name one of them with --package: %s", len(packages), strings.Join(names, ", "))
	}
	return exePackage{}, fmt.Errorf("the draft has no package %q; it has %s", id, strings.Join(names, ", "))
}

func runExeAddPackage(ctx context.Context, c *MicrosoftClient, args ExeAddPackageArgs) (WriteResult, error) {
	const tool = "add_exe_package"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	appID, err := resolveExeAppID(args.AppID)
	if err != nil {
		return WriteResult{}, err
	}
	if args.URL == "" {
		return WriteResult{}, errors.New("the address of the installer is required — pass --url")
	}
	fields, err := ExeUpdatePackageArgs{
		URL: args.URL, Architecture: args.Architecture, Languages: args.Languages, Silent: &args.Silent,
		InstallerParameters: args.InstallerParameters, ErrorCodesURL: args.ErrorCodesURL,
	}.fields()
	if err != nil {
		return WriteResult{}, err
	}
	// Whatever can be refused without the download is.
	added, err := decodeExePackage(fields)
	if err != nil {
		return WriteResult{}, err
	}
	if err := added.check(); err != nil {
		return WriteResult{}, err
	}
	before, err := c.openExePackages(ctx, tool, appID)
	if err != nil {
		return WriteResult{}, err
	}
	for _, pkg := range before {
		if pkg.URL == added.URL && foldedList(pkg.Architectures) == foldedList(added.Architectures) {
			return WriteResult{}, fmt.Errorf("the draft already has this installer as package %s — change that one with `rollout microsoft exe packages set`", pkg.name())
		}
	}
	installer, err := c.fetchInstaller(ctx, args.URL)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	fields["packageType"], added.Type = installer.Type, installer.Type
	if err := added.check(); err != nil {
		return WriteResult{}, err
	}
	return c.previewExePackage(tool, appID, "Add a package", before,
		&exePackageEdit{Action: exePackageAdd, Fields: fields, Installer: installer}, added.describe())
}

func runExeUpdatePackage(ctx context.Context, c *MicrosoftClient, args ExeUpdatePackageArgs) (WriteResult, error) {
	const tool = "update_exe_package"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	appID, err := resolveExeAppID(args.AppID)
	if err != nil {
		return WriteResult{}, err
	}
	fields, err := args.fields()
	if err != nil {
		return WriteResult{}, err
	}
	if len(fields) == 0 {
		return WriteResult{}, errors.New("nothing to change — pass at least one property")
	}
	before, err := c.openExePackages(ctx, tool, appID)
	if err != nil {
		return WriteResult{}, err
	}
	current, err := findExePackage(before, args.PackageID)
	if err != nil {
		return WriteResult{}, err
	}
	edit := &exePackageEdit{Action: exePackageChange, ID: current.ID, Fields: fields}
	if args.URL == current.URL {
		delete(fields, "packageUrl")
	} else if args.URL != "" {
		if edit.Installer, err = c.fetchInstaller(ctx, args.URL); err != nil {
			return WriteResult{}, toolError(tool, err)
		}
		if !strings.EqualFold(edit.Installer.Type, current.Type) {
			fields["packageType"] = edit.Installer.Type
		}
	}
	after, err := edit.apply(before)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	next := after[slices.IndexFunc(after, func(p exePackage) bool { return p.ID == current.ID })]
	changes := current.changesTo(next)
	if len(changes) == 0 {
		return WriteResult{Detail: "the draft already matches — nothing to do"}, nil
	}
	if err := next.check(); err != nil {
		return WriteResult{}, err
	}
	return c.previewExePackage(tool, appID, "Change package "+current.name(), before, edit, changes)
}

func runExeDeletePackage(ctx context.Context, c *MicrosoftClient, args ExeDeletePackageArgs) (WriteResult, error) {
	const tool = "delete_exe_package"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	appID, err := resolveExeAppID(args.AppID)
	if err != nil {
		return WriteResult{}, err
	}
	if args.PackageID == "" {
		return WriteResult{}, errors.New("the package to remove is required — pass --package with an ID that `rollout microsoft exe packages` shows")
	}
	before, err := c.openExePackages(ctx, tool, appID)
	if err != nil {
		return WriteResult{}, err
	}
	current, err := findExePackage(before, args.PackageID)
	if err != nil {
		return WriteResult{}, err
	}
	if len(before) == 1 {
		return WriteResult{}, errors.New("this is the only package, and the Store requires one — change it with `rollout microsoft exe packages set`, or add its replacement first")
	}
	return c.previewExePackage(tool, appID, "Remove package "+current.name(), before,
		&exePackageEdit{Action: exePackageDelete, ID: current.ID}, current.describe())
}

// --- CLI front-end ---

var (
	exePackagesArgs      ExePackagesArgs
	exePackagesFormat    string
	exeAddPackageArgs    ExeAddPackageArgs
	exeUpdatePackageArgs ExeUpdatePackageArgs
	exeDeletePackageArgs ExeDeletePackageArgs
)

var exePackagesCmd = &cobra.Command{
	Use:         "packages",
	Short:       "List the installers in the draft",
	Annotations: mcpTool("exe_packages"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, exePackagesArgs, exePackagesFormat, runExePackages)
	},
}

var exeAddPackageCmd = &cobra.Command{
	Use:   "add",
	Short: "Add an installer to the draft (previews first; --confirm to apply)",
	Long: `Preview adding an installer, for example for another architecture.

The installer stays where you host it. The Store needs a versioned https address,
and the file behind it must not change after you submit. rollout downloads it to
check that it is an EXE or MSI file, and again when you confirm.

Confirming saves the change in the draft and does not submit it.`,
	Example: `  rollout microsoft exe packages add --app 12345678-1234-1234-1234-123456789012 \
    --url https://www.contoso.com/downloads/1.1/setup-arm64.msi --architecture Arm64 \
    --languages en-us,de-de --installer-parameters "/qn"`,
	Annotations: mcpTool("add_exe_package"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := refuseEmptyFlags(cmd); err != nil {
			return err
		}
		return runMicrosoftWrite(cmd, exeAddPackageArgs, runExeAddPackage)
	},
}

var exeSetPackageCmd = &cobra.Command{
	Use:   "set",
	Short: "Change an installer in the draft (previews first; --confirm to apply)",
	Long: `Preview a change to one installer, usually the address of a new version.
Whatever you leave out keeps its value.

The installer stays where you host it. The Store needs a versioned https address,
and the file behind it must not change after you submit. rollout downloads a new
installer to check that it is an EXE or MSI file, and again when you confirm.

Confirming saves the change in the draft and does not submit it.`,
	Example: `  rollout microsoft exe packages set --app 12345678-1234-1234-1234-123456789012 \
    --package <id> --url https://www.contoso.com/downloads/1.2/setup.exe`,
	Annotations: mcpTool("update_exe_package"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := refuseEmptyFlags(cmd); err != nil {
			return err
		}
		args := exeUpdatePackageArgs
		if err := readBoolFlags(cmd, map[string]**bool{"silent": &args.Silent}); err != nil {
			return err
		}
		return runMicrosoftWrite(cmd, args, runExeUpdatePackage)
	},
}

var exeDeletePackageCmd = &cobra.Command{
	Use:         "delete",
	Short:       "Remove an installer from the draft (previews first; takes two confirmations)",
	Example:     "  rollout microsoft exe packages delete --app 12345678-1234-1234-1234-123456789012 --package <id>",
	Annotations: mcpTool("delete_exe_package"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, exeDeletePackageArgs, runExeDeletePackage)
	},
}

func init() {
	addExeAppFlag(exePackagesCmd, &exePackagesArgs.AppID)
	addFormatFlag(exePackagesCmd, &exePackagesFormat)

	setFlags := func(cmd *cobra.Command, address, architecture, parameters, errorsURL *string, languages *[]string) {
		f := cmd.Flags()
		f.StringVar(address, "url", "", "versioned https address of the installer")
		f.StringVar(architecture, "architecture", "", strings.Join(exeArchitectures, ", "))
		f.StringSliceVar(languages, "languages", nil, "complete list of supported languages, such as en-us,de-de")
		f.StringVar(parameters, "installer-parameters", "", "arguments that make the installer silent, such as /S")
		f.StringVar(errorsURL, "error-codes-url", "", "page that explains the installer's error codes; required for an EXE")
	}
	add := &exeAddPackageArgs
	addExeAppFlag(exeAddPackageCmd, &add.AppID)
	setFlags(exeAddPackageCmd, &add.URL, &add.Architecture, &add.InstallerParameters, &add.ErrorCodesURL, &add.Languages)
	exeAddPackageCmd.Flags().BoolVar(&add.Silent, "silent", false, "the installer is silent without any parameters")
	addConfirmFlag(exeAddPackageCmd, &add.Confirm)

	set := &exeUpdatePackageArgs
	addExeAppFlag(exeSetPackageCmd, &set.AppID)
	exeSetPackageCmd.Flags().StringVar(&set.PackageID, "package", "", "ID of the package to change; needed when there are several")
	setFlags(exeSetPackageCmd, &set.URL, &set.Architecture, &set.InstallerParameters, &set.ErrorCodesURL, &set.Languages)
	exeSetPackageCmd.Flags().Bool("silent", false, "the installer is silent without any parameters")
	exeSetPackageCmd.Flags().StringSliceVar(&set.Clear, "clear", nil, "fields to empty: installer_parameters, error_codes_url")
	addConfirmFlag(exeSetPackageCmd, &set.Confirm)

	del := &exeDeletePackageArgs
	addExeAppFlag(exeDeletePackageCmd, &del.AppID)
	exeDeletePackageCmd.Flags().StringVar(&del.PackageID, "package", "", "ID of the package to remove")
	addConfirmFlag(exeDeletePackageCmd, &del.Confirm)

	exePackagesCmd.AddCommand(exeAddPackageCmd, exeSetPackageCmd, exeDeletePackageCmd)
}
