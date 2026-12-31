# Google Play

Everything `rollout` does with Google Play, and what you need to set up first.

- [Prerequisites](#prerequisites)
- [Guided setup](#guided-setup)
- [Manual setup (CI)](#manual-setup-ci)
- [Pick a default app](#pick-a-default-app)
- [Everyday commands](#everyday-commands)
- [Store listing](#store-listing)
  - [What has to be done in Play Console](#what-has-to-be-done-in-play-console)
- [Tool coverage](#tool-coverage)
- [CSV report exports](#csv-report-exports)
- [Release semantics](#release-semantics)
- [Monetization semantics](#monetization-semantics)
  - [Creating a one-time product](#creating-a-one-time-product)
  - [One-time product metadata](#one-time-product-metadata)
  - [Creating and updating purchase options](#creating-and-updating-purchase-options)
  - [Purchase option regions](#purchase-option-regions)
  - [Creating and editing one-time product offers](#creating-and-editing-one-time-product-offers)
  - [Subscription metadata](#subscription-metadata)
  - [Creating and updating base plans](#creating-and-updating-base-plans)
  - [Base plan regions](#base-plan-regions)
  - [Migrating legacy renewal prices](#migrating-legacy-renewal-prices)
- [Guard rails](#guard-rails)
- [Troubleshooting](#troubleshooting)
- [Running the integration suite](#running-the-integration-suite)

## Prerequisites

You need a Google Play Console account with an app that already exists. See
[What has to be done in Play Console](#what-has-to-be-done-in-play-console) for
app creation. The app must have at least one uploaded artifact before the API
can see it.

Then, in a Google Cloud project:

1. Enable the **Google Play Android Developer API**
   ([console](https://console.cloud.google.com/apis/library/androidpublisher.googleapis.com)).
2. Enable the **Google Play Developer Reporting API**
   ([console](https://console.cloud.google.com/apis/library/playdeveloperreporting.googleapis.com))
   if you want vitals, crash clusters, or the app list.
3. Create either a **service account** (headless, what CI should use) or a
   **Desktop-app OAuth client** (for signing in as yourself).

Finally, grant access in Play Console → **Users & permissions**. This is the
step people miss: a credential that authenticates perfectly still cannot see
your app until it is invited there.

| To use | Grant |
| --- | --- |
| Reads, releases, store listing writes | *Release to production, exclude devices, and use Play App Signing* on the app |
| `play_vitals`, `play_error_issues`, `play_anomalies`, `play_apps` | *View app information (read-only)* — **Release Manager alone does not grant this** |
| Reviews | *Reply to reviews* |
| `play_reports_list`, `play_report`, `play_installs`, `play_ratings` | *View app information (read-only)*, plus *View financial data* for sales, earnings, and subscriptions — the export bucket inherits Console permissions |

## Guided setup

```bash
rollout login play
```

Walks you through enabling the APIs, choosing a credential, and granting access,
then finishes with a live check against your app. Use
`rollout login play --service-account key.json` to skip the wizard and just
record a key you already have.

The OAuth path runs Google's loopback authorization-code flow with PKCE: your
browser opens, the code is captured on `127.0.0.1`, and the refresh token is
saved to the token store (`rollout config show` prints where). It never lands in
`config.toml`.

## Manual setup (CI)

Everything can come from the environment; no config file is needed.

| Variable | Meaning |
| --- | --- |
| `PLAY_SERVICE_ACCOUNT_FILE` | path to a service-account JSON key |
| `PLAY_SERVICE_ACCOUNT_JSON` | the key inline, for secret stores that hand out values rather than files |
| `PLAY_PACKAGE_NAME` | default app, so `--package` can be omitted |
| `PLAY_CLIENT_ID` / `PLAY_CLIENT_SECRET` | OAuth client, for the user sign-in flow |
| `PLAY_DEVELOPER_ID` | Play Console developer account ID (users and permissions tools) |
| `PLAY_REPORTS_BUCKET` | `pubsite_prod_rev_…` GCS bucket for CSV report exports |
| `PLAY_API_BASE_URL` / `PLAY_REPORTING_BASE_URL` / `PLAY_STORAGE_BASE_URL` | endpoint overrides (tests) |
| `ROLLOUT_TOKEN_STORE` | where the refresh-token store lives |

`GOOGLE_APPLICATION_CREDENTIALS` is accepted as a fallback, so a machine already
set up for another Google tool works — but `PLAY_SERVICE_ACCOUNT_FILE` wins.

Check it with:

```bash
rollout doctor play            # probes every API surface for real
rollout doctor play --offline  # credentials only, no network
```

`rollout` talks to as many as three services, each with its own permission, so
doctor probes each one separately and reports it on its own line:

| Probe | What it calls | What a failure means |
| --- | --- | --- |
| `publish probe` | opens and deletes a real edit on the default app | the setup is broken — this is what every write needs |
| `reporting probe` | `apps:search` on the Reporting API | vitals, errors and app listing are unavailable; publishing is unaffected |
| `reports probe` | lists one object in the reports bucket, only when `reports_bucket` is set | the CSV exports cannot be read |

Only the publish probe decides the verdict. A Release Manager credential is
refused by the Reporting API and still publishes perfectly, so that gap is
reported as a missing capability rather than a broken setup — while a reports
bucket that cannot be read *is* a failure, because setting one says you want it.

With no default app there is nothing to open an edit on, so the publish probe is
skipped and the reporting probe stands in: it can prove the credential is real
(and list the apps it can see), but not that it may publish to any given app.
Doctor says so rather than claiming a clean bill of health, and still exits 0.

## Pick a default app

```bash
rollout config play set-package com.example.app
```

Every tool then takes `--package` optionally. `rollout play apps` lists what
your credential can reach, with the default first.

## Set the developer account id (users and permissions only)

```bash
rollout config play set-developer-id 1234567890
```

The users and permissions tools act on the developer *account*, not on an app,
so they need its numeric id — the one in the Play Console URL,
`play.google.com/console/developers/1234567890/…`. Nothing else needs it, which
is why it is asked for on demand rather than at setup; `--developer-id` and
`PLAY_DEVELOPER_ID` override the stored value.

The credential also needs the account-level *Manage users and permissions*
right. A service account that publishes perfectly is refused here, and the 403
says only that permission is missing.

## Everyday commands

```bash
# What is live where?
rollout play releases --format table

# Ship a build to internal as a draft
rollout play upload --file app/build/outputs/bundle/release/app.aab
rollout confirm <token>

# Promote it to beta, fully rolled out
rollout play promote --from internal --to beta
rollout confirm <token>

# Start a 10% production rollout
rollout play promote --from beta --to production --status inProgress --rollout 0.1
rollout confirm <token>

# Watch it, then grow it
rollout play vitals summary --days 3
rollout play release update --track production --rollout 0.5
rollout confirm <token>

# Something is wrong — stop it (two confirmations)
rollout play release halt --track production
rollout confirm <token>
rollout confirm <second-token>
```

```bash
# What is on sale?
rollout play products --format table
rollout play subscriptions --format table

# Inspect one product's buy and rent options before changing prices
rollout play product get --id premium --format json

# Deactivate one purchase option after checking its offers
rollout play product purchase-option set-state --id premium --purchase-option weekend --state inactive
rollout confirm <first-token>
rollout confirm <second-token>

# Permanently delete a draft purchase option with no offers
rollout play product purchase-option delete --id premium --purchase-option seasonal
rollout confirm <first-token>
rollout confirm <second-token>

# List offers for the buy option and inspect one by ID
rollout play product offers --id premium --purchase-option buy --format table
rollout play product offer get --id premium --purchase-option buy --offer sale

# Create a draft discount on an existing buy option
rollout play product offer create --id premium --purchase-option buy --offer sale --from-file sale.json
rollout confirm <token>

# Change only the US discount on that offer
rollout play product offer update --id premium --purchase-option buy --offer sale --from-file discount.json
rollout confirm <token>

# Activate an eligible offer without changing its purchase option
rollout play product offer set-state --id premium --purchase-option buy --offer sale --state active
rollout confirm <token>

# Cancel an active pre-order and all its pending orders before release
rollout play product offer cancel --id premium --purchase-option buy --offer preorder
rollout confirm <first-token>
rollout confirm <second-token>

# Quote local prices without changing the catalogue
rollout play convert-region-prices --price USD:4.99 --format table

# Permanently delete one draft offer from the buy option
rollout play product offer delete --id premium --purchase-option buy --offer winter
rollout confirm <first-token>
rollout confirm <second-token>

# Create a one-time product with initial purchase options
rollout play product create --id premium --from-file product.json
rollout confirm <token>

# Update a one-time product's listings and tags
rollout play product update --id premium --from-file changes.json
rollout confirm <token>

# Change the buy price in India and the US, leaving rentals alone
rollout play product set-prices --id premium --purchase-option buy \
  --price IN:INR:199 --price US:USD:4.99
rollout confirm <token>

# Create a buy option with initial regional terms
rollout play product purchase-option create --id premium --purchase-option permanent \
  --from-file option.json
rollout confirm <token>

# Edit a separate existing rental option
rollout play product purchase-option update --id premium --purchase-option weekend \
  --from-file rental.json
rollout confirm <token>

# Change availability, pricing and future markets for one purchase option
rollout play product purchase-option set-regions --id premium --purchase-option permanent \
  --from-file regions.json
rollout confirm <token>

# Permanently delete a one-time product and all its purchase options
rollout play product delete --id premium
rollout confirm <first-token>
rollout confirm <second-token>

# Create a subscription with an initial draft plan
rollout play subscription create --id pro --from-file subscription.json
rollout confirm <token>

# Update an existing subscription's listings and settings
rollout play subscription update --id pro --from-file changes.json
rollout confirm <token>

# Change the monthly price in India and Germany
rollout play subscription base-plan set-prices --id premium --base-plan monthly \
  --price IN:INR:199 --price DE:EUR:4.99
rollout confirm <token>

# Add a quarterly base plan to an existing subscription
rollout play subscription base-plan create --id premium --base-plan quarterly \
  --from-file plan.json
rollout confirm <token>

# Edit an existing monthly plan
rollout play subscription base-plan update --id premium --base-plan monthly \
  --from-file changes.json
rollout confirm <token>

# Change new signups and future-market defaults for one plan
rollout play subscription base-plan set-regions --id premium --base-plan monthly \
  --from-file regions.json
rollout confirm <token>

# Separately migrate selected legacy subscribers to current renewal prices
rollout play subscription base-plan migrate-prices --id premium --base-plan monthly \
  --from-file migrations.json
rollout confirm <first-token>
rollout confirm <second-token>

# Create a draft trial on a monthly auto-renewing plan
rollout play subscription offer create --id premium --base-plan monthly --offer trial --from-file trial.json
rollout confirm <token>

# Replace the trial's tags without changing its prices
rollout play subscription offer update --id premium --base-plan monthly --offer trial --from-file tags.json
rollout confirm <token>

# Permanently delete one draft subscription offer
rollout play subscription offer delete --id premium --base-plan monthly --offer trial
rollout confirm <first-token>
rollout confirm <second-token>

# Permanently delete a draft base plan with no offers
rollout play subscription base-plan delete --id premium --base-plan monthly
rollout confirm <first-token>
rollout confirm <second-token>

# Retire a price point: stops new subscribers, keeps existing ones
rollout play subscription base-plan set-state --id premium --base-plan monthly --state inactive
rollout confirm <token>
rollout confirm <second-token>

# Separate example for a subscription that has never had a published base plan
rollout play subscription delete --id premium
rollout confirm <first-token>
rollout confirm <second-token>
```

## Store listing

Use `rollout play listing set --locale en-US --from-file listing.json` to update
text for one locale. The JSON object accepts `title`, `short_description`,
`full_description`, and `video` (a YouTube URL). Each value is a string. An empty
string clears that field. An omitted key leaves the field unchanged unless you
supply its flag.

Use `rollout play listing sync` to update text and optionally images across
locales from a fastlane-style directory. Point `--dir` at the directory that
contains the locale folders.

```text
metadata/android/
└── en-US/
    ├── title.txt
    ├── short_description.txt
    ├── full_description.txt
    ├── video.txt
    └── images/
        ├── icon.png
        ├── featureGraphic.png
        ├── tvBanner.png
        ├── phoneScreenshots/
        │   ├── 01.png
        │   └── 02.jpg
        ├── sevenInchScreenshots/
        ├── tenInchScreenshots/
        ├── tvScreenshots/
        └── wearScreenshots/
```

Each text file is optional. Missing files leave their fields unchanged, and
locales with only `changelogs` are skipped. The reader accepts PNG and JPEG
files (`.png`, `.jpg`, `.jpeg`). Each image type can be a file named after the
type or a directory of images read in filename order. Use one form per type.

For example, put the English full description in
`metadata/android/en-US/full_description.txt` and the phone screenshots in the
directory shown above. With a [default app configured](#pick-a-default-app), run
the first command to preview the changes. After reviewing them, replace `TOKEN`
with the returned confirmation token and run the second command.

```bash
rollout play listing sync --dir metadata/android --locales en-US --images
rollout play listing sync --confirm TOKEN
```

Sync applies text changes by default. Pass `--images` to also sync images.
With `--images`, `--delete-missing` removes store images with no matching local
file in the locales being synced, including images of types absent locally.

To upload individual images, use `rollout play images upload --locale en-US
--type phoneScreenshots --file 01.png`. Repeat `--file` for multiple images of
the same type. Review the preview and apply it with `rollout confirm TOKEN`.

To finish setup after syncing listing text and images, see
[What has to be done in Play Console](#what-has-to-be-done-in-play-console).

### What has to be done in Play Console

Use Play Console for the tasks below when setting up an app for distribution
on Google Play. The
[Android Publisher API v3 reference](https://developers.google.com/android-publisher/api-ref/rest)
has no endpoints for these tasks.

| Console-only task | Where to go in Play Console |
| --- | --- |
| Create an app | **All apps → Create app**. [App creation guide](https://support.google.com/googleplay/android-developer/answer/9859152) |
| Choose a category | **Grow users → Store presence → Store settings → App category**. [Category and tags guide](https://support.google.com/googleplay/android-developer/answer/9859673) |
| Add tags | **Grow users → Store presence → Store settings → App category → Manage tags**. [Category and tags guide](https://support.google.com/googleplay/android-developer/answer/9859673) |
| Complete the content rating questionnaire | **Monitor and improve → Policy and programs → App content → Content ratings**. [Content rating guide](https://support.google.com/googleplay/android-developer/answer/9859655) |
| Set the privacy policy URL | **Monitor and improve → Policy and programs → App content → Privacy policy**. [App content guide](https://support.google.com/googleplay/android-developer/answer/9859455) |
| Read the current Data safety declaration | **Monitor and improve → Policy and programs → App content → Data safety**. Open the form to review or export its responses. [Data safety guide](https://support.google.com/googleplay/android-developer/answer/10787469) |
| Declare the target audience | **Monitor and improve → Policy and programs → App content → Target audience and content**. [App content guide](https://support.google.com/googleplay/android-developer/answer/9859455) |
| Set the app itself to free or paid | **Monetize with Play → Products → App pricing**. [App pricing guide](https://support.google.com/googleplay/android-developer/answer/6334373) |

## Tool coverage

Reads:

| Tool | What it does |
| --- | --- |
| `play_apps` | Apps these credentials can reach; the default is marked and listed first |
| `play_tracks` | Tracks with their releases: status, version codes, rollout percentage, note locales |
| `play_releases` | Every release across tracks, flattened — "what is live where" |
| `play_artifacts` | Uploaded bundles and APKs, newest first, with SHA-256 |
| `play_listing` | Store listing text per locale |
| `play_images` | Store listing images for a locale, with SHA-256 |
| `play_details` | Default language and developer contact details |
| `play_testers` | Google Groups testing a track |
| `play_countries` | Where a track is available |
| `play_device_tiers` | Device tier configurations |
| `play_users` | Developer account users, their access state and per-app grants |
| `play_edit_status` | Cheap "can I publish to this app?" probe |

Release management (all preview first):

| Tool | What it does |
| --- | --- |
| `play_upload_artifact` | Upload an `.aab`/`.apk` and add it to a track |
| `play_create_release` | Create a release from uploaded version codes |
| `play_update_release` | Change a release — the staged-rollout dial |
| `play_halt_release` | Stop a rollout (two confirmations) |
| `play_resume_release` | Restart a halted rollout |
| `play_complete_release` | Roll out to every user (two confirmations on production) |
| `play_promote_release` | Move a release between tracks, carrying its notes across |
| `play_set_testers` | Replace a track's tester Google Groups |
| `play_set_countries` | Set the countries a release ships to |
| `play_upload_deobfuscation` | Attach a mapping file or native symbols to a build |

Store listing (all preview first):

| Tool | What it does |
| --- | --- |
| `play_update_listing` | Set title, descriptions, and promo video for a locale |
| `play_delete_listing` | Delete a locale's listing, or all of them (two confirmations) |
| `play_upload_images` | Upload screenshots and graphics |
| `play_delete_images` | Delete images by id, or a whole type (two confirmations) |
| `play_update_details` | Set default language and contact details |
| `play_sync_listing` | Reconcile a metadata directory with the store, in one edit |

Monetization:

| Tool | What it does |
| --- | --- |
| `play_products` | In-app products: legacy managed products and one-time products, merged |
| `play_convert_region_prices` | Quote local prices, tax amounts and other-region defaults from one source price |
| `play_get_product` | Inspect a one-time product by ID, including all purchase options and regional prices |
| `play_create_product` | Create a one-time product with localized listings, draft purchase options and initial regional prices |
| `play_update_one_time_product` | Update localized listings, offer tags, tax and compliance settings and payment restrictions on a one-time product |
| `play_delete_product` | Permanently delete a one-time product and all its purchase options (two confirmations, no offers allowed) |
| `play_product_offers` | List offers for one buy or rent option on a one-time product |
| `play_get_product_offer` | Inspect one offer by product, purchase option and offer ID |
| `play_create_product_offer` | [Create a draft discount, pre-order or game reward](#creating-and-editing-one-time-product-offers) |
| `play_update_product_offer` | [Edit a one-time product offer](#creating-and-editing-one-time-product-offers) without changing its state |
| `play_set_product_offer_state` | Activate or deactivate one eligible offer on a one-time product |
| `play_cancel_product_offer` | Cancel an active pre-order before release and all associated pending orders (two confirmations) |
| `play_delete_product_offer` | Permanently delete one draft offer from a buy or rent option (two confirmations) |
| `play_subscriptions` | Subscriptions with their base plans and offers inlined |
| `play_subscription` | One subscription in detail |
| `play_create_subscription` | Create one subscription with optional draft base plans |
| `play_update_subscription` | Update localized listings, tax and compliance settings and payment restrictions on one subscription |
| `play_delete_subscription` | Delete a subscription that has never had a published base plan (two confirmations, no offers allowed) |
| `play_update_product` | Create or update a managed product (previews per-region price deltas) |
| `play_set_product_prices` | Preview and change regional prices for one buy or rent option on a one-time product |
| `play_create_purchase_option` | Add a buy or rent option with initial regional terms to an existing one-time product |
| `play_update_purchase_option` | Edit one option's buy or rental terms, tags or withdrawal rights |
| `play_set_purchase_option_regions` | Set availability, local prices and future-market defaults for one buy or rent option |
| `play_set_purchase_option_state` | Activate or deactivate one buy or rent option (two confirmations to deactivate) |
| `play_delete_purchase_option` | Delete one draft purchase option (two confirmations, explicit cascade required for draft offers) |
| `play_set_base_plan_prices` | Preview and change local prices in selected regions of one base plan |
| `play_create_base_plan` | Add a draft auto-renewing, prepaid or installment plan with initial regional terms |
| `play_update_base_plan` | Edit one base plan's settings, transition target or tags while preserving its state |
| `play_set_base_plan_regions` | Set new subscriber availability, local prices and future-market defaults for one base plan |
| `play_migrate_base_plan_prices` | Move legacy subscriber cohorts to current base plan prices in selected regions (two confirmations) |
| `play_set_base_plan_state` | Activate or deactivate a base plan (two confirmations to deactivate) |
| `play_delete_base_plan` | Permanently delete one draft base plan with no offers (two confirmations) |
| `play_create_subscription_offer` | [Create a draft offer](#creating-and-editing-subscription-offers) on an auto-renewing plan |
| `play_update_subscription_offer` | [Edit one offer](#creating-and-editing-subscription-offers) without changing its state |
| `play_set_offer_state` | Activate or deactivate a subscription offer |
| `play_delete_subscription_offer` | Permanently delete one draft subscription offer (two confirmations) |

App-level utilities (all preview first):

| Tool | What it does |
| --- | --- |
| `play_internal_share` | Upload a build to internal app sharing and get its install link |
| `play_create_device_tier_config` | Create a device tier configuration from a JSON file |
| `play_update_data_safety` | Replace the Data safety declaration from a Console CSV |

Users and permissions (all preview first):

| Tool | What it does |
| --- | --- |
| `play_invite_user` | Invite someone to the developer account, optionally with app grants |
| `play_set_grant` | Set what one user may do with one app |
| `play_revoke_grant` | Take a user's access to one app away (two confirmations) |
| `play_remove_user` | Remove a user from the account entirely (two confirmations) |

Reviews:

| Tool | What it does |
| --- | --- |
| `play_reviews` | List reviews with their existing replies |
| `play_review` | Read one review |
| `play_reply_review` | Reply publicly (previews the review first) |

Reporting:

| Tool | What it does |
| --- | --- |
| `play_vitals` | Query a vitals metric set over a date range |
| `play_vitals_summary` | Crash and ANR rates against Play's thresholds, with an `ok` flag |
| `play_error_issues` | Crash and ANR clusters, most-users-affected first |
| `play_error_reports` | Individual reports behind an issue — the stack traces |
| `play_anomalies` | Metric anomalies Play itself flagged |

CSV report exports (from the Cloud Storage bucket, not an API):

| Tool | What it does |
| --- | --- |
| `play_reports_list` | What the export bucket holds: kind, month, dimension, size |
| `play_report` | Download and parse one exported CSV — installs, ratings, crashes, store performance, subscriptions, reviews, sales, earnings |
| `play_installs` | Daily installs and active devices over a trailing window |
| `play_ratings` | Daily average rating over a trailing window |

See [`name-map.md`](name-map.md) for the CLI command each one corresponds to,
[`reporting.md`](reporting.md) for the vitals metric sets in detail, and
[`reports.md`](reports.md) for the CSV exports.

## CSV report exports

Installs, ratings, crash statistics, store performance, subscriptions, the full
review history, and the financial reports have no Play API at all — Play writes
them as monthly CSVs to a Cloud Storage bucket. Point `rollout` at it once:

```bash
rollout config play set-reports-bucket pubsite_prod_rev_1234567890

rollout play reports list --kind installs --format table
rollout play reports installs --days 30 --format table
rollout play reports get --kind sales --month 2026-07 --out sales.csv
```

The bucket inherits Console permissions (*View app information* for statistics,
*View financial data* for the financial reports), and setting it adds the
read-only Cloud Storage scope — so a sign-in that predates the setting has to be
repeated. Full details, including every report kind and its dimensions, are in
[`reports.md`](reports.md).

## Release semantics

A release moves through four statuses:

| Status | Meaning |
| --- | --- |
| `draft` | On the track, reaching nobody. Where uploads land by default. |
| `inProgress` | A staged rollout, reaching `userFraction` of users. |
| `completed` | Reaching every user. Carries no fraction. |
| `halted` | A stopped rollout. Users who already have it keep it. |

Two rules the API enforces and this tool checks first, because its own errors
name neither the field nor the value:

- `inProgress` requires a fraction strictly between 0 and 1.
- `completed` and `draft` must not carry one. **"Roll out to 100%" is
  `completed`, not `inProgress` at 1.0** — `--rollout 1` is translated for you.

A track can hold several releases at once: a `completed` one still serving most
users, an `inProgress` one rolling out, a `draft` waiting. Every write here
reads the track first and changes exactly one release, so a rollout you did not
mention is never dropped.

Changes are staged in an **edit**, a server-side transaction. `rollout` opens
one per call, and a write validates before it commits and deletes the edit on
any failure — so a rejected write leaves nothing half-staged. Edit IDs are never
persisted: they expire, and opening a new edit invalidates the last.

## Monetization semantics

Play splits what you sell across three resources, and which one a thing lives in
decides what can write to it.

| Resource | Holds | Written by |
| --- | --- | --- |
| `inappproducts` | Managed products (the original catalogue) | `play_update_product` |
| `monetization.oneTimeProducts` | One-time products with purchase options and offers | `play_create_product`, `play_update_one_time_product`, `play_delete_product`, `play_set_product_prices`, `play_create_purchase_option`, `play_update_purchase_option`, `play_set_purchase_option_regions`, `play_set_purchase_option_state`, `play_delete_purchase_option`, `play_create_product_offer`, `play_update_product_offer`, `play_set_product_offer_state`, `play_cancel_product_offer`, `play_delete_product_offer` |
| `monetization.subscriptions` | Subscriptions, their base plans, and offers | `play_create_subscription`, `play_update_subscription`, `play_delete_subscription`, `play_set_base_plan_prices`, `play_create_base_plan`, `play_update_base_plan`, `play_set_base_plan_regions`, `play_migrate_base_plan_prices`, `play_set_base_plan_state`, `play_delete_base_plan`, `play_create_subscription_offer`, `play_update_subscription_offer`, `play_set_offer_state`, `play_delete_subscription_offer` |

`play_products` reads the first two and tags every row with its source.
Subscriptions are deliberately absent from it: Google's guidance is that
`inappproducts` must no longer be used to read them, and a flat product row
cannot represent base plans and offers. `play_subscriptions` returns those.

**Price quotes.** Run `rollout play convert-region-prices --price USD:4.99`
or call `play_convert_region_prices` with `{"price":"USD:4.99"}`. Use one
uppercase currency code and a positive decimal with up to nine fractional
digits. Override the configured app with `--package` or `package_name`.
Enter the amount **before tax**. [Play's conversion API](https://developers.google.com/android-publisher/api-ref/rest/v3/monetization/convertRegionPrices)
uses the default product tax category for this request. A product with a
different category may have different local prices and taxes. The quote
leaves the catalogue unchanged and creates no confirmation token.

JSON includes the `source` price, `regions_version` and prices sorted by region
code. Each local price includes tax. The `tax_amount` field shows how much
when Play provides it. The `other_regions.usd` and `other_regions.eur`
defaults exclude tax. Missing values appear as `null` in JSON or
`unavailable` in table and CSV output.

**Price changes.** Pass one `--price REGION:CURRENCY:AMOUNT` per region.
Use the region's existing currency and a positive decimal amount with up to
nine fractional digits. The CLI and MCP use the configured app unless you
supply `--package` or `package_name`. A duplicate or unknown region, missing
local price or currency mismatch blocks the whole request. If all prices
already match, there's nothing to confirm.

**One-time products.** Find the product ID with `rollout play products` or
`play_products`. To inspect a known ID directly, run
`rollout play product get --id premium` or call `play_get_product` with
`{"product_id":"premium"}`. Both read only the modern catalogue and use the
configured app unless you supply `--package` or `package_name`.

Table and CSV show one row per purchase option and still show the product
when it has no options. JSON and MCP include localized listings, tags,
restrictions, tax and compliance settings and the regions version. Each
option shows its kind, state, settings, exact regional prices, availability
and defaults for new regions when present. CLI JSON also includes the raw
Play response. MCP omits that duplicate by default to keep large catalogues
readable. Request it with `{"product_id":"premium","include_raw":true}`.

To change prices, pass the exact
`purchase_option_id` as `--purchase-option` even if there's only one option.
In the [CLI example](#everyday-commands), `buy` is the option's ID. Use
the same ID in `play_set_product_prices`.

```json
{"product_id":"premium","purchase_option_id":"buy","prices":["IN:INR:199","US:USD:4.99"]}
```

Check the package, product, option ID and kind in the preview. It also shows
the product's regions version and the old and new prices for changed regions
only. Without a regions version from Play, Rollout cannot preview. Confirm with
`rollout confirm <token>` or call `play_set_product_prices` again with
`{"confirm":"<token>"}`. Rollout rereads the product and requires a fresh
preview if the option disappears, its kind or the regions version changes,
or any requested price or currency changes, even one that matched at preview.

Only the selected prices change. Other options, availability and defaults
for future regions stay intact. To add markets or change availability,
use [purchase option regions](#purchase-option-regions).
Product deletion and changes to purchase
options, prices and offers share a lock per app and product across processes
using one state directory, even for different options. Avoid
concurrent edits from Play Console, external tools or a different state
directory. They can race the final read and write.

**Deleting a one-time product.** `rollout play product delete --id premium`
or `play_delete_product` with `{"product_id":"premium"}` previews permanent
removal of the modern product, its listings, settings and **all purchase
options**. Legacy managed products are excluded. Check the configured app
or override it with `--package` or `package_name`. [Play's catalogue rules](https://support.google.com/googleplay/android-developer/answer/16431770?hl=en)
prevent reuse of the deleted product ID. Play also blocks deletion while
the product is part of an ongoing campaign or experiment.

Rollout checks every purchase option and every page of its offers. An
incomplete inventory or **any offer**, even a draft, blocks deletion.
The error groups offer IDs and states by purchase option. Inspect terms
and regional coverage with `product offer get` or `play_get_product_offer`.
Handle any
eligible offers separately, then preview again. Product deletion has no
force or cascade option and never cancels pre-orders. Blocking
`delete_purchase_option` also prevents deleting a product with options.

Review the package, product, listings, settings, option IDs, states, prices
and regional coverage. Confirm twice with distinct tokens as shown in the
[CLI example](#everyday-commands). Over MCP, call the same tool with
`{"confirm":"<first-token>"}`, review the warning, then call it with
`{"confirm":"<second-token>"}`. Only the second confirmation can submit
the deletion. Rollout rechecks the full inventory under the product lock
and requires a new preview if it changed. Pause external edits during this
check and the single delete request to Play. Changes can take time to appear.

**Changing a purchase option's state.** Use the [CLI example](#everyday-commands)
or call `play_set_purchase_option_state` with
`{"product_id":"premium","purchase_option_id":"weekend","state":"inactive"}`.
Override the configured app with `--package` or `package_name`.

- `active` activates a `DRAFT`, `INACTIVE` or `INACTIVE_PUBLISHED` option.
  Confirm once. Regional availability and offer schedules still apply.
  If you plan to offer pre-orders, configure one before first activating a
  draft buy option. [Play prevents adding a pre-order later](https://support.google.com/googleplay/android-developer/answer/16430488?hl=en)
  if you activate without one. Even after deactivation, you would need a
  new one-time product and purchase option.
- `inactive` stops new purchases through an `ACTIVE` option and its offers.
  Confirm twice. An active pre-order blocks deactivation. Rollout never
  cancels it automatically.

On a buy option, `legacyCompatible` means older Play Billing Library clients
can use that option. For an automatically migrated option in
[`INACTIVE_PUBLISHED`](https://developers.google.com/android-publisher/api-ref/rest/v3/monetization.onetimeproducts#State),
the library still exposes the offer for compatibility, but users cannot buy
it. You cannot request that state.

Review the app, product, option ID, buy or rent kind, state change and every
affected offer. Rollout requires a complete offer list. Confirm with
`rollout confirm <token>` or call the same MCP tool with `{"confirm":"<token>"}`.
For deactivation, review the warning and repeat with the new token.
At final confirmation Rollout rechecks the option and its offers under
the product lock. If the state, kind or affected offers changed, preview
again. Rollout submits one action directly to Play. Changes can take time
to reach customers.

**Deleting a purchase option.** Rollout can permanently remove one `DRAFT`
option only if another option remains on the product. It never deletes
the product or cancels pending orders. Use the [CLI example](#everyday-commands)
or call `play_delete_purchase_option` with
`{"product_id":"premium","purchase_option_id":"seasonal"}`.
Override the configured app with `--package` or `package_name`.

Rollout checks every page of dependent offers. An incomplete list or any
offer outside `DRAFT` blocks deletion. If there are offers, add `--cascade`
or `"cascade":true` only if you intend to delete **all** of them. Blocking
`delete_product_offer` also blocks a cascade that would delete offers. Review
the package, product, option, state, prices and each offer's ID, state
and terms. Confirm twice with distinct tokens. Over MCP, call the same
tool with `{"confirm":"<first-token>"}`, review the warning, then call it
with `{"confirm":"<second-token>"}`.

At final confirmation Rollout rechecks the option and its offers under the
product lock. Changes to the target or its dependencies require a fresh
preview. Rollout sends one `purchaseOptions:batchDelete` request directly
to Play. The deletion can take time to appear.

**Pause external edits during deletion.** When no offers exist, Rollout
sends `force=false` even with `--cascade`. A cascade with offers sends
`force=true`. An offer added in Play Console or by another writer outside
the lock between the final check and deletion can then be deleted without
appearing in the preview.

**One-time product offers.** Each buy or rent option has its own offers.
Find the exact option ID with `product get`, then use
[`product offers`](#everyday-commands) or call `play_product_offers` with
`{"product_id":"premium","purchase_option_id":"buy"}`. To inspect one offer,
use `product offer get` or call `play_get_product_offer` with
`{"product_id":"premium","purchase_option_id":"buy","offer_id":"sale"}`.
Both reads use the configured app unless you pass `--package` or `package_name`.

The CLI walks all pages up to its safety limit. Table and CSV summarize
each offer. CLI JSON includes the raw object and details such as dates,
redemption limits, regional terms, tags and version.

`play_product_offers` returns up to 50 summaries per page with IDs, kind,
state and region count. Use `play_get_product_offer` for one offer's full
terms. To page through detailed offers one at a time, set
`"include_details":true` on the list. Adding `"include_raw":true` to either
MCP request includes the original object and implies detailed output.
Detailed results preserve the raw object for unknown kinds automatically.

Pass each `next_page_token` back as `page_token` with the same parent and
options until no token remains, even if a page is empty. A page with
`truncated: true` is only part of the inventory, including the final page
of a multi-page result. Only a complete walk can establish that an offer
is absent. An unknown parent or a failed page returns an error.

**Changing an offer's state.** Use the [CLI example](#everyday-commands)
or call `play_set_product_offer_state` with
`{"product_id":"premium","purchase_option_id":"buy","offer_id":"sale","state":"active"}`.
Override the configured app with `--package` or `package_name`. Use `active`
to activate an eligible draft on an active purchase option. A draft pre-order
must have a future start and the option must allow pre-orders in each
available region (`AVAILABLE_IF_RELEASED`). Discounted offers and
game rewards also support deactivation (`inactive`) and reactivation
(`active`). Rollout rejects cancelled offers, unsupported kinds and requests
that leave the state unchanged. **Setting a pre-order to `inactive` fails
and never cancels pending orders.**

Check the full offer path, purchase option state, offer kind, state change,
schedule and regional terms in the preview. Confirm once with
`rollout confirm <token>` or call the same MCP tool with `{"confirm":"<token>"}`.
Rollout rechecks the parent and offer, including pricing and timing, before
sending `:activate` or `:deactivate` directly to Play. If relevant terms have
changed, preview again. The parent stays unchanged. Customer availability
depends on the purchase option, the offer schedule and Play propagation.

**Cancelling a pre-order.** Rollout requires an active pre-order on an active
purchase option before release. **Play cancels all pending orders associated with that offer.**
The preview gives no order count. Use the [CLI example](#everyday-commands)
or call `play_cancel_product_offer` with
`{"product_id":"premium","purchase_option_id":"buy","offer_id":"preorder"}`.
Override the configured app with `--package` or `package_name`.

Check the package, product, option, offer, state and release time in both
warnings. The first confirmation returns a second token. Over MCP, call the
same tool with `{"confirm":"<first-token>"}`, then review the warning before
calling it with `{"confirm":"<second-token>"}`.

Only the second confirmation can submit the cancellation. Rollout rereads
the parent and offer and rechecks eligibility, timing, state and pricing.
If those changed, start with a fresh preview. Rollout sends the cancellation
directly to Play once. Changes can take time to appear. If the result is
unclear, check the offer with `product offer get` before taking further action.

**Deleting a one-time product offer.** Only a `DRAFT` offer qualifies.
Deletion permanently removes that offer and leaves the purchase option and
sibling offers intact. It never deactivates an offer or cancels pending
orders. For an active pre-order, use the separate `product offer cancel`
workflow only if you intend to cancel all its pending orders.

Use the [CLI example](#everyday-commands) or call `play_delete_product_offer`
with `{"product_id":"premium","purchase_option_id":"buy","offer_id":"winter"}`.
Override the configured app with `--package` or `package_name`. Review the
package, product, purchase option, offer ID, kind, state, schedule and
regional terms. The first confirmation returns a second token. Over MCP,
call the same tool with `{"confirm":"<first-token>"}`, review the warning,
then call it with `{"confirm":"<second-token>"}`.

At the second confirmation Rollout rechecks the parent, offer and prices
under the product lock. Any relevant change requires a fresh preview.
Rollout sends a single `offers:batchDelete` request for exactly one offer
directly to Play. The deletion can take time to appear. If the result is
unclear, check the offer in Play before taking further action.

**Subscriptions.** A subscription is three levels deep — subscription → base
plan → offer — and only the first two arrive together. Offers are fetched
separately in one call for the whole app. Over MCP, call `play_set_base_plan_prices` with
`{"product_id":"premium","base_plan_id":"monthly","prices":["IN:INR:199","DE:EUR:4.99"]}`.

The preview shows the old and new prices for each change.
Confirmation reads the subscription again and
requires a fresh preview if a requested price changed. Other regions, other
base plans and availability settings stay intact. New prices can take a few hours to reach
all purchases, including prepaid top-ups by existing customers. Auto-renewing
subscribers keep their legacy renewal prices. Moving them to current prices
requires a separate [migration](#migrating-legacy-renewal-prices).

By default, the preview requests a price quote from Play to get the current
regions version. It discards the quoted amounts. For an older catalog, pass
`--regions-version YYYY/MM` or MCP `regions_version` matching the currencies
across all plans. Confirmation uses the previewed version.

**Deleting a subscription offer.** Only a `DRAFT` offer can be deleted.
Rollout rejects active and inactive offers. Deletion is irreversible and
leaves the subscription, base plan, sibling offers and subscribers alone.
Use the [CLI example](#everyday-commands) or call
`play_delete_subscription_offer` with
`{"product_id":"premium","base_plan_id":"monthly","offer_id":"trial"}`.
Override the configured app with `--package` or `package_name`.

Check the full path, state, pricing phases, timing and regional terms in the
preview. For percentage and fixed-amount discounts, the preview also shows
the parent billing period and the base prices used by those phases. A change
to any of these inputs requires a new preview.

Confirm with `rollout confirm <first-token>` or call the same MCP
tool with `{"confirm":"<first-token>"}`. This returns a new token. Only
`rollout confirm <second-token>` or `{"confirm":"<second-token>"}` submits
the deletion, after Rollout rereads the offer. If it changed, start with a
fresh preview. Play may take time to propagate the deletion.

**Deleting a subscription base plan.** Only a `DRAFT` base plan with no
offers can be deleted. Deactivating a plan leaves it `INACTIVE` and
ineligible. Deletion permanently removes the selected plan and preserves
the subscription and its other plans. Use the [CLI example](#everyday-commands)
or call `play_delete_base_plan` with
`{"product_id":"premium","base_plan_id":"monthly"}`. Override the configured
app with `--package` or `package_name`.

Rollout checks every page of the plan's offers. An incomplete inventory or
any offer, including a draft, blocks deletion. Review the reported offer
IDs and states. For large inventories, inspect the full terms with
`subscription get` or `play_subscription`. Remove eligible offers separately with
`subscription offer delete` if intended, then preview again. Base plan
deletion has no force or cascade option.

Check the package, subscription, plan ID, state and regional prices in the
preview. Confirm with `rollout confirm <first-token>` or call the same MCP
tool with `{"confirm":"<first-token>"}`. The first confirmation only returns
a second token. Review the warning before using `rollout confirm <second-token>`
or `{"confirm":"<second-token>"}`. Rollout rechecks the plan and all its
offers under the subscription lock. Any relevant change requires a fresh
preview. Rollout sends one deletion request directly to Play. Changes can
take time to appear.

**Deleting a subscription.** `rollout play subscription delete --id premium`
or `play_delete_subscription` with `{"product_id":"premium"}` previews
permanent removal of the subscription, its listings, settings and all
remaining base plans. The deleted product ID cannot be reused. Override the configured app with `--package` or
`package_name`.

[Play requires that the subscription has never had a published base plan](https://support.google.com/googleplay/android-developer/answer/16431770?hl=en).
Rollout accepts only subscriptions with no plans or only `DRAFT` plans.
Deactivating a plan leaves it `INACTIVE` and blocks deletion. Play checks
publication history and can still reject the request.

Review the package, subscription, listings, settings and each plan's ID,
state, terms and regional coverage. For more than 200 regional entries,
use `subscription get` to see individual prices. Blocking `delete_base_plan`
also protects subscriptions with plans. An incomplete inventory or any offer
blocks deletion. Remove eligible draft offers separately with
`subscription offer delete` if intended, then preview again. There is no
force or cascade option.

Confirm twice with distinct tokens as in the [CLI example](#everyday-commands).
Over MCP, call the same tool with `{"confirm":"<first-token>"}`, review the
warning, then call it with `{"confirm":"<second-token>"}`. Only the second
confirmation can submit the deletion. Rollout rechecks the subscription,
plans and offers under the subscription lock. Changes require a fresh
preview. Rollout sends one request to delete the subscription directly to
Play. The deletion can take time to appear.

Subscription deletion shares a lock with price and region changes, migrations, state changes
and base plan and offer deletions for the same app and subscription
across processes using the same state directory.
Avoid concurrent edits in Play Console, external tools or another state
directory. They can race the final read and write.

Three more rules worth knowing before a write:

- **Deactivating stops new subscribers, not existing ones.** Everybody already
  on a base plan keeps their subscription and keeps being billed. Deactivating a
  base plan takes two confirmations, because every offer under it goes with it.
- **An offer is only live while its base plan is active.** Activating an offer
  under an inactive plan changes nothing a user can see.
- **`product set` replaces a legacy managed product's entire price map.** A region
  missing from your `--from-file` JSON loses its price. The preview says so
  region by region — additions, changes, and removals — before anything is sent:

  ```
  Update managed product coins_100 on com.example.app:
    price in DE: EUR 4.99 → EUR 5.99
    price in FR: added at EUR 5.99
    price in GB: REMOVED (was GBP 3.99)
  ```

  Pass `--auto-convert-missing-prices` to let Play price the regions you did not
  name, converted from the default price.

Confirmation submits monetization writes directly to Play without an edit.
Price changes can take time to reach customers.

**Not implemented: archiving a subscription.** Google marks
`monetization.subscriptions.archive` deprecated in the API discovery document
with the description "subscription archiving is not supported", and
`Subscription.archived` is deprecated alongside it. An archive tool would exist
only to report that the API will not do it — worse than its absence, because an
agent has to call it to find that out — so there isn't one.
`rollout play subscriptions --show-archived` still surfaces subscriptions
archived before Play withdrew the feature.

### Creating a one-time product

Use `product create` for a new one-time product ID. Start the ID with a
lowercase letter or digit and use only lowercase letters, digits, underscores
and periods. The `android.test` prefix is reserved. For an existing product,
use [product update](#one-time-product-metadata). The legacy managed product
command is `product set`.

This `play_create_product` request creates a product with one buy option
priced at EUR 4.49 in Germany. For the [CLI example](#everyday-commands),
save only the inner `product` object as `product.json`. Pass the product ID
as `--id` and keep each `purchaseOptionId` in the file. Override the
configured app with `--package` or `package_name`.

```json
{
  "product_id": "premium",
  "product": {
    "listings": [
      {"languageCode": "en-US", "title": "Premium", "description": "Unlock offline access"}
    ],
    "purchaseOptions": [
      {
        "purchaseOptionId": "permanent",
        "buyOption": {"multiQuantityEnabled": false},
        "regionalPricingAndAvailabilityConfigs": [
          {
            "regionCode": "DE",
            "availability": "AVAILABLE",
            "price": {"currencyCode": "EUR", "units": "4", "nanos": 490000000}
          }
        ]
      }
    ]
  }
}
```

- Supply at least one listing with a unique language code, title and
  description. Optional [product metadata](#one-time-product-metadata)
  includes tags, tax and compliance settings and payment restrictions.
- Include 1–100 [purchase options](#creating-and-updating-purchase-options).
  Each needs a unique ID of up to 63 lowercase letters, digits or hyphens
  starting with a letter or digit. Choose exactly one of `buyOption` or
  `rentOption`. Only one buy option can be `legacyCompatible`.
  Rollout leaves an omitted flag unset. If [older billing clients](https://developer.android.com/google/play/billing/one-time-product-multi-purchase-options-offers)
  need access, set `"legacyCompatible": true` explicitly inside `buyOption`.
  Confirmation reports the effective setting for each buy option.
- Give each option explicit availability and positive local prices for
  its initial markets. To cover future markets, include `newRegionsConfig`
  with `AVAILABLE` and both USD and EUR prices. Options start in `DRAFT`.
  Activation and promotional offers are separate.

At preview and confirmation, Rollout requests a USD 1 quote to get Play's
regions version and check local currencies, then checks that the product
is missing. Only a product-specific not-found response permits creation.
Review the app, ID, version, metadata and every option and price. Confirm
once with `rollout confirm <token>` or call `play_create_product` with
`{"confirm":"<token>"}`. The token stores the validated product. Preview
again to use a revised file.

**Pause external edits during creation.** Rollout repeats the checks under
the shared product lock and stops if the product appears or the version
changes. Play's `allowMissing` request can still update a product another
editor creates between the final check and submission. Rollout sends one
direct request without automatic retries. Check the returned product ID
and option states. Changes can take time to appear. If the result is
uncertain, inspect the product in Play before trying again.

### One-time product metadata

Use `product update` for an existing one-time product. Use `product set`
for legacy managed products. For the [CLI example](#everyday-commands),
put only the changes in `changes.json`. This example retitles an existing
US English listing, adds a French listing, removes Canadian French and
replaces all product tags with one tag.

```json
{
  "listings": [
    {"languageCode": "en-US", "title": "Premium access"},
    {"languageCode": "fr-FR", "title": "Accès Premium", "description": "Accès hors ligne"}
  ],
  "removeListings": ["fr-CA"],
  "offerTags": [{"tag": "premium"}]
}
```

Over MCP, pass the same object as `changes` to `play_update_one_time_product`.
This request replaces the payment restriction list. Only US purchases
will require a payment method registered in the same country.

```json
{
  "product_id": "premium",
  "changes": {"restrictedPaymentCountries": {"regionCodes": ["US"]}}
}
```

- **Listings** merge by `languageCode`. New locales require both title
  and description. List each locale once, either in `listings` or in
  `removeListings`. Keep at least one valid listing.
- **Tags and payment restrictions** replace their entire lists. Use
  `"offerTags": []` or `"restrictedPaymentCountries": {"regionCodes": []}`
  to clear them. The billing library also returns product tags on the
  product's purchase options and offers. Review the full set before confirming.
- **Tax and compliance** changes go under `taxAndComplianceSettings`.
  Rollout merges `regionalTaxConfigs` and `regionalProductAgeRatingInfos`
  by `regionCode`. Age ratings currently support only the US. Regional
  tax fields include `taxTier`, `eligibleForStreamingServiceTaxRate` and
  `streamingTaxType`. You can also set `productTaxCategoryCode` and
  `isTokenizedDigitalAsset`. Omitted fields keep their values. An explicit
  `false` changes the setting.

Override the configured app with `--package` or `package_name`. Review the
app, product, regions version and each change. Rollout stages the validated
content and pins the product's regions version from Play. To use a revised
file, preview again. Confirm once with `rollout confirm <token>` or call
the same MCP tool with `{"confirm":"<token>"}`.

Rollout rereads the product under the shared product lock. Changes to
targeted values or the regions version require a new preview. Rollout
preserves unrelated edits, purchase options and offers. Pause external
edits during the final read and write. Rollout submits only changed fields
directly to Play without automatic retries. Changes can take time to appear.
If Play omits cleared tags or payment restrictions from the response,
Rollout reads the product again to verify all requested changes. If the
result is uncertain, check Play before trying again.

### Creating and updating purchase options

Use `product purchase-option create` for an unused option ID on an existing
one-time product. Use `product purchase-option update` for an existing option.
Supply both IDs as arguments. The [CLI examples](#everyday-commands) read
only the contents of `changes` from each file. Override the configured app
with `--package` or `package_name`.

For example, save this as `option.json` to create a buy option in Germany.
Over MCP, call `play_create_purchase_option` with `product_id` set to
`premium`, `purchase_option_id` set to `permanent` and this object as `changes`.

```json
{
  "buyOption": {"multiQuantityEnabled": true, "legacyCompatible": false},
  "offerTags": [{"tag": "permanent"}],
  "regionalPricingAndAvailabilityConfigs": [
    {
      "regionCode": "DE",
      "availability": "AVAILABLE",
      "price": {"currencyCode": "EUR", "units": "4", "nanos": 490000000}
    }
  ]
}
```

Include exactly one of `buyOption` or `rentOption` and initial regional
availability and local prices. Rollout uses a USD 1 Play quote to verify
currencies and keeps the prices you supplied. The parent product supplies
the regions version. A new option starts in `DRAFT` even with `AVAILABLE`.
Use `product purchase-option set-state` to activate it separately.

Reserve `AVAILABLE_IF_RELEASED` for buy options with planned pre-orders.
`NO_LONGER_AVAILABLE` cannot be an initial setting. To include future
markets, supply `newRegionsConfig` with `availability` set to `AVAILABLE`
and both `usdPrice` and `eurPrice`.

This `play_update_purchase_option` request clears the consumption time limit
on an existing rental and replaces its tags. For the CLI, save only the
inner `changes` object as `rental.json`.

```json
{
  "product_id": "premium",
  "purchase_option_id": "weekend",
  "changes": {
    "rentOption": {"expirationPeriod": ""},
    "offerTags": [{"tag": "weekend"}]
  }
}
```

- **Buy options** support `multiQuantityEnabled` and `legacyCompatible`.
  Only one buy option per product can support legacy billing flows.
- **Rent options** require an ISO 8601 `rentalPeriod` from purchase.
  Optional `expirationPeriod` limits time after use starts. Omit it on
  creation for no extra limit. Clear it on update with an empty string
  to leave only the overall rental period in place.
- **Tags** replace the entire option tag list. Use `"offerTags": []` to
  clear it. Linked offers inherit option tags in the billing library.
- **Withdrawal rights** use `taxAndComplianceSettings.withdrawalRightType`.
  Use `WITHDRAWAL_RIGHT_SERVICE` for services or explicitly set
  `WITHDRAWAL_RIGHT_DIGITAL_CONTENT` to restore the default.

If you change the rental period, check that the existing expiration period
still fits or change both in the same request.

| Rental period | Allowed expiration periods when set |
| --- | --- |
| `PT48H` | `PT24H` |
| `PT72H` | `PT24H`, `PT48H` |
| `P30D` | `PT24H`, `PT48H`, `P1W` |
| `P60D` | `P1M` |

Omitted settings stay unchanged. You cannot switch between buy and rent.
Use separate commands for [later regional edits](#purchase-option-regions),
state changes and deletion.

Check the app, IDs, state, regions version and proposed terms. Confirm once
with `rollout confirm <token>` or the same MCP tool with
`{"confirm":"<token>"}`. The token stores the validated changes. Preview
again to use a revised file. Under the shared product lock, Rollout rereads
the parent and rechecks the option's presence, terms and pinned version.
Conflicts require a fresh preview. Rollout merges into the latest purchase
options, preserving sibling order, existing offers and unrelated settings.
Pause external edits during the final read and write. Rollout submits the
purchase options directly to Play without automatic retries. Changes can
take time to appear. If the result is uncertain, check Play before retrying.

### Purchase option regions

Use `product purchase-option set-regions` to change regional terms for one
buy or rent option. Its global state and buy or rent settings stay unchanged.
For the [CLI example](#everyday-commands), put only the changes in
`regions.json`. This example closes India where the option was `AVAILABLE`,
keeps its existing price, opens Germany at EUR 4.49 and sets future defaults.

```json
{
  "regionalPricingAndAvailabilityConfigs": [
    {"regionCode": "IN", "availability": "NO_LONGER_AVAILABLE"},
    {
      "regionCode": "DE",
      "availability": "AVAILABLE",
      "price": {"currencyCode": "EUR", "units": "4", "nanos": 490000000}
    }
  ],
  "newRegionsConfig": {
    "availability": "AVAILABLE",
    "usdPrice": {"currencyCode": "USD", "units": "4", "nanos": 990000000},
    "eurPrice": {"currencyCode": "EUR", "units": "4", "nanos": 490000000}
  }
}
```

Over MCP, pass the changes as `changes` to `play_set_purchase_option_regions`.
This example closes only India. Override the configured app with `--package`
or `package_name`.

```json
{
  "product_id": "premium",
  "purchase_option_id": "permanent",
  "changes": {
    "regionalPricingAndAvailabilityConfigs": [
      {"regionCode": "IN", "availability": "NO_LONGER_AVAILABLE"}
    ]
  }
}
```

| [Play availability](https://developers.google.com/android-publisher/api-ref/rest/v3/monetization.onetimeproducts) | Effect in that region |
| --- | --- |
| `AVAILABLE` | Allow purchases when the option is active. |
| `NO_LONGER_AVAILABLE` | Stop sales of a previously `AVAILABLE` option. |
| `AVAILABLE_IF_RELEASED` | Make the option available when its pre-order releases. |
| `AVAILABLE_FOR_OFFERS_ONLY` | Allow linked offers while keeping the option itself unavailable. |

List each region once. New entries require availability and a full local
price. Omitted fields, regions and sibling options keep their values. Each supplied price
replaces the full amount. Rollout verifies currencies, using a Play quote
for new markets, and never converts prices automatically. A single invalid
entry rejects the request.

For a defaults-only edit, supply just `newRegionsConfig`. Include USD and
EUR prices when creating it. Use `AVAILABLE` to apply the defaults in future
markets or `NO_LONGER_AVAILABLE` to disable previously enabled defaults.
These are the only two availability values for future markets.

Review current and proposed terms and the product's regions version.
Rollout gets the version from Play automatically and accepts no override.
The token pins the validated changes. Editing the file requires a new
preview. Confirm once with `rollout confirm <token>` or call the same MCP
tool with `{"confirm":"<token>"}`. Rollout rereads the product under the
shared product lock and preserves unrelated changes. If the requested terms
or version changed, preview again. Pause external edits during the final
read and write. Rollout submits directly to Play without automatic retries.
Changes can take time to appear. If the result is uncertain, check the
product in Play before trying again.

### Creating and editing one-time product offers

Use `play_create_product_offer` with an unused offer ID on an existing
purchase option. This example creates a draft with a 20% discount in the
US and one redemption. Choose dates for your campaign before previewing.

```json
{
  "product_id": "premium",
  "purchase_option_id": "buy",
  "offer_id": "sale",
  "changes": {
    "discountedOffer": {
      "startTime": "2030-01-01T00:00:00Z",
      "endTime": "2030-01-08T00:00:00Z",
      "redemptionLimit": "1"
    },
    "regionalPricingAndAvailabilityConfigs": [
      {"regionCode": "US", "availability": "AVAILABLE", "relativeDiscount": 0.2}
    ]
  }
}
```

To change just the US discount to 25%, call `play_update_product_offer`
with the same IDs. The schedule, redemption limit, availability, other
markets and offer state stay unchanged.

```json
{
  "product_id": "premium",
  "purchase_option_id": "buy",
  "offer_id": "sale",
  "changes": {
    "regionalPricingAndAvailabilityConfigs": [
      {"regionCode": "US", "relativeDiscount": 0.25}
    ]
  }
}
```

For the [CLI examples](#everyday-commands), save only the inner `changes`
objects as `sale.json` and `discount.json`. Supply the three IDs separately.
Use `--package` or MCP `package_name` to override the configured app.

- Choose one [offer kind](https://developers.google.com/android-publisher/api-ref/rest/v3/monetization.onetimeproducts.purchaseOptions.offers).
  You cannot switch kinds. Supplying the kind object again replaces it
  in full, so include all schedule and limit fields you want to keep.
- Use `discountedOffer` on a buy or rent option. Use RFC 3339 timestamps
  with the start before the end. Both `discountedOffer` and
  `gameRewardOffer` accept a string `redemptionLimit` from `"1"` to `"50"`.
  Omitting the limit from that object or setting it to `"0"` allows
  unlimited redemptions.
- Game rewards require a buy option and `free: {}` in each market.
  Play checks for a product icon.
- For `preOrderOffer`, supply `startTime`, `endTime`, `releaseTime` and
  the immutable `priceChangeBehavior`. Choose a future start and allow
  at least 24 hours before the end. Schedule release at or after the end
  and within 365 days of the start. Use
  `PRE_ORDER_PRICE_CHANGE_BEHAVIOR_TWO_POINT_LOWEST` to charge the lower of
  the initial and release prices or `PRE_ORDER_PRICE_CHANGE_BEHAVIOR_NEW_ORDERS_ONLY`
  to keep the original price for existing orders.
- [Configure pre-orders](https://support.google.com/googleplay/android-developer/answer/16430488?hl=en)
  before activating the buy option. Play Console requires a start at least
  three days in the future. Each available pre-order region needs
  `AVAILABLE_IF_RELEASED` on the option. Release can only move later.
  Move the start only between future dates. You cannot shorten a live
  pre-order. Pre-orders become immutable one hour before release. Rollout
  blocks disabling or removing active markets because that can cancel orders.
- List each region once. A new market needs `AVAILABLE` and one pricing
  choice. Use `noOverride: {}` for the purchase option price, a
  `relativeDiscount` strictly between 0 and 1, or an `absoluteDiscount`
  in local currency. For example, `{"currencyCode":"USD","units":"1"}`
  takes one US dollar off the purchase option price. The remaining price
  must be positive.
- Existing regions merge by `regionCode`. Use `NO_LONGER_AVAILABLE` to
  stop sales in a previously available market or list region codes in
  `removeRegions` to remove them explicitly. Supplying `offerTags` replaces
  all tags. Use `offerTags: []` to clear them.

**Pause external edits before confirming.** Rollout checks the exact
offer ID at preview and again under the product lock. Creation pins the
product's regions version. Updates require an existing offer and pin its
own version. Play can still update an offer created by another editor
between the final absence check and the create request.

Review the app, IDs, state, schedule, eligibility and regional prices.
Confirm once with `rollout confirm <token>` or call the same MCP tool
with `{"confirm":"<token>"}`. The token stores the validated changes.
Preview again if you revise the file or relevant terms change. Rollout
submits one request directly to Play without automatic retries. Changes
can take a few hours to propagate. If the result is uncertain, inspect
the offer before trying again. Activation, cancellation and deletion
are separate commands.

### Creating and editing subscription offers

Use `play_create_subscription_offer` with an unused offer ID on an existing
auto-renewing plan. This example offers seven free days in the US to people
who have never had the premium subscription. The new offer starts in
`DRAFT`. Activate it separately with `subscription offer set-state`.

```json
{
  "product_id": "premium",
  "base_plan_id": "monthly",
  "offer_id": "trial",
  "changes": {
    "targeting": {"acquisitionRule": {"scope": {"thisSubscription": {}}}},
    "regionalConfigs": [{"regionCode": "US", "newSubscriberAvailability": true}],
    "phases": [{
      "duration": "P7D",
      "recurrenceCount": 1,
      "regionalConfigs": [{"regionCode": "US", "free": {}}]
    }]
  }
}
```

To replace the tags on the existing trial, call
`play_update_subscription_offer` with the following arguments.

```json
{
  "product_id": "premium",
  "base_plan_id": "monthly",
  "offer_id": "trial",
  "changes": {"offerTags": [{"tag": "welcome"}]}
}
```

For the [CLI examples](#everyday-commands), save only the inner `changes`
objects as `trial.json` and `tags.json`. Supply the three IDs separately.
Override the configured app with `--package` or MCP `package_name`.

- Supply one or two ordered phases. Each phase must cover exactly the
  offer's regions. Choose one price mode per region and phase. Use
  `free: {}`, a fixed `price`, an `absoluteDiscount` in the local currency,
  or a `relativeDiscount` strictly between 0 and 1. For example, `0.25`
  takes 25% off the base price prorated for the phase duration.
- Repeating phases must match the base plan's billing period. When the
  periods match, Rollout checks that a fixed price does not exceed the
  base price and an absolute discount leaves a positive price. Play
  enforces regional minimum prices after proration and determines final
  eligibility under its targeting rules.
- For future markets, use `otherRegionsConfig` with
  `otherRegionsNewSubscriberAvailability` on the offer. Each phase's
  `otherRegionsConfig` takes `free`, `relativeDiscount`, `otherRegionsPrices`
  or `absoluteDiscounts`. The last two require both `usdPrice` and `eurPrice`.
- On update, omitted fields keep their values. Rollout merges
  `regionalConfigs` by `regionCode`. Set `newSubscriberAvailability` to
  `false` to stop new signups in a market. To remove a market, list its
  code in `removeRegions`. When adding or removing markets, supply the
  complete replacement `phases` array, including all retained markets.
- Supplying `phases`, `offerTags` or `targeting` replaces that entire field.
  Use `offerTags: []` to clear tags or `clearTargeting: true` to return
  eligibility decisions to the app. See [Play's targeting rules](https://developers.google.com/android-publisher/api-ref/rest/v3/monetization.subscriptions.basePlans.offers#SubscriptionOfferTargeting).
- Set `startTime` and `endTime` using RFC 3339 timestamps. The end must
  follow the start. Use `clearStartTime: true` or `clearEndTime: true` to
  remove a boundary. An update preserves the offer's state. An active
  offer still depends on the base plan, schedule and eligibility rules.

Review the app, IDs, state, schedule, targeting, regional terms, base
prices and regions version. For older catalogues, override the version
with `--regions-version YYYY/MM` or `regions_version`. The token stores the
validated changes. Preview again after revising the file. Confirm once
with `rollout confirm <token>` or the same MCP tool with
`{"confirm":"<token>"}`. Rollout rechecks the offer and parent terms under
the shared subscription lock. If relevant terms changed, preview again.
Pause external edits during the final read and write. Rollout submits
directly to Play without automatic retries. Changes can take a few hours
to propagate. If the result is uncertain, check Play before trying again.

### Creating a subscription

Use an unused product ID. Rollout checks that the subscription is missing
at preview and confirmation. A permission error or an ambiguous response
blocks creation. Use [subscription update](#subscription-metadata) for an
existing ID.

**Wait for other Play edits before previewing or confirming.** Rollout
opens a temporary edit to check the app's default language. This can
invalidate a release edit for the same app and credentials. See the
[shared edit lock instructions](#subscription-metadata) for CI.

This example calls `play_create_subscription` for an app whose default
language is US English. For the [CLI example](#everyday-commands), save
only the inner `subscription` object as `subscription.json`. To override
the configured app, use `--package` or the top-level `package_name`.

```json
{
  "product_id": "pro",
  "subscription": {
    "listings": [
      {"languageCode": "en-US", "title": "Pro", "benefits": ["Offline access"]}
    ],
    "basePlans": [
      {
        "basePlanId": "monthly",
        "autoRenewingBasePlanType": {"billingPeriodDuration": "P1M"},
        "regionalConfigs": [
          {
            "regionCode": "DE",
            "newSubscriberAvailability": true,
            "price": {"currencyCode": "EUR", "units": "4", "nanos": 990000000}
          }
        ]
      }
    ]
  }
}
```

Include a title for each unique language, including the app default.
Optional [metadata](#subscription-metadata) includes descriptions,
benefits, `taxAndComplianceSettings` and `restrictedPaymentCountries`.
Omit `basePlans` to start without plans. Otherwise give each plan a
unique ID and follow the [base plan rules](#creating-and-updating-base-plans)
for auto-renewing, prepaid or installment terms. All plans start in
`DRAFT`. Configure transition targets, offers, legacy offer references
and activation separately.

Review the app, subscription ID, metadata, regions version and every
regional price and availability setting. For older catalogues use
`--regions-version YYYY/MM` or `regions_version`. Even with an override,
Rollout requests a USD 1 quote to verify plan currencies. It keeps the
prices you supplied.

Confirm once with `rollout confirm <token>` or the same MCP tool with
`{"confirm":"<token>"}`. The token stores the validated content. Preview
again after editing the file. Rollout repeats the checks under the
subscription lock. Pause external edits during the final checks and
submission. Rollout submits directly to Play without automatic retries.
Changes can take time to appear. Check Play before retrying if the result
is uncertain.

### Subscription metadata

Use `subscription update` for one existing subscription. Base plans,
offers, prices and states stay unchanged. For the [CLI example](#everyday-commands),
put only the changes in `changes.json`. This example replaces the US English
benefits, adds or updates a French title and removes a Canadian French listing.

```json
{
  "listings": [
    {"languageCode": "en-US", "benefits": ["Offline access", "Unlimited exports"]},
    {"languageCode": "fr-FR", "title": "Accès Pro"}
  ],
  "removeListings": ["fr-CA"]
}
```

Over MCP, pass the same object as `changes` to `play_update_subscription`.
For example, this request replaces the entire payment restriction list.
Purchases in the US and Canada will require payment methods registered in
the buyer's country. Previously listed countries omitted here lose that restriction.

```json
{
  "product_id": "pro",
  "changes": {
    "restrictedPaymentCountries": {"regionCodes": ["US", "CA"]}
  }
}
```

- **Listings** merge by `languageCode`. Include a title for each new locale.
  Use `"description": ""` to clear a description. Supply the entire ordered
  list of up to four benefits, or `"benefits": []` to clear it.
- **Removals** require `removeListings`. List each locale once, either for
  editing or removal. Rollout checks the app's default language in a
  temporary Play edit and refuses to remove the default listing.
  Rollout serializes read and write edits per app. It uses
  `.rollout-edit-locks` under the OS account home directory across login
  sessions. Changing `TMPDIR` or the config location does not move the locks.
  If the default
  is unavailable or read-only, or CI jobs use separate filesystems,
  set `ROLLOUT_EDIT_LOCK_DIR` to the same absolute, writable,
  private directory for all readers and writers (mode 0700 on Unix).
  Use a shared filesystem that supports file locking. Opening a Play edit
  can invalidate another edit for the same app and credentials. Before
  previewing or confirming a removal, wait for releases and other edits
  from external clients or separate edit lock directories to finish.
- **Tax and compliance** changes go under `taxAndComplianceSettings`.
  Rollout merges `taxRateInfoByRegionCode` by country key and
  `regionalProductAgeRatingInfos` by `regionCode` (currently US only).
  Regional tax fields include `taxTier`, `eligibleForStreamingServiceTaxRate`
  and `streamingTaxType`. Set the US `streamingTaxType` to
  `STREAMING_TAX_TYPE_UNSPECIFIED` to stop collecting telecommunications
  tax. Omitting the field preserves the current category. You can also set `eeaWithdrawalRightType`,
  `productTaxCategoryCode` and `isTokenizedDigitalAsset`. Omitted fields
  keep their values. An explicit `false` changes the setting.
- **Payment restrictions** can be cleared with
  `"restrictedPaymentCountries": {"regionCodes": []}`.

Override the configured app with `--package` or `package_name`. Rollout
resolves the current regions version. For older catalogues, specify
`--regions-version YYYY/MM` or `regions_version`.

Review the app, subscription, regions version, removals and full replacement
lists before confirming once with `rollout confirm <token>` or the same MCP
tool with `{"confirm":"<token>"}`. The token stores the validated changes.
Preview again to use a revised file. Rollout rereads the subscription under
the shared subscription lock, preserves unrelated edits and requires a fresh
preview if targeted values or the applicable regions version changed.
Pause external edits during the final read and write. Rollout sends the
changed fields directly to Play without automatic retries. Changes can take
time to appear. If Play omits cleared payment restrictions from the
response, Rollout reads the subscription again to verify all requested
changes. If the result is uncertain, check Play before trying again.

### Creating and updating base plans

Use `subscription base-plan create` for an unused plan ID on an existing
subscription. Use `subscription base-plan update` for an existing plan.
Pass the subscription and plan IDs separately from the changes. Override
the configured app with `--package` or `package_name`.

For the [CLI examples](#everyday-commands), save this as `plan.json`.
Over MCP, call `play_create_base_plan` with `product_id` set to `premium`,
`base_plan_id` set to `quarterly` and this object as `changes`.

```json
{
  "autoRenewingBasePlanType": {"billingPeriodDuration": "P3M"},
  "regionalConfigs": [
    {
      "regionCode": "DE",
      "newSubscriberAvailability": true,
      "price": {"currencyCode": "EUR", "units": "12", "nanos": 990000000}
    }
  ]
}
```

Choose exactly one plan type. Include `newSubscriberAvailability` and a
local price for every initial region. If you include `otherRegionsConfig`,
supply availability and both USD and EUR prices. The plan starts in
`DRAFT` even if a region allows new signups. Use `subscription base-plan set-state`
to activate it. Use [base plan regions](#base-plan-regions) for later changes
to regional terms or `otherRegionsConfig` defaults.

This `play_update_base_plan` request changes the monthly plan's grace period
and replaces its tags. For the CLI, save only the inner `changes` object as
`changes.json`.

```json
{
  "product_id": "premium",
  "base_plan_id": "monthly",
  "changes": {
    "autoRenewingBasePlanType": {"gracePeriodDuration": "P7D"},
    "offerTags": [{"tag": "monthly"}]
  }
}
```

**Plan settings.** Supply `billingPeriodDuration` on creation. The type and
billing period are immutable. Omitted settings stay unchanged on update.

- `autoRenewingBasePlanType` supports legacy billing. Only one plan can be
  `legacyCompatible`. Set `legacyCompatibleSubscriptionOfferId` to an empty
  string to remove the legacy offer selection.
- `prepaidBasePlanType` uses `timeExtension` to control top-ups.
- `installmentsBasePlanType` requires monthly billing (`P1M`), a
  `committedPaymentsCount` of 3–24 and a `renewalType` specifying whether
  renewal starts another commitment. All three are immutable. Enable
  installments only in Brazil, France, Italy or Spain.
- Auto-renewing and installment plans support `resubscribeState`,
  `prorationMode`, `gracePeriodDuration` and `accountHoldDuration`. Grace
  and account hold together must total 30–60 days. Set `accountHoldDuration`
  to an empty string to restore Play's recommended hold.
- `offerTags` replaces the entire tag list. Use `[]` to clear it. Linked
  offers inherit plan tags in the billing library.

**Transitions** apply to new purchases. Existing subscribers keep their
original transition terms. On an auto-renewing plan without legacy
compatibility, supply `transitionTargetConfig` with both `productId` and
`basePlanId` for the destination. Choose another auto-renewing plan with
the same billing period and coverage for the source markets. Active plans
require an active destination. To remove a target on update, supply
`"clearTransitionTarget": true` instead.

Rollout resolves the current regions version. For older catalogues, use
`--regions-version YYYY/MM` or `regions_version`. Creation uses a USD 1
Play quote to check local currencies even with an override. Rollout
keeps the prices you supply.

Review the app, IDs, state, regions version and terms. Confirm once with
`rollout confirm <token>` or call the same MCP tool with
`{"confirm":"<token>"}`. The token stores the validated changes. Preview
again to use a revised file. Rollout locks the subscription and any new
transition target subscription before rereading either. It holds the locks
through submission and verifies the plan's presence, targeted terms and version.
Conflicts require a fresh preview. Rollout merges into the latest base
plans, preserving sibling order, states, offers and unrelated settings.
Pause external edits during the final read and write. Rollout submits the
base plans directly to Play without automatic retries. Changes can take
time to appear. If the result is uncertain, check Play before trying again.

### Base plan regions

Use `subscription base-plan set-regions` to change where new subscribers
can sign up for one plan. The plan's global state stays unchanged. Existing
subscribers keep their renewal prices.

For the [CLI example](#everyday-commands), put only the changes in
`regions.json`. This example opens India at INR 199, closes Germany to new
signups while keeping its price, and sets defaults for future markets.

```json
{
  "regionalConfigs": [
    {
      "regionCode": "IN",
      "newSubscriberAvailability": true,
      "price": {"currencyCode": "INR", "units": "199", "nanos": 0}
    },
    {"regionCode": "DE", "newSubscriberAvailability": false}
  ],
  "otherRegionsConfig": {
    "newSubscriberAvailability": true,
    "usdPrice": {"currencyCode": "USD", "units": "4", "nanos": 990000000},
    "eurPrice": {"currencyCode": "EUR", "units": "4", "nanos": 490000000}
  }
}
```

Over MCP, pass the same object as `changes` to `play_set_base_plan_regions`.
This request closes only Germany to new signups.

```json
{
  "product_id": "premium",
  "base_plan_id": "monthly",
  "changes": {
    "regionalConfigs": [{"regionCode": "DE", "newSubscriberAvailability": false}]
  }
}
```

- List each region once. Omitted regions and fields keep their values.
  Supply `newSubscriberAvailability` for each new entry. To enable a
  region without an existing price, supply its local price.
- For a defaults-only edit, supply just `otherRegionsConfig`. When creating
  it, include availability and both USD and EUR prices.
- Each supplied Money object replaces the whole price. Use a currency
  code, a string for whole units and integer billionths for nanos. Rollout
  checks the existing currency and never converts prices automatically.
  A single invalid entry rejects the whole request.

Override the configured app with `--package` or `package_name`. For an older
catalogue, use `--regions-version YYYY/MM` or `regions_version`. Even with
an override, Rollout requests a Play quote to verify the currency for new
or unpriced regions.

Review the old and proposed values and regions version. Rollout stages the
validated content, so changing the file requires a new preview. Confirm once
with `rollout confirm <token>` or call the same MCP tool with
`{"confirm":"<token>"}`. Rollout rereads the subscription under its shared
lock, rejects changes to the previewed terms and preserves unrelated edits.
Pause external edits during the final read and write. Rollout submits the
update directly to Play, and changes can take time to appear.

### Migrating legacy renewal prices

Use `subscription base-plan migrate-prices` to move existing subscribers to
one base plan's current regional prices. The catalogue prices stay unchanged.
Choose an `ACTIVE` or `INACTIVE` auto-renewing plan. Existing subscribers
can be affected even where the plan is closed to new customers.

For the [CLI example](#everyday-commands), save a JSON array directly in
`migrations.json`. Include at least one priced region and list each uppercase
two-letter region code once. Supply an RFC 3339 cutoff with a time zone and an explicit price
increase mode for every region.

```json
[
  {
    "regionCode": "US",
    "oldestAllowedPriceVersionTime": "2025-01-01T00:00:00Z",
    "priceIncreaseType": "PRICE_INCREASE_TYPE_OPT_IN"
  }
]
```

Over MCP, call `play_migrate_base_plan_prices` with the array under
`regionalPriceMigrations`. Use `--package` or `package_name` to override
the configured app.

```json
{
  "product_id": "premium",
  "base_plan_id": "monthly",
  "regionalPriceMigrations": [
    {
      "regionCode": "US",
      "oldestAllowedPriceVersionTime": "2025-01-01T00:00:00Z",
      "priceIncreaseType": "PRICE_INCREASE_TYPE_OPT_IN"
    }
  ]
}
```

Only price cohorts **strictly before** the cutoff move. A cohort exactly
at the cutoff keeps its price. Play notifies affected subscribers. Decreases
apply at the next billing date. Increases apply at the next billing date
after the required notice period, subject to the [requested mode](https://developers.google.com/android-publisher/api-ref/rest/v3/RegionalPriceMigrationConfig).

- `PRICE_INCREASE_TYPE_OPT_IN` requires subscribers to accept the increase
  to avoid cancellation.
- `PRICE_INCREASE_TYPE_OPT_OUT` allows the increase without acceptance.
  Initiate the first opt-out increase for each app in Play Console and
  provide the [required in-app notice](https://developer.android.com/google/play/billing/price-changes).
  Play can fall back to opt-in if regional, frequency or amount limits
  prevent opt-out. Rollout sends the exact mode you requested.

**Check for a migration already in progress before confirming.** Rollout
rechecks catalogue prices but cannot detect pending subscriber price changes.
If [two migrations overlap](https://developer.android.com/google/play/billing/price-changes#handle-overlapping-price-changes),
Play cancels the pending change for subscribers included in both migrations.
The new price change replaces it and starts a new notice period.

Check each region's target amount, currency, cutoff and mode in the
preview. Prior prices and affected subscriber counts are unknown. Rollout
uses Play's current regions version without an override. The token stores
the validated request, so editing the file cannot change a pending migration.

Confirm with `rollout confirm <first-token>`, review the warning and run
`rollout confirm <second-token>`. Over MCP, call the same tool first with
`{"confirm":"<first-token>"}` and then with `{"confirm":"<second-token>"}`.
Only the second confirmation submits the migration. Rollout rechecks the
plan, prices, currencies and regions version under the subscription lock.
Changes require a fresh preview. Pause external edits during confirmation.

Rollout submits one [migration request](https://developers.google.com/android-publisher/api-ref/rest/v3/monetization.subscriptions.basePlans/migratePrices)
directly to Play. Acceptance starts processing. Allow time for propagation,
notifications and billing. Rollout never retries an uncertain submission.
If the outcome is unclear, check Play Console before taking further action.

## Users and permissions

```bash
rollout play users --format table                       # who is on the account
rollout play user invite --email dev@example.com \
  --apps com.example.app --app-permissions CAN_MANAGE_TRACK_APKS
rollout play user grant --email dev@example.com \
  --package com.example.app --permissions CAN_MANAGE_TRACK_APKS,CAN_VIEW_APP_QUALITY
rollout play user revoke --email dev@example.com --package com.example.app
rollout play user remove --email dev@example.com
```

Play has two permission vocabularies and they differ only by a suffix:

| Where | Flag | Example |
| --- | --- | --- |
| The whole account | `--permissions` on `user invite` | `CAN_VIEW_APP_QUALITY_GLOBAL` |
| One app | `--app-permissions` on `user invite`, `--permissions` on `user grant` | `CAN_VIEW_APP_QUALITY` |

Passing one where the other belongs is caught before anything is staged, and the
error names the flag that would have taken it. Every preview lists the exact
enums it would send.

Three things worth knowing:

- **`user grant` replaces, it does not add.** The preview diffs the current
  permissions against the new ones so a permission you did not retype is visible
  before it disappears.
- **`user revoke` and `user remove` take two confirmations**, because the API
  cannot report afterwards what a removed grant held. The preview is the record.
- **An invite with app grants is several API calls**, and Play has no
  transaction across them. If one fails, the error names what already landed.

## Internal app sharing, device tiers, and data safety

```bash
rollout play internal-share --file app.aab        # returns an install link
rollout play device-tiers create --file tiers.json
rollout play data-safety set --file data-safety.csv
```

`internal-share` uploads a build that joins no track and ships to nobody, and
hands back a link anyone with access to the app in Play Console can install
from. It still previews first: the Publisher API cannot withdraw the link once
it exists.

`device-tiers create` takes a `DeviceTierConfig` as JSON, because the tier
grammar is a nested selector language that no flag set expresses well — run
`rollout play device-tiers` to see the shape of an existing one. Configurations
are append-only; creating one never edits another.

`data-safety set` uploads a CSV via the
[write-only Data safety endpoint](https://developers.google.com/android-publisher/api-ref/rest/v3/applications/dataSafety).
See [What has to be done in Play Console](#what-has-to-be-done-in-play-console)
to review or export the current declaration before replacing it.

## Guard rails

Optional, off by default. Set them in `config.toml` or the environment:

```toml
[play.safety]
production_lock = true                 # PLAY_PRODUCTION_LOCK=1
max_rollout_fraction = 0.2             # PLAY_MAX_ROLLOUT_FRACTION=0.2
blocked_operations = ["halt_release"]  # PLAY_BLOCKED_OPS=halt_release
```

| Setting | Effect |
| --- | --- |
| `production_lock` | Every write touching `production` takes a second confirmation |
| `max_rollout_fraction` | Refuses a write past this fraction. Completing a release counts as 1.0, so `0.2` lets CI stage and grow a rollout but never finish one. Also limits [Microsoft Store packages](microsoft.md#gradual-rollouts) |
| `blocked_operations` | Refuses these tools outright |

They are re-checked when a token is confirmed, not only when it is issued, so
tightening one always beats a preview already in flight.

`rollout audit` prints every applied write, and every failed apply, one JSON
line each.

## Troubleshooting

**`403` / "The caller does not have permission"** — the credential is valid but
was never invited. Play Console → Users & permissions, add the service-account
email (`rollout config show` prints it) and grant it access to the app.

**`403` on vitals only** — the Reporting API needs *View app information
(read-only)*, which Release Manager does not include, and the Google Play
Developer Reporting API must be enabled in the Cloud project. `rollout doctor
play` reports this as a missing capability, not a broken setup.

**`403` on the reports bucket after setting `reports_bucket`** — if you signed
in with `rollout login play` *before* setting it, the saved token predates the
Cloud Storage scope: that scope is requested only when a bucket is configured,
so the config looks right and the token simply lacks it. Run `rollout login
play` again to re-consent. For a service account, grant it report access in
Play Console → Users & permissions instead.

**`404` on the package** — check the spelling, and remember a new app must be
created in the Console and have one uploaded artifact before the API can see it.

**`409` / `editAlreadyCommitted`** — something else changed the app while your
edit was open. Re-run; a fresh edit is opened each time.

**`400` on release notes** — a locale is over 500 characters. `rollout` checks
this first and names the locale; if you see the raw API error, the notes came
from somewhere else.

**Empty vitals or reviews** — vitals lag real time by up to a few days, versions
with too few users are withheld for privacy, and the reviews API returns only
the last week and only for apps with a live production release.

**Quota** — the Publisher API allows 200,000 requests/day and the Reporting API
10 queries/second. Reads that open an edit count against it, which is why each
tool uses exactly one.

## Running the integration suite

The live suite runs against a real app and skips itself without credentials:

```bash
PLAY_SERVICE_ACCOUNT_FILE=key.json PLAY_PACKAGE_NAME=com.example.app \
  go test -tags integration -count=1 -v ./...
```

It never uploads an artifact and never touches production — a guard test
enforces both by scanning its own source. The one write it performs sets a
testing track's tester groups to the value they already have, which exercises
the whole staging, validate, and commit path without changing anything.
