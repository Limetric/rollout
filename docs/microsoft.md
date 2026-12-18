# Microsoft Store

How to connect `rollout` to Partner Center, and what it can do there today.

- [Prerequisites](#prerequisites)
- [Guided setup](#guided-setup)
- [Manual setup (CI)](#manual-setup-ci)
- [Checking the setup](#checking-the-setup)
- [Tool coverage](#tool-coverage)
- [Changing an app](#changing-an-app)
- [Syncing a directory](#syncing-a-directory)
- [Images and trailers](#images-and-trailers)
- [Packages](#packages)
- [Gradual rollouts](#gradual-rollouts)
- [Package flights](#package-flights)
- [MSI and EXE apps](#msi-and-exe-apps)
- [What each kind of app supports](#what-each-kind-of-app-supports)
- [What the API cannot change](#what-the-api-cannot-change)
- [Troubleshooting](#troubleshooting)

## Prerequisites

`rollout` signs in as a Microsoft Entra application, which is the method Microsoft
documents for the Store submission API. There is no browser sign-in.

1. Have a Microsoft Entra directory in which you are a Global administrator. You
   can create a new one from Partner Center.
2. In Partner Center, open **Account settings** and associate that directory with
   your account.
3. On the **Users** page, add a **Microsoft Entra application** and give it the
   **Manager** role. If you create a new one, Partner Center also asks for a
   **Reply URL**. `rollout` never uses it, so any address that is unique in your
   directory will do, such as `https://localhost/rollout`.
4. Open the application there. Copy its **Tenant ID** and **Client ID**, then
   choose **Add new key** and copy the key. Partner Center shows the key once.

Manager is the role Microsoft's
[setup instructions](https://learn.microsoft.com/en-us/windows/uwp/monetize/create-and-manage-submissions-using-windows-store-services)
require, and they name no narrower one that works. Use an application of its own
for `rollout`, so that its key can be revoked without affecting anything else.

Apps are created in Partner Center, not through the API. An app also needs its
first submission completed there, including the age ratings questionnaire, before
the API can create others.

## Guided setup

```bash
rollout login microsoft
```

This asks for the three values and checks them with Microsoft. Credentials that
Entra rejects are not saved. If only Partner Center access is missing, a first
sign-in is saved so that you can grant the role and run `rollout doctor
microsoft` again. An existing sign-in is replaced only once the new one works.

The IDs go into `config.toml`. The key goes into the token store (`0600`, next to
the other platforms' sign-ins), and `ROLLOUT_TOKEN_STORE` moves it.

Scripts pass the key on standard input. There is no flag for it, because
command lines end up in shell history and process lists:

```bash
printf '%s' "$KEY" | rollout login microsoft \
  --tenant-id 00000000-0000-0000-0000-000000000000 \
  --client-id 00000000-0000-0000-0000-000000000000 \
  --client-secret-stdin
```

## Manual setup (CI)

Everything can come from the environment, with no sign-in and no config file:

| Variable | Meaning |
| --- | --- |
| `MICROSOFT_TENANT_ID` | Entra tenant ID, or a verified domain of the tenant |
| `MICROSOFT_CLIENT_ID` | client ID of the Entra application |
| `MICROSOFT_CLIENT_SECRET` | the application's key |
| `MICROSOFT_SELLER_ID` | seller ID of the account, only for [MSI and EXE apps](#msi-and-exe-apps) |
| `MICROSOFT_API_BASE_URL` | endpoint override (tests), `https://` unless it is local |
| `MICROSOFT_EXE_API_BASE_URL` | the same for the API of MSI and EXE apps |
| `ROLLOUT_TOKEN_STORE` | where the saved key lives |

The IDs can also be written by hand:

```toml
[microsoft]
tenant_id = "00000000-0000-0000-0000-000000000000"
client_id = "00000000-0000-0000-0000-000000000000"
seller_id = "12345678"   # only for MSI and EXE apps
```

Environment variables win over saved values. A `client_secret` in the TOML file
is refused with an error rather than used, because config files get copied and
committed.

## Checking the setup

```bash
rollout doctor microsoft            # signs in and calls Partner Center
rollout doctor microsoft --offline  # configuration only, no network
```

| Check | What it does | What a failure means |
| --- | --- | --- |
| `entra sign-in` | requests an access token | the tenant ID, client ID or key is wrong, or the key expired |
| `partner center` | reads the app list | the application is not part of the Partner Center account, or lacks the Manager role |

Access tokens last an hour and are renewed as needed, so a long-running
`rollout mcp` keeps working. They are never written to disk.

A plain `rollout doctor` checks the Microsoft Store only once something about it
is configured. The MCP server starts without these tools when the credentials
are missing, so a setup that only uses Google Play needs no changes.

## Tool coverage

| CLI | MCP | What it does |
| --- | --- | --- |
| `rollout microsoft apps` | `microsoft_apps` | list the account's apps with their Store IDs and published and pending submissions |
| `rollout microsoft listing` | `microsoft_listing` | published listing text by locale |
| `rollout microsoft listing set` | `microsoft_update_listing` | change one locale's text |
| `rollout microsoft listing sync` | `microsoft_sync_listing` | sync a directory with several locales, text and images |
| `rollout microsoft images` | `microsoft_images` | published screenshots, logos and promotional images, with locale, type and position |
| `rollout microsoft images upload` | `microsoft_upload_images` | add images, or replace some |
| `rollout microsoft images reorder` | `microsoft_reorder_images` | change the order |
| `rollout microsoft images delete` | `microsoft_delete_images` | remove images by position |
| `rollout microsoft trailers` | `microsoft_trailers` | published trailers with their titles and thumbnails |
| `rollout microsoft trailers upload` | `microsoft_upload_trailer` | add or replace a trailer |
| `rollout microsoft trailers reorder` | `microsoft_reorder_trailers` | change the order |
| `rollout microsoft trailers delete` | `microsoft_delete_trailers` | remove trailers by position |
| `rollout microsoft details` | `microsoft_details` | category, declarations, certification notes, visibility, markets and publication timing |
| `rollout microsoft details set` | `microsoft_update_details` | change those |
| `rollout microsoft packages` | `microsoft_packages` | published packages with version, architecture and device families |
| `rollout microsoft packages upload` | `microsoft_upload_packages` | publish new packages, to everybody or to a percentage first |
| `rollout microsoft packages delete` | `microsoft_delete_packages` | stop offering packages, by position |
| `rollout microsoft rollout` | `microsoft_rollout` | how far the newest packages are rolled out |
| `rollout microsoft rollout set` | `microsoft_update_rollout` | change the percentage of a running rollout |
| `rollout microsoft rollout halt` | `microsoft_halt_rollout` | stop handing out the new packages |
| `rollout microsoft rollout finalize` | `microsoft_finalize_rollout` | give the new packages to everybody |
| `rollout microsoft flights` | `microsoft_flights` | package flights with their groups, rank and submissions |
| `rollout microsoft flights create` | `microsoft_create_flight` | create a flight for groups of people |
| `rollout microsoft flights delete` | `microsoft_delete_flight` | delete a flight |
| `rollout microsoft addons` | `microsoft_addons` | add-ons with their Store IDs, app, type and submissions |
| `rollout microsoft pricing` | `microsoft_pricing` | published price of an app or add-on, and the markets that differ |
| `rollout microsoft pricing set` | `microsoft_update_pricing` | change the price of an app |
| `rollout microsoft pricing tiers` | `microsoft_price_tiers` | price tiers an app can have, with amounts by market |
| `rollout microsoft submission status` | `microsoft_submission_status` | whether a submission is in certification, rejected or live, and why |

These use the
[submission API for packaged (MSIX) apps](https://learn.microsoft.com/en-us/windows/uwp/monetize/manage-app-submissions).
The price of an app can be changed, that of an add-on only read. See
[Prices and add-ons](#prices-and-add-ons).

Every command about one app takes `--app` with the Store ID that `rollout
microsoft apps` shows. There is no default app.

MSI and EXE apps have a separate API and commands of their own:

| CLI | MCP | What it does |
| --- | --- | --- |
| `rollout microsoft exe listing` | `microsoft_exe_listing` | listing text in the draft, by locale |
| `rollout microsoft exe listing set` | `microsoft_update_exe_listing` | change one locale's text |
| `rollout microsoft exe listing sync` | `microsoft_sync_exe_listing` | sync a directory with several locales, text and images |
| `rollout microsoft exe images` | `microsoft_exe_images` | screenshots and logos in the draft, with locale, type, position and size |
| `rollout microsoft exe images upload` | `microsoft_upload_exe_images` | add images, or replace some |
| `rollout microsoft exe images reorder` | `microsoft_reorder_exe_images` | change the order |
| `rollout microsoft exe images delete` | `microsoft_delete_exe_images` | remove images by position |
| `rollout microsoft exe details` | `microsoft_exe_details` | category, contacts, privacy policy, declarations, hardware, markets and pricing |
| `rollout microsoft exe details set` | `microsoft_update_exe_details` | change those, except pricing |
| `rollout microsoft exe packages` | `microsoft_exe_packages` | installers in the draft, with their ID, address, architecture and languages |
| `rollout microsoft exe packages add` | `microsoft_add_exe_package` | add an installer that you host |
| `rollout microsoft exe packages set` | `microsoft_update_exe_package` | change one, usually to the address of a new version |
| `rollout microsoft exe packages delete` | `microsoft_delete_exe_package` | remove one |
| `rollout microsoft exe submission status` | `microsoft_exe_submission_status` | whether the draft is complete, and how a submission is doing |
| `rollout microsoft exe submission submit` | `microsoft_submit_exe` | send the whole draft to certification |

These take `--app` with the app's product ID, and work on a draft. See
[MSI and EXE apps](#msi-and-exe-apps). That API cannot list apps, so do not read
one that `microsoft apps` leaves out as proof that it does not exist.

## Changing an app

This section is about packaged apps. [MSI and EXE apps](#msi-and-exe-apps) work
differently.

```bash
rollout microsoft listing set --app 9NBLGGH4R315 --locale en-us \
  --release-notes "Faster startup"        # shows a preview and a token
rollout confirm <token>                   # sends it to certification
rollout microsoft submission status --app 9NBLGGH4R315
```

Partner Center keeps an app's listings, images, properties, prices and packages
together in one *submission*. Confirming a change:

1. checks that the published version, the account and any local files are still
   the ones the preview showed;
2. creates a new submission, which starts as a copy of the published one;
3. makes the change in the copy, uploads new files, and reads the whole
   submission back to check that nothing else changed;
4. commits it once, which sends it to certification.

If a step before the commit fails, the new submission is deleted and nothing is
published. If the answer to the commit gets lost, `rollout` asks for the
submission's status before it tries again, and reports when it cannot tell.

**An app has one submission at a time.** While one is in progress, whether from
`rollout` or from Partner Center, other changes are refused. `rollout` never
touches a submission it did not create. Combine changes where you can:
`listing sync` puts the text and images of every locale into one submission.

The preview shows which markets, visibility and publication timing the new
submission carries. An app set to publish manually stays on hold after
certification until you publish it in Partner Center.

`submission status` gives Partner Center's own status and a `stage`:

| Stage | Meaning |
| --- | --- |
| `draft` | not sent to certification |
| `pending_certification` | being checked |
| `rejected` | refused; `errors` and `certification_reports` say why |
| `awaiting_publication` | certified, and waiting for its date or for you |
| `publishing`, `published` | going live, live |
| `publication_failed`, `canceled` | ended without going live |

A rejected submission stays in Partner Center and blocks the next change until
you fix or delete it there.

**Clearing a field is explicit.** A field you leave out keeps its published
value. To empty one, name it: `--clear release_notes`. In a JSON file or a synced
directory, an empty value or an empty file does the same.

**Markets.** `details set --exclude-market BR` stops selling in a market, and
`--include-market BR` sells there again at the base price. A market that has its
own price is refused, because excluding it would erase that price.

**Removing media.** Removing or replacing one image or trailer takes one
confirmation. Any command that takes away two or more published ones, or the last
of its kind, takes two.

**Guard rails.** Two settings in `[play.safety]` count for both stores.
`blocked_operations` (or `PLAY_BLOCKED_OPS`) matches tool names without their
platform, so blocking `update_listing` blocks it for both. `max_rollout_fraction`
(or `PLAY_MAX_ROLLOUT_FRACTION`) also limits the packages of Microsoft Store
apps: with `0.2`, a rollout stops at 20%, and neither finalizing one nor
uploading packages for everybody is possible.

## Syncing a directory

```
metadata/microsoft/
└── en-us/
    ├── title.txt
    ├── description.txt
    ├── release_notes.txt
    ├── features.txt          one per line
    ├── keywords.txt          one per line
    └── images/
        ├── StoreLogoSquare.png
        └── Screenshot/
            ├── 01.png
            └── 02.png
```

```bash
rollout microsoft listing sync --app 9NBLGGH4R315 --dir metadata/microsoft --images
```

| File | Limit |
| --- | --- |
| `title.txt` | one of the names reserved for the app |
| `description.txt` | 10,000 characters |
| `short_description.txt` | 1,000 characters |
| `release_notes.txt` | 1,500 characters |
| `features.txt` | 20 lines of 200 characters |
| `keywords.txt` | none documented for the API |
| `short_title.txt` | 50 characters |
| `sort_title.txt`, `voice_title.txt` | 255 characters |
| `minimum_hardware.txt`, `recommended_hardware.txt` | 11 lines of 200 characters |
| `developed_by.txt`, `copyright.txt`, `license_terms.txt` | none documented |

- A file name that is not in the table is an error, not a silent skip.
- Text is synced by default. `--images` adds the images, in file-name order,
  ahead of the published ones. `--delete-missing` removes published images that
  the directory does not have. A file for a type that holds one image, such as a
  logo, replaces the published one without that flag.
- `--add-locales` creates listings for new locales. Each needs `title.txt`,
  `description.txt` and a screenshot.
- Captions and trailers have their own commands. An image that stays keeps its
  caption.
- The API gives no hash for a published image. `rollout` puts part of the hash in
  the name of each file it uploads, and a later sync recognizes it by that. An
  image uploaded in Partner Center counts as different, so the first sync with
  `--images` uploads the directory's copy again.

## Images and trailers

Images are addressed by locale, type and position, as `rollout microsoft images`
lists them. Files are checked before anything is sent: PNG, at most 50 MB, and
the size
[Microsoft documents](https://learn.microsoft.com/en-us/windows/apps/publish/publish-your-app/msix/screenshots-and-images)
for the type.

| Type | Pixels | Per locale |
| --- | --- | --- |
| `Screenshot` (desktop) | 1366×768 to 3840×2160, either orientation | 10 |
| `XboxScreenshot` | 1920×1080 to 3840×2160 | 8 |
| `HoloLensScreenshot` | 1268×720 to 3840×2160 | 8 |
| `MobileScreenshot`, `SurfaceHubScreenshot` | not checked | 8 |
| `StoreLogo9x16` (poster) | 720×1080 or 1440×2160 | 1 |
| `StoreLogoSquare` (box art) | 1080×1080 or 2160×2160 | 1 |
| `Icon` | 300×300 | 1 |
| `PromotionalArt16x9` | 1920×1080 or 3840×2160 | 1 |
| `PromotionalArtwork2400X1200` | 2400×1200 | 1 |
| `XboxBrandedKeyArt` | 584×800 | 1 |
| `XboxTitledHeroArt` | 1920×1080 | 1 |
| `XboxFeaturedPromotionalArt` | 1080×1080 | 1 |
| `SquareIcon358X358`, `BackgroundImage1000X800`, `PromotionalArtwork414X180` | as named | 1 |

Trailers belong to the app rather than to a locale. Each has a title and a
thumbnail per locale: an MP4 or MOV video of up to 2 GB, with a 1920×1080 PNG
thumbnail. The video itself must be 1920×1080 as well, which Partner Center
checks and `rollout` does not. The API accepts trailers only for apps that
Microsoft has given the permission, and `rollout` says so when one has not.

## Packages

```bash
rollout microsoft packages --app 9NBLGGH4R315     # what is published
rollout microsoft packages upload --app 9NBLGGH4R315 \
  --file Contoso.msixbundle --replace-all --rollout-percentage 10
```

`upload` takes `.msix`, `.appx`, `.msixbundle`, `.appxbundle`, `.msixupload` and
`.appxupload` files of up to 25 GB. It reads the manifest in each and refuses a
package that belongs to another app or publisher. The preview shows version,
architecture, size and SHA-256, and a file that changes before you confirm is
refused. Uploading needs free space for a second copy in the temporary
directory. Testing the packages with the Windows App Certification Kit is up to
you.

**Published packages stay** unless you name them with `--replace 1,2`, or pass
`--replace-all`. The Store gives a device the highest version that it can run, so
an old package next to a new one is harmless, but one that is *newer* than your
upload wins. The preview warns about that. Two packages with the same version
and architecture are refused.

**Without `--rollout-percentage`, every customer gets the new packages at once.**
That takes two confirmations, because nothing takes an update back from a device.

`packages delete --position 2` stops offering a package. Customers who have it
keep it.

A package keeps its name and gets part of its hash added to it. `rollout`
recognizes it by that, and does not send a package again that is already
published.

## Gradual rollouts

A rollout gives new packages to a random share of the customers who have the app,
on Windows 10 build 10586 or later. Listing changes in the same submission are
for everybody. The percentage counts from the moment the submission is
published.

```bash
rollout microsoft rollout --app 9NBLGGH4R315                       # how far is it?
rollout microsoft rollout set --app 9NBLGGH4R315 --percentage 50
rollout microsoft rollout finalize --app 9NBLGGH4R315              # everybody
rollout microsoft rollout halt --app 9NBLGGH4R315                  # stop
```

These act on the published submission. A confirmed change takes effect without
certification.

- **Percentages go from 1 to 100**, unlike Google Play's fractions.
- **100% is not the end.** Some devices keep getting the old packages until you
  finalize, and the app takes no other update before you finalize or halt.
- **Halting and finalizing cannot be undone**, so they take two confirmations.
  After a halt, customers who have the new packages keep them.
- **After a halt, update the packages first.** The next submission starts as a
  copy of the halted one. `rollout` refuses changes to listings or details until
  you upload fixed packages or delete the halted ones, because the halted
  packages would go out again. The preview names the ones that would stay, and
  the earlier packages that customers still get but the update does not hold.

## Package flights

A flight gives the people in chosen groups other packages than everybody else,
for example a beta. Listings, prices and markets are the same for all.

```bash
rollout microsoft flights --app 9NBLGGH4R315
rollout microsoft flights create --app 9NBLGGH4R315 --name Beta --group 1152921504606962205
flight=43e448df-97c9-4a43-a0bc-2a445e736bcd
rollout microsoft packages upload --app 9NBLGGH4R315 --flight $flight --file Contoso.msixbundle --replace-all
rollout microsoft submission status --app 9NBLGGH4R315 --flight $flight
```

`packages`, `rollout` and `submission status` act on a flight when they get
`--flight`, and on the app itself when they do not. An empty flight ID is
refused, on the command line and over MCP, so that an unset variable or a failed
lookup cannot publish a beta to every customer.

- **Groups come from Partner Center**, where they are called known user groups.
  The API neither lists them nor changes who is in them, so copy the ID from
  there.
- **Name, groups and rank cannot be changed through the API** once the flight
  exists. Use **Modify** in Partner Center.
- **The highest flight wins.** People in several flights get the packages of the
  highest-ranked one, even when a lower one has a higher version. A new flight
  ranks highest unless you pass `--rank-above <flight>`.
- **A preview holds only for the audience it shows.** When the groups or ranks of
  the app's flights change before you confirm, preview again.
- **A flight replaces the app's own packages** for the people in it. Include a
  package for every device the app supports.
- **A flight goes through certification too**, and has one submission at a time,
  separate from the app's.
- **An upload takes one confirmation**, because it does not reach every customer.
  `max_rollout_fraction` still applies, as it does to Google Play's testing
  tracks.
- **Deleting a flight cannot be undone**, and takes two confirmations once it was
  published. People keep its packages until they are offered a higher version. A
  submission in progress has to finish or be deleted in Partner Center first.
  Deleting can take up to 30 minutes.

To give a flight's packages to everybody, upload the same files without
`--flight`.

## Prices and add-ons

```bash
rollout microsoft addons --app 9NBLGGH4R315 --format table
rollout microsoft pricing --app 9NBLGGH4R315
rollout microsoft pricing --app 9NBLGGH4R315 --market US,DE,JP
rollout microsoft pricing --addon 9NBLGGH4TNMP
rollout microsoft pricing tiers --app 9NBLGGH4R315 --market US,DE --format table
```

The API describes a price as a base tier, such as `Tier1012`, plus the markets
that differ from it. `pricing` lists the base price, those markets and the US;
every other market follows the base price. `--market` picks the markets to show,
and `--all-markets` shows all of them.

Before an app's first release, `pricing tiers` takes the price table from its
first submission, so start one in Partner Center to see the tiers.

| Status | Meaning |
| --- | --- |
| `priced` | `Free` or a price tier |
| `not_available` | not sold in that market |
| `unverified` | the base price, but `rollout` could not check that the Store has this market |
| `unknown` | the API does not say what the price is, or uses a name that `rollout` does not know |

This is the published price. A submission in progress is mentioned and not mixed
in. Reading never creates a draft.

### Changing the price of an app

```bash
rollout microsoft pricing tiers --app 9NBLGGH4R315 --market US,DE --format table
rollout microsoft pricing set --app 9NBLGGH4R315 --base Tier1052
rollout microsoft pricing set --app 9NBLGGH4R315 --market DE=Tier1042,JP=Tier1032
rollout microsoft pricing set --app 9NBLGGH4R315 --follow-base DE
```

A new base price applies in every market that has no price of its own. The
preview names each market whose price changes, with the old and new amounts from
Microsoft's price table. Markets you do not name keep their setting. Confirming
sends a submission to certification, as for any other change. It is refused when
the published price or the price table changed since the preview.

- Making the app free anywhere takes two confirmations: customers who get it for
  free keep it.
- A market where the app is not sold has no price to change. Start selling there
  first with `details set --include-market`.
- An app priced with Partner Center's current pricing is refused, like every other
  change to it.
- Look in Partner Center for sales and scheduled price changes first. The API does
  not show them, and may refuse the submission because of them.
- **Add-ons cannot be changed.** The API does not return the free-form market
  prices that an add-on may have, so an update could erase them without a trace.

### What the API leaves out

- **Prices set with Partner Center's current pricing.** Their base price comes
  back as `Base`, which `pricing` reports as `unknown`.
- **Free-form market prices, scheduled price changes and sales.** The API does
  [not return them](https://github.com/microsoft/msstore-cli/issues/195), so
  nothing here tells you that they exist. Check Partner Center before you rely
  on a price.
- **Amounts for add-ons.** Amounts come from
  [Microsoft's price table](https://learn.microsoft.com/en-us/windows/uwp/monetize/get-price-tiers-for-an-app-submission),
  which exists for apps only. The number in a tier's name is not an amount.
- **Whether an add-on's market exists.** Without a price table, `pricing` cannot
  check a code such as `UK` (the Store has `GB`), and reports `unverified`. The
  same goes for an app when its price table cannot be read.
- **Subscriptions.** The API supports the add-on types `Durable` and `Consumable`
  only. It refuses to list the add-ons of an app that has a subscription, so
  `addons` names that app and lists those of your other apps. Use Partner Center
  for subscriptions and their prices.

### Checking subscription prices

This is for developing `rollout`. The API answers "API does not support
in-app-product type: Subscription" when asked for a list that holds one. A check
in the test suite finds out whether it also refuses to read or change a single
subscription, whose price can never be raised again once it is lowered:

```bash
MICROSOFT_PROBE_APP=9NBLGGH4R315 MICROSOFT_PROBE_SUBSCRIPTION=9NBLGGH4TNMP \
  go test -tags integration -run TestIntegrationMicrosoftSubscription -count=1 -v .
```

It signs in the way `rollout` does. It stops if the add-on has a submission in
progress. Otherwise it creates a draft with a lower base price, reads it back and
deletes it, and does the same with a lower price in one market. It never commits
a draft, so nothing is published. Then it checks that the published version is
unchanged, and prints a report without the account's IDs. Read the report before
you share it.

| Variable | Meaning |
| --- | --- |
| `MICROSOFT_PROBE_APP` | Store ID of the app |
| `MICROSOFT_PROBE_SUBSCRIPTION` | Store ID of its test subscription, which needs a published version |
| `MICROSOFT_PROBE_DURABLE` | a one-time add-on to compare it with, which is only read (optional) |
| `MICROSOFT_PROBE_TIER` | the lower tier to try, when no price table covers the subscription (optional) |
| `MICROSOFT_PROBE_MARKET` | the market that gets a price of its own (default: `US`) |

If it says that a draft could not be deleted, delete it on the add-on's page in
Partner Center. A draft changes nothing for customers.

A draft that is accepted does not prove that the price would be published. To find
that out, lower the price of a subscription that no customer has, submit it, and
compare `rollout microsoft pricing --addon` with Partner Center once it is live.
That cannot be undone.

## MSI and EXE apps

Apps that install with an MSI or EXE file use the
[Store submission API for MSI and EXE apps](https://learn.microsoft.com/en-us/windows/apps/publish/store-submission-api).
It takes the same sign-in, and two more IDs:

- **The seller ID** of the Partner Center account, a number under **Account
  settings → Legal info**. Save it once with `rollout config microsoft
  set-seller-id <id>`, or set `MICROSOFT_SELLER_ID`.
- **The product ID** of the app, for `--app`. It is a GUID, and part of the app's
  address in Partner Center. The Store ID does not work here.

As for packaged apps, the first submission has to be completed in Partner Center.

```bash
app=12345678-1234-1234-1234-123456789012
rollout microsoft exe listing set --app $app --locale en-us \
  --release-notes "Faster startup"                 # preview
rollout confirm <token>                             # saves the draft
rollout microsoft exe submission submit --app $app  # preview of the whole draft
rollout confirm <token>                             # first confirmation
rollout confirm <second token>                      # sends it to certification
rollout microsoft exe submission status --app $app --submission <id>
```

**Edits only change the draft.** It is the same draft that Partner Center shows,
so you can look at it there before you submit. Several edits can go into one
submission.

**Submitting takes the whole draft.** That includes whatever was changed in
Partner Center. The API cannot show the published version, so `rollout` cannot
tell you what is different from it. The preview lists everything in the draft
instead, with long texts shortened, and names the fields that `rollout` does not
know. If any of it changes before you confirm, nothing is submitted. Submitting
takes two confirmations, and a submission cannot be withdrawn through the API.

**A failed edit is put back.** The API saves one listing or one set of images at
a time. When a later step fails, `rollout` restores what it had already changed,
compares the draft with how it was, and says whether that worked. Microsoft does
not say whether a removed image can be put back, so check the draft when the
error tells you to. It does not say whether images keep their ID either. When
one comes back with a new ID, `rollout` compares its content. If it cannot read
the image, it names the one to check.

**Avoid editing in Partner Center at the same time.** The draft is shared and the
API cannot lock it. `rollout` reads it again before each step and stops when
somebody else changed the same part. A failed edit leaves alone what was changed
in the meantime and names it. The draft is also checked right before it is
submitted, but the API then takes whatever the draft holds at that moment.

**One submission at a time.** While one is in progress, or while the draft is
incomplete, the API takes no changes. `submission status` shows why. Only a
problem with an installer can be fixed with `exe packages`.

| Stage | Meaning |
| --- | --- |
| `draft` | nothing is in progress |
| `in_progress` | in certification or being published; the API does not say which |
| `retrying` | publication failed and Microsoft tries again |
| `published`, `failed` | ended |

Once a submission has ended, ask for it by ID with `--submission`.

A synced directory has the same form as for packaged apps, with these files:

| File | Limit |
| --- | --- |
| `description.txt`, `license_terms.txt` | 10,000 characters; neither can be empty |
| `short_description.txt` | 1,000 characters |
| `release_notes.txt` | 1,500 characters |
| `features.txt` | 20 lines of 200 characters |
| `keywords.txt` | 7 lines of 30 characters, and 21 different words in total |
| `developed_by.txt` | 255 characters |
| `copyright.txt`, `contact_info.txt` | 200 characters |
| `sort_title.txt` | none documented |

A new locale needs `description.txt`, `license_terms.txt`, a screenshot and a
square logo.

| Image type | Shape | Per locale |
| --- | --- | --- |
| `Screenshot` | not checked | 10, at least 1 |
| `StoreLogoSquare` (box art) | 1:1 | 1, required |
| `StoreLogo9x16` (poster) | 2:3 | 1 |

Microsoft publishes no pixel sizes for these apps. Partner Center decides. To
recognize an image that is already in the draft, `rollout` downloads the ones of
the same size and compares them. When that does not work, it uploads the file
again.

### Installers

You host the installers of an MSI or EXE app yourself. The draft holds their
addresses, and Partner Center downloads them.

```bash
rollout microsoft exe packages --app $app           # the installers and their IDs
rollout microsoft exe packages set --app $app --package <id> \
  --url https://www.contoso.com/downloads/1.2/setup.exe
rollout microsoft exe packages add --app $app \
  --url https://www.contoso.com/downloads/1.2/setup-arm64.msi \
  --architecture Arm64 --languages en-us,de-de --installer-parameters "/qn"
rollout microsoft exe packages delete --app $app --package <id>
```

Like every other edit, these only change the draft. `exe submission submit`
sends it to certification. Deleting an installer takes two confirmations.

[Microsoft requires](https://learn.microsoft.com/en-us/windows/apps/publish/publish-your-app/msi/app-package-requirements)
an installer that:

- has a versioned `https://` address that leads straight to the file. The file
  behind it must never change after you submit: a new version needs a new address.
- is a signed EXE or MSI file that installs without downloading anything else.
- installs silently. Pass the arguments for that with `--installer-parameters`,
  or `--silent` when it needs none.
- for an EXE, has a page that explains its error codes (`--error-codes-url`).

`rollout` downloads a new installer for the preview, checks that it is a complete
EXE or MSI file, and shows its size and SHA-256. It downloads it again when you confirm
and stops if the file is different. It does not check the signature or the
architecture. An MSI file is kept in the temporary directory while it is checked.
One over 256 MB is not stored, and the preview says that `rollout` did not check
whether it is complete. The part of an address after the `?` is sent but never
shown.

Partner Center downloads the installer after you confirm. That can take longer
than `rollout` waits, so look at `exe submission status` before you submit. If
Partner Center rejects the installer while `rollout` is waiting, the former
packages are put back. If it does so later, correct the address with
`exe packages set`. When another installer already had a problem, the change is
only put back if Partner Center names the installer you changed. Otherwise it
stays, and the result lists what Partner Center reports.

Adding or deleting an installer gives the others new IDs. The meanings of the
installer's return codes are shown and kept, but only Partner Center can change
them.

## What each kind of app supports

| | Packaged (MSIX) | MSI and EXE |
| --- | --- | --- |
| Reads show | the published version | the draft |
| Confirming a change | sends it to certification | saves the draft |
| Listing text | yes | yes |
| App name in the listing | one of the reserved names | Partner Center only |
| Screenshots and logos | yes, with captions | yes, without captions |
| Promotional images, trailers | yes | not in the API |
| Category | yes | yes, with a subcategory |
| Website, support contact, privacy policy | Partner Center only | yes |
| Certification notes, declarations | yes | yes |
| Hardware | preferences | required and recommended devices |
| Memory, DirectX and processor requirements | listing text (`minimum_hardware`) | shown before submitting; change them in Partner Center |
| Visibility | public, private or hidden | discoverable, or by link only |
| Markets | yes | yes, including future ones |
| Publication date | yes | not in the API |
| Removing a locale | Partner Center only | Partner Center only |
| Packages | yes, uploaded from your computer | yes, hosted by you |
| Gradual rollouts | yes | not offered by the Store |
| Package flights | yes | not offered by the Store |
| Prices | yes, as price tiers | shown by `exe details` |
| Add-ons | listed, with their prices | not in the API |

## What the API cannot change

For packaged apps:

- **Website, support contact and privacy policy** of a packaged app. The API
  accepts them and ignores them, so `rollout` refuses them. Use Partner Center →
  Properties.
- **The first submission** of an app, including the age ratings questionnaire,
  and **reserving a new name**. A title has to be one that is already reserved.
- **Anything about an app priced with Partner Center's current pricing.** The
  API reports such a price as `Base`, [refuses it in an
  update](https://github.com/microsoft/msstore-cli/issues/195), and makes the app
  free when it is left out. `rollout` refuses to change these apps at all. Free
  apps and apps with an older price tier work.
- **Deleting a listing locale** and the older per-platform listing overrides.
  Both are kept as they are.
- **Copying packages from a package flight** into the app. Upload the same file
  instead.
- **The groups behind a package flight**, and the name, groups and rank of one
  that exists.
- **Apps with mandatory updates or Store-managed consumables.** The API refuses
  them with a 409.
- **A submission after someone edits it in Partner Center.** The API no longer
  accepts changes to it.

## Troubleshooting

- **The client secret is wrong.** A common cause is copying the key's ID instead
  of its value. The value is shown only once, so add a new key if it was not
  copied when the key was created.
- **The client secret has expired.** Add a new key and run
  `rollout login microsoft` again.
- **401 from Partner Center, although the Entra sign-in worked.** The
  application exists in the tenant but was not added to the Partner Center
  account, or the tenant is not the one associated with it.
- **403 from Partner Center.** Give the application the Manager role.
- **A submission is already in progress.** Wait for it, or delete it in Partner
  Center if it is an abandoned draft or a rejected one.
- **The submission was not saved as sent.** Partner Center accepted the update
  but stored something else in the field the message names. Nothing was
  published.
- **409 from Partner Center.** The API does not support apps that use mandatory
  app updates or Store-managed consumable add-ons.
- **401 or 403 for an MSI or EXE app only.** Check the seller ID. It has to be
  the number of the account the Entra application was added to.
- **The draft is incomplete.** Something is missing that the API wants before it
  accepts any change. Fix it in Partner Center, then run the command again.
- **The draft could not be put back completely.** A change to an MSI or EXE app
  failed halfway. Nothing was submitted. The message names what is still
  different; correct it in Partner Center before you submit.
- **The saved client secret belongs to another application.** The config or
  environment names a different client ID than the one that signed in. Sign in
  again, or set `MICROSOFT_CLIENT_SECRET`.

Error messages include Partner Center's correlation ID when there is one.
Microsoft support asks for it.
