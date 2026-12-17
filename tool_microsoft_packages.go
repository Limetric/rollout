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

// Packages of a packaged (MSIX) app.

// MicrosoftPackagesArgs lists the published packages.
type MicrosoftPackagesArgs struct {
	AppID    string            `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	FlightID microsoftFlightID `json:"flight_id,omitempty" jsonschema:"the ID of a package flight, to act on its packages instead of the app's own"`
}

// MicrosoftPackagesResult lists the published packages.
type MicrosoftPackagesResult struct {
	MicrosoftAppState
	Packages []MicrosoftPackage `json:"packages"`
	// Rollout is set while these packages are, or were, rolled out gradually.
	Rollout *MicrosoftRolloutState `json:"rollout,omitempty"`
}

func (r MicrosoftPackagesResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows(r.Packages), []string{"position", "file_name", "version", "architecture", "target_device_families"}
}

func runMicrosoftPackages(ctx context.Context, c *MicrosoftClient, args MicrosoftPackagesArgs) (MicrosoftPackagesResult, error) {
	state, sub, err := c.readPublished(ctx, args.AppID, args.FlightID)
	if err != nil {
		return MicrosoftPackagesResult{}, toolError("packages", err)
	}
	out := MicrosoftPackagesResult{MicrosoftAppState: state, Packages: sub.packages()}
	if rollout := sub.rollout(); rollout.stage() != "none" {
		described := rollout.describe()
		out.Rollout = &described
	}
	return out, nil
}

// MicrosoftUploadPackagesArgs adds packages to an app, or swaps some out.
type MicrosoftUploadPackagesArgs struct {
	AppID             string            `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	FlightID          microsoftFlightID `json:"flight_id,omitempty" jsonschema:"the ID of a package flight, to act on its packages instead of the app's own"`
	Files             []string          `json:"files" jsonschema:"local .msix, .appx, .msixbundle, .appxbundle, .msixupload or .appxupload files"`
	Replace           []int             `json:"replace,omitempty" jsonschema:"positions of published packages to remove, as the packages tool lists them; omit to keep them all"`
	ReplaceAll        bool              `json:"replace_all,omitempty" jsonschema:"make the files the complete set, removing every published package"`
	RolloutPercentage float64           `json:"rollout_percentage,omitempty" jsonschema:"give the new packages to this percentage of existing customers first, from 1 to 100; omit to give them to everybody at once"`
	Confirm           string            `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftUploadPackages(ctx context.Context, c *MicrosoftClient, args MicrosoftUploadPackagesArgs) (WriteResult, error) {
	const tool = "upload_packages"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	switch {
	case len(args.Files) == 0:
		return WriteResult{}, errors.New("no files given — pass --file once per package")
	case args.ReplaceAll && len(args.Replace) > 0:
		return WriteResult{}, errors.New("pass either replace or replace_all, not both")
	}
	if args.RolloutPercentage != 0 {
		if err := checkPercentage(args.RolloutPercentage); err != nil {
			return WriteResult{}, err
		}
	}
	base, err := c.packageBase(ctx, tool, args.AppID, args.FlightID)
	if err != nil {
		return WriteResult{}, err
	}
	current := base.sub.packages()
	if err := checkPositions(args.Replace, len(current), "package"); err != nil {
		return WriteResult{}, err
	}
	edit := &microsoftPackagesEdit{Percentage: args.RolloutPercentage}
	var files []*microsoftPackageFile
	for _, path := range args.Files {
		file, err := stageMicrosoftPackage(path, base.app)
		if err != nil {
			return WriteResult{}, err
		}
		for _, other := range files {
			if other.SHA256 == file.SHA256 {
				return WriteResult{}, fmt.Errorf("%q and %q are the same package", other.Path, file.Path)
			}
		}
		files = append(files, file)
	}
	for _, pkg := range current {
		// A package that is published already stays, also when the files are to
		// replace it: sending it again would change nothing.
		at := slices.IndexFunc(files, pkg.holds)
		if at >= 0 {
			files = slices.Delete(files, at, at+1)
		}
		if at >= 0 || !args.ReplaceAll && !slices.Contains(args.Replace, pkg.Position) {
			edit.Items = append(edit.Items, microsoftPackageItem{Keep: pkg.Position})
		}
	}
	for _, file := range files {
		edit.Items = append(edit.Items, microsoftPackageItem{File: file})
	}
	return c.previewPackages(tool, "Update the packages", base, edit, false)
}

// checkPercentage validates a rollout percentage. Google Play counts in
// fractions, so 0.1 is far more likely to mean 10% than a thousandth.
func checkPercentage(percentage float64) error {
	if percentage > 0 && percentage < 1 {
		return fmt.Errorf("%v is below 1%% — the Microsoft Store counts in percent, not in fractions, so write 10 for 10%%", percentage)
	}
	if !(percentage >= 1 && percentage <= 100) {
		return fmt.Errorf("%v is not a percentage from 1 to 100", percentage)
	}
	return nil
}

// packageBase loads the app or flight for a change to its packages.
func (c *MicrosoftClient) packageBase(ctx context.Context, tool, appID string, flightID microsoftFlightID) (*microsoftBase, error) {
	scope, err := resolveMicrosoftScope(appID, flightID)
	if err != nil {
		return nil, err
	}
	base, err := c.writableBase(ctx, scope)
	if err != nil {
		return nil, toolError(tool, err)
	}
	return base, nil
}

func (c *MicrosoftClient) previewPackages(tool, heading string, base *microsoftBase, edit *microsoftPackagesEdit, scopedDelete bool) (WriteResult, error) {
	edit.FlightID = base.FlightID
	warnings, err := edit.check(base.sub)
	if err != nil {
		return WriteResult{}, err
	}
	if base.publishedID() == "" {
		warnings = append(warnings, "people in the flight get packages from the flight only, so it needs one for every device the app supports")
	}
	var halted []string
	for _, item := range edit.Items {
		if slices.Contains(base.halted, item.Keep) {
			halted = append(halted, base.sub.packages()[item.Keep-1].label())
		}
	}
	if len(halted) > 0 {
		if !edit.hasNew() && edit.removes(base.sub) == 0 {
			return WriteResult{}, errors.New("these are the packages whose rollout was halted — build a fixed version with a higher number and upload that")
		}
		warnings = append(warnings, "the rollout of these packages was halted. They stay, so customers can get them again: "+strings.Join(halted, ", "))
	}
	// What customers have now is not in the submission, so the list of changes
	// cannot show that they lose it.
	var lost []string
	for _, pkg := range base.replaced {
		if !edit.brings(pkg) {
			lost = append(lost, pkg.describe())
		}
	}
	if len(lost) > 0 {
		warnings = append(warnings, "since the last rollout was halted, customers get these packages from before it. This update is not known to hold them, and the Store stops offering what it does not hold — check that the new set covers the same devices and versions of Windows: "+strings.Join(lost, ", "))
	}
	edit.Spreads = edit.hasNew() || len(halted) > 0
	if !edit.Spreads {
		// Nothing is left to roll out: what remains is removing packages.
		edit.Percentage = 0
	}
	return c.previewMicrosoftWrite(tool, heading, base, microsoftEdits{Packages: edit}, warnings, scopedDelete)
}

// MicrosoftDeletePackagesArgs removes packages from an app.
type MicrosoftDeletePackagesArgs struct {
	AppID     string            `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	FlightID  microsoftFlightID `json:"flight_id,omitempty" jsonschema:"the ID of a package flight, to act on its packages instead of the app's own"`
	Positions []int             `json:"positions" jsonschema:"the positions to remove, counted from 1, as the packages tool lists them"`
	Confirm   string            `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftDeletePackages(ctx context.Context, c *MicrosoftClient, args MicrosoftDeletePackagesArgs) (WriteResult, error) {
	const tool = "delete_packages"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	if len(args.Positions) == 0 {
		return WriteResult{}, errors.New("no positions given — pass --position with the ones to remove, as the packages command lists them")
	}
	base, err := c.packageBase(ctx, tool, args.AppID, args.FlightID)
	if err != nil {
		return WriteResult{}, err
	}
	current := base.sub.packages()
	if err := checkPositions(args.Positions, len(current), "package"); err != nil {
		return WriteResult{}, err
	}
	edit := &microsoftPackagesEdit{}
	for _, pkg := range current {
		if !slices.Contains(args.Positions, pkg.Position) {
			edit.Items = append(edit.Items, microsoftPackageItem{Keep: pkg.Position})
		}
	}
	if len(edit.Items) == 0 && base.FlightID != "" {
		return WriteResult{}, errors.New("that would leave the flight without a package — upload the new ones with `rollout microsoft packages upload --replace-all` instead, or delete the flight with `rollout microsoft flights delete`")
	}
	if len(edit.Items) == 0 {
		return WriteResult{}, errors.New("that would leave the app without a package — upload the new ones with `rollout microsoft packages upload --replace-all` instead, or stop offering the app in Partner Center")
	}
	// The packages are named, so the tool name alone does not force a second
	// confirmation. Removing several does.
	return c.previewPackages(tool, "Remove packages", base, edit, true)
}

// --- CLI front-end ---

var (
	microsoftPackagesArgs       MicrosoftPackagesArgs
	microsoftPackagesFormat     string
	microsoftUploadPackagesArgs MicrosoftUploadPackagesArgs
	microsoftDeletePackagesArgs MicrosoftDeletePackagesArgs
)

var microsoftPackagesCmd = &cobra.Command{
	Use:         "packages",
	Short:       "List the published packages with their versions",
	Annotations: mcpTool("packages"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftPackagesArgs, microsoftPackagesFormat, runMicrosoftPackages)
	},
}

var microsoftUploadPackagesCmd = &cobra.Command{
	Use:   "upload",
	Short: "Publish new packages (previews first; --confirm to apply)",
	Long: `Preview an update with new packages.

Published packages stay unless you say otherwise. --replace 1,2 removes those,
and --replace-all makes the files the complete set.

The new packages go to every customer at once, which takes two confirmations.
--rollout-percentage 10 gives them to 10% of the customers who have the app
first. Raise, finish or halt that with ` + "`rollout microsoft rollout`" + `.

--flight gives the packages to the people in a package flight instead.`,
	Example: `  rollout microsoft packages upload --app 9NBLGGH4R315 --file Contoso.msixbundle --replace-all \
    --rollout-percentage 10
  rollout microsoft packages upload --app 9NBLGGH4R315 --flight <flight-id> --file Contoso.msixbundle --replace-all
  rollout microsoft packages upload --app 9NBLGGH4R315 --file Contoso_x64.msix --replace 2`,
	Annotations: mcpTool("upload_packages"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		// Left at zero, the flag means everybody. Given as zero, it cannot.
		if cmd.Flags().Changed("rollout-percentage") {
			if err := checkPercentage(microsoftUploadPackagesArgs.RolloutPercentage); err != nil {
				return err
			}
		}
		return runMicrosoftWrite(cmd, microsoftUploadPackagesArgs, runMicrosoftUploadPackages)
	},
}

var microsoftDeletePackagesCmd = &cobra.Command{
	Use:         "delete",
	Short:       "Stop offering packages (previews first; --confirm to apply)",
	Long:        "Preview an update without some of the published packages. Customers who have one keep it.",
	Example:     "  rollout microsoft packages delete --app 9NBLGGH4R315 --position 2",
	Annotations: mcpTool("delete_packages"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftDeletePackagesArgs, runMicrosoftDeletePackages)
	},
}

func init() {
	addMicrosoftAppFlag(microsoftPackagesCmd, &microsoftPackagesArgs.AppID)
	addMicrosoftFlightFlag(microsoftPackagesCmd, &microsoftPackagesArgs.FlightID)
	addFormatFlag(microsoftPackagesCmd, &microsoftPackagesFormat)

	up := &microsoftUploadPackagesArgs
	addMicrosoftAppFlag(microsoftUploadPackagesCmd, &up.AppID)
	addMicrosoftFlightFlag(microsoftUploadPackagesCmd, &up.FlightID)
	microsoftUploadPackagesCmd.Flags().StringArrayVar(&up.Files, "file", nil, "a package file; repeat for several")
	microsoftUploadPackagesCmd.Flags().IntSliceVar(&up.Replace, "replace", nil, "positions of published packages to remove")
	microsoftUploadPackagesCmd.Flags().BoolVar(&up.ReplaceAll, "replace-all", false, "remove every published package")
	microsoftUploadPackagesCmd.Flags().Float64Var(&up.RolloutPercentage, "rollout-percentage", 0, "share of existing customers who get the new packages first, from 1 to 100 (default: everybody)")
	addConfirmFlag(microsoftUploadPackagesCmd, &up.Confirm)

	del := &microsoftDeletePackagesArgs
	addMicrosoftAppFlag(microsoftDeletePackagesCmd, &del.AppID)
	addMicrosoftFlightFlag(microsoftDeletePackagesCmd, &del.FlightID)
	microsoftDeletePackagesCmd.Flags().IntSliceVar(&del.Positions, "position", nil, "positions to remove, counted from 1")
	addConfirmFlag(microsoftDeletePackagesCmd, &del.Confirm)

	microsoftPackagesCmd.AddCommand(microsoftUploadPackagesCmd, microsoftDeletePackagesCmd)
}
