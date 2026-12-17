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
   **Manager** role.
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
| `MICROSOFT_API_BASE_URL` | endpoint override (tests), `https://` unless it is local |
| `ROLLOUT_TOKEN_STORE` | where the saved key lives |

The IDs can also be written by hand:

```toml
[microsoft]
tenant_id = "00000000-0000-0000-0000-000000000000"
client_id = "00000000-0000-0000-0000-000000000000"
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
| `rollout microsoft submission status` | `microsoft_submission_status` | whether a submission is in certification, rejected or live, and why |

These use the
[submission API for packaged (MSIX) apps](https://learn.microsoft.com/en-us/windows/uwp/monetize/manage-app-submissions).
MSI and EXE apps have a separate API, which `rollout` does not support yet. It
cannot list apps either, so do not read a missing one as proof that it does not
exist. Packages, prices, package flights and gradual rollouts are not supported
yet.

Every command takes `--app` with the Store ID that `rollout microsoft apps`
shows. There is no default app.

## Changing an app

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

`blocked_operations` in `[play.safety]` (or `PLAY_BLOCKED_OPS`) matches tool names
without their platform, so blocking `update_listing` blocks it for both stores.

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

## What the API cannot change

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
- **The saved client secret belongs to another application.** The config or
  environment names a different client ID than the one that signed in. Sign in
  again, or set `MICROSOFT_CLIENT_SECRET`.

Error messages include Partner Center's correlation ID when there is one.
Microsoft support asks for it.
