package main

import "context"

// registerMicrosoftTools registers every Microsoft Store tool on the MCP
// server. Keep it in step with microsoftPlatform.Commands; mcp_test.go compares
// the two.
func registerMicrosoftTools(ctx context.Context, reg *toolRegistrar) error {
	client, err := newMicrosoftClient(ctx)
	if err != nil {
		return err
	}
	addTool(reg, client, "apps",
		"List the apps registered to the Partner Center account, with the app_id that identifies each one, and whether it has a published submission and one in progress.",
		runMicrosoftApps)
	return nil
}
