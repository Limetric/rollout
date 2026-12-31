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
	addTool(reg, client, "packages",
		"List a packaged app's published packages, or those of a package flight, with their position, version, architecture and device families.",
		runMicrosoftPackages)
	addTool(reg, client, "rollout",
		"Show whether a packaged app's newest packages are being rolled out gradually, and to what percentage of customers.",
		runMicrosoftRollout)
	addTool(reg, client, "flights",
		"List a packaged app's package flights, which give people in chosen groups other packages, with their flight_id, groups, rank and submissions.",
		runMicrosoftFlights)
	addTool(reg, client, "addons",
		"List the add-ons of the account's apps, or of one packaged app, with the addon_id that identifies each one, its type and its submissions. Microsoft's API does not support subscriptions and refuses to list the add-ons of an app that has one; the message names those apps, whose add-ons only Partner Center shows.",
		runMicrosoftAddOns)
	addTool(reg, client, "pricing",
		"Read the published price of a packaged app or an add-on: the base price tier and the markets that differ from it. Amounts come from Microsoft's price table, which exists for apps only. Never work out an amount from a tier's number.",
		runMicrosoftPricing)
	addTool(reg, client, "price_tiers",
		"List the price tiers a packaged app can have, with the amount customers pay for each in the given markets.",
		runMicrosoftPriceTiers)
	addTool(reg, client, "submission_status",
		"Show whether a submission is a draft, in certification, rejected, waiting for publication or live, with the errors and certification reports behind it.",
		runMicrosoftSubmissionStatus)

	addTool(reg, client, "update_listing",
		"Change one locale's listing text. Fields left out keep their published value; name a field in clear to empty it. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftUpdateListing)
	addTool(reg, client, "update_pricing",
		"Change the price tier of a packaged app: the base price, prices of single markets, or both. Take price IDs from price_tiers. Returns a preview with the old and new amounts and a confirm token; confirming sends a new submission to certification. Add-ons are not supported.",
		runMicrosoftUpdatePricing)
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

	addTool(reg, client, "upload_packages",
		"Publish new packages of a packaged app, to every customer or to a percentage first, or only to the people in a package flight. Published packages stay unless named in replace. Returns a preview and a confirm token; confirming sends a new submission to certification. Reaching every customer takes two confirmations.",
		runMicrosoftUploadPackages)
	addTool(reg, client, "delete_packages",
		"Stop offering published packages, by position. Returns a preview and a confirm token; confirming sends a new submission to certification.",
		runMicrosoftDeletePackages)
	addTool(reg, client, "update_rollout",
		"Change the percentage of customers who get the newest packages while a gradual rollout is in progress. Returns a preview and a confirm token; confirming takes effect at once.",
		runMicrosoftUpdateRollout)
	addTool(reg, client, "halt_rollout",
		"Stop a gradual rollout. Customers who have the new packages keep them, and it cannot be resumed. Returns a preview and a confirm token, and takes two confirmations.",
		runMicrosoftHaltRollout)
	addTool(reg, client, "finalize_rollout",
		"End a gradual rollout by giving the new packages to every customer, which cannot be undone. Returns a preview and a confirm token, and takes two confirmations.",
		runMicrosoftFinalizeRollout)
	addTool(reg, client, "create_flight",
		"Create a package flight for groups of people. It holds nothing until upload_packages is called with its flight_id. Its name, groups and rank cannot be changed through the API later. Returns a preview and a confirm token.",
		runMicrosoftCreateFlight)
	addTool(reg, client, "delete_flight",
		"Delete a package flight, which cannot be undone. Returns a preview and a confirm token, and takes two confirmations for a flight that was published.",
		runMicrosoftDeleteFlight)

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
	addTool(reg, client, "exe_packages",
		"List the installers in the draft of an MSI or EXE app: address, type, architecture, languages and silent install parameters.",
		runExePackages)
	addTool(reg, client, "add_exe_package",
		"Add an installer that the publisher hosts to the draft of an MSI or EXE app, for example for another architecture. Returns a preview and a confirm token; confirming saves the draft and does not submit it.",
		runExeAddPackage)
	addTool(reg, client, "update_exe_package",
		"Change one installer in the draft of an MSI or EXE app, usually to the address of a new version. Fields left out keep their value. Returns a preview and a confirm token; confirming saves the draft and does not submit it.",
		runExeUpdatePackage)
	addTool(reg, client, "delete_exe_package",
		"Remove one installer from the draft of an MSI or EXE app. Returns a preview and a confirm token, and takes two confirmations; confirming saves the draft and does not submit it.",
		runExeDeletePackage)
	addTool(reg, client, "submit_exe",
		"Send the whole draft of an MSI or EXE app to certification, including changes made in Partner Center. Returns a preview of the draft and a confirm token, and takes two confirmations.",
		runExeSubmit)
	return nil
}
