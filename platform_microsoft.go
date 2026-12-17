package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// microsoftPlatformName is the Microsoft Store's namespace. It is a constant
// for the same reason playPlatformName is: code the platform value refers to
// needs the name.
const microsoftPlatformName = "microsoft"

// microsoftPlatform is the Microsoft Store surface: `rollout microsoft …` on
// the CLI and `microsoft_…` over MCP.
var microsoftPlatform = registerPlatform(&Platform{
	Name:  microsoftPlatformName,
	Title: "Microsoft Store",
	Short: "Microsoft Store (Partner Center) app management",

	// Keep this list in sync with registerMicrosoftTools in mcp_microsoft.go.
	Commands: []*cobra.Command{
		microsoftAppsCmd,
		microsoftListingCmd,
		microsoftImagesCmd,
		microsoftTrailersCmd,
		microsoftDetailsCmd,
		microsoftPackagesCmd,
		microsoftRolloutCmd,
		microsoftFlightsCmd,
		microsoftSubmissionCmd,
		microsoftExeCmd,
	},

	ConfigCommands: []*cobra.Command{microsoftSetSellerIDCmd},

	Login:       microsoftLoginCmd,
	RegisterMCP: registerMicrosoftTools,
	NewApplier:  func(ctx context.Context) (mutationApplier, error) { return newMicrosoftClient(ctx) },
	ShowConfig:  microsoftShowConfig,
	Doctor:      microsoftDoctor,
	Configured:  microsoftConfigured,
})

// runMicrosoftRead builds the client, runs a read handler, and renders the
// result.
func runMicrosoftRead[A, R any](cmd *cobra.Command, args A, format string, handler func(context.Context, *MicrosoftClient, A) (R, error)) error {
	if err := refuseEmptyFlight(cmd); err != nil {
		return err
	}
	client, err := newMicrosoftClient(cmd.Context())
	if err != nil {
		return err
	}
	res, err := handler(cmd.Context(), client, args)
	if err != nil {
		return err
	}
	return printReadResult(cmd, format, res)
}

// runMicrosoftWrite builds the client, runs a write handler, and prints the
// result.
func runMicrosoftWrite[A any](cmd *cobra.Command, args A, handler func(context.Context, *MicrosoftClient, A) (WriteResult, error)) error {
	if err := refuseEmptyFlight(cmd); err != nil {
		return err
	}
	client, err := newMicrosoftClient(cmd.Context())
	if err != nil {
		return err
	}
	res, err := handler(cmd.Context(), client, args)
	if err != nil {
		return err
	}
	return printWriteResult(cmd, res)
}

// addMicrosoftAppFlag registers --app. There is no configured default: an
// account usually holds several apps, and a write goes to certification.
func addMicrosoftAppFlag(cmd *cobra.Command, dst *string) {
	cmd.Flags().StringVar(dst, "app", "", "Store ID of the app, as `rollout microsoft apps` lists it")
}

// addMicrosoftFlightFlag registers --flight.
func addMicrosoftFlightFlag(cmd *cobra.Command, dst *string) {
	cmd.Flags().StringVar(dst, "flight", "", "ID of a package flight, as `rollout microsoft flights` lists it (default: the app's own packages)")
}

// refuseEmptyFlight rejects --flight "", which a script gets from a variable that
// is not set. Taking it for no flight would turn an update for a few testers
// into one for every customer.
func refuseEmptyFlight(cmd *cobra.Command) error {
	if f := cmd.Flags().Lookup("flight"); f != nil && f.Changed && strings.TrimSpace(f.Value.String()) == "" {
		return errors.New("--flight is empty — pass the ID of a flight, or leave the flag out to act on the app itself")
	}
	return nil
}

// refuseEmptyFlags rejects --flag "". The handler cannot tell it from a flag
// that was never given, and ignoring a request to empty a field would be worse
// than asking for --clear.
func refuseEmptyFlags(cmd *cobra.Command) error {
	var err error
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if err == nil && f.Value.Type() == "string" && strings.TrimSpace(f.Value.String()) == "" {
			err = fmt.Errorf("--%s is empty — to empty a field, name it in --clear instead", f.Name)
		}
	})
	return err
}

// readBoolFlags sets the destination of each boolean flag that was given. A flag
// is false whether it was given or not, and only a given one is a change.
func readBoolFlags(cmd *cobra.Command, flags map[string]**bool) error {
	for name, dst := range flags {
		if !cmd.Flags().Changed(name) {
			continue
		}
		on, err := cmd.Flags().GetBool(name)
		if err != nil {
			return err
		}
		*dst = &on
	}
	return nil
}
