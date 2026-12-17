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

	addTool(reg, client, "listing",
		"Read the published store listing text of a packaged (MSIX) app, per locale. A submission in progress is reported next to it, not mixed in.",
		runMicrosoftListing)
	addTool(reg, client, "images",
		"List a packaged app's published screenshots, logos and promotional images with their locale, type and position.",
		runMicrosoftImages)
	addTool(reg, client, "trailers",
		"List a packaged app's published trailers with their position and the title and thumbnail per locale.",
		runMicrosoftTrailers)
	addTool(reg, client, "details",
		"Read a packaged app's published properties: category, declarations, certification notes, visibility, market availability and publication timing.",
		runMicrosoftDetails)
	addTool(reg, client, "submission_status",
		"Show whether a submission is a draft, in certification, rejected, waiting for publication or live, with the errors and certification reports behind it.",
		runMicrosoftSubmissionStatus)

	addTool(reg, client, "update_listing",
		"Change one locale's listing text. Fields left out keep their published value; name a field in clear to empty it. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftUpdateListing)
	addTool(reg, client, "sync_listing",
		"Reconcile a local metadata directory with the published listings of several locales in one submission. Returns a preview and a confirm token; confirming sends it to certification.",
		runMicrosoftSyncListing)
	addTool(reg, client, "upload_images",
		"Add PNG images to a listing, or replace the ones at given positions. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftUploadImages)
	addTool(reg, client, "reorder_images",
		"Change the order of a listing's images of one type. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftReorderImages)
	addTool(reg, client, "delete_images",
		"Remove images from a listing by position. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftDeleteImages)
	addTool(reg, client, "upload_trailer",
		"Add a trailer with its title and thumbnail, or replace one. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftUploadTrailer)
	addTool(reg, client, "reorder_trailers",
		"Change the order of an app's trailers. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftReorderTrailers)
	addTool(reg, client, "delete_trailers",
		"Remove trailers by position. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftDeleteTrailers)
	addTool(reg, client, "update_details",
		"Change a packaged app's category, declarations, certification notes, visibility, market availability or publication timing. Prices and packages are never touched. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftUpdateDetails)

	addTool(reg, client, "exe_listing",
		"Read the listing text in the draft of an MSI or EXE app, per locale. The published version cannot be read.",
		runExeListing)
	addTool(reg, client, "exe_images",
		"List the screenshots and logos in the draft of an MSI or EXE app with their locale, type, position and size.",
		runExeImages)
	addTool(reg, client, "exe_details",
		"Read the properties in the draft of an MSI or EXE app: category, website, support and privacy links, declarations, hardware, markets and pricing.",
		runExeDetails)
	addTool(reg, client, "exe_submission_status",
		"Show whether the draft of an MSI or EXE app is complete, and whether a submission is in progress, published or failed.",
		runExeSubmissionStatus)
	addTool(reg, client, "update_exe_listing",
		"Change one locale's listing text in the draft of an MSI or EXE app. Fields left out keep their value; name a field in clear to empty it. Returns a preview and a confirm token; confirming saves the draft and does not submit it.",
		runExeUpdateListing)
	addTool(reg, client, "sync_exe_listing",
		"Reconcile a local metadata directory with the draft listings of an MSI or EXE app. Returns a preview and a confirm token; confirming saves the draft and does not submit it.",
		runExeSyncListing)
	addTool(reg, client, "upload_exe_images",
		"Add PNG screenshots or logos to the draft of an MSI or EXE app, or replace the ones at given positions. Returns a preview and a confirm token; confirming saves the draft and does not submit it.",
		runExeUploadImages)
	addTool(reg, client, "reorder_exe_images",
		"Change the order of screenshots in the draft of an MSI or EXE app. Returns a preview and a confirm token; confirming saves the draft and does not submit it.",
		runExeReorderImages)
	addTool(reg, client, "delete_exe_images",
		"Remove images from the draft of an MSI or EXE app by position. Returns a preview and a confirm token; confirming saves the draft and does not submit it.",
		runExeDeleteImages)
	addTool(reg, client, "update_exe_details",
		"Change the category, contacts, privacy policy, declarations, hardware, discoverability or markets in the draft of an MSI or EXE app. Pricing and packages are never touched. Returns a preview and a confirm token; confirming saves the draft and does not submit it.",
		runExeUpdateDetails)
	addTool(reg, client, "submit_exe",
		"Send the whole draft of an MSI or EXE app to certification, including changes made in Partner Center. Returns a preview of the draft and a confirm token, and takes two confirmations.",
		runExeSubmit)
	return nil
}
