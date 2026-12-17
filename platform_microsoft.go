package main

import (
	"context"

	"github.com/spf13/cobra"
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
	},

	Login:       microsoftLoginCmd,
	RegisterMCP: registerMicrosoftTools,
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
