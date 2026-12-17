package main

import (
	"context"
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
		microsoftSubmissionCmd,
	},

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
