---
name: rollout
description: Use when working with Google Play — checking what version is live, staging or growing a rollout, promoting a build between tracks, halting a bad release, editing store listings, managing in-app products and subscriptions, replying to reviews, reading crash/ANR vitals, or pulling install, rating, and revenue numbers from the CSV report exports. Drives the `rollout` CLI. Triggers include "google play", "play console", "staged rollout", "release notes", "store listing", "app bundle", "crash rate", "ANR", "promote to production", "in-app product", "subscription", "base plan", "offer", "how many installs", "download numbers", "app revenue", "average rating". Also use for Microsoft Store (Partner Center) apps: store listings, screenshots, trailers, app properties, package uploads, gradual rollouts and certification status.
---

# rollout — Google Play via the `rollout` CLI

`rollout` is a single binary that talks to the Google Play REST APIs. Prefer it
over ad-hoc HTTP. Drive it from the shell; pipe large results through `jq` so
they never land in full in context.

Google Play lives in its own namespace, `rollout play …`; shared plumbing
(`doctor`, `login`, `config`, `confirm`, `audit`) sits at the top level.

## Setup check

Run this first if anything errors about credentials:

```bash
rollout doctor play
```

`NOT READY` means the setup is incomplete. **Never invent credentials or a
package name** — ask the user. The single most common cause is a service account
that authenticates fine but was never invited in Play Console → Users &
permissions; `rollout config show` prints the email they need to invite.

If no default app is configured, `rollout play apps` lists what the credential
can reach. Pass `--package com.example.app` to any command, or suggest
`rollout config play set-package`.

## Reading

Reads print JSON. Add `--format table` when a person is going to read it.

```bash
rollout play releases --format table          # what is live where
rollout play tracks --track production        # one track in detail
rollout play artifacts                        # uploaded bundles and APKs
rollout play listing --locale en-US           # store listing text
rollout play reviews --max 20 --min-stars 1 --max-stars 2 --unanswered
rollout play vitals summary --days 7          # crash/ANR against Play's thresholds
rollout play errors --days 7 --type crash     # top crash clusters
```

Useful facts when interpreting results:

- A track can hold several releases at once — a `completed` one still serving
  most users and an `inProgress` staged rollout. `rollout_percent` is the share
  of users on the staged one.
- Reviews only cover the **last week**, and only for apps with a live production
  release. An empty list is not evidence of no complaints.
- Vitals lag real time by up to a few days, and versions with too few users are
  withheld for privacy. `--freshness` says how current the data is.

## Writing — always previews first

Write commands are **two-step**. The first call changes nothing: it returns a
preview and a `confirm_token`. Show the preview to the user and get their
go-ahead before confirming.

```bash
# 1. Preview — read confirm_token from the output
rollout play release update --track production --rollout 0.25

# 2. Apply only after the user agrees
rollout confirm <token-from-step-1>
```

Re-running the original command with `--confirm <token>` works too. Tokens last
10 minutes.

**Destructive operations return a second token that must be confirmed once
more**: halting a rollout, completing a production rollout, deleting a store
listing, deleting a whole image type, deactivating a subscription base plan
or a one-time product purchase option, migrating legacy renewal prices,
deleting a draft base plan,
deleting a subscription, a one-time product or a draft purchase option,
deleting a draft offer on a subscription or one-time product, cancelling a
pre-order offer, revoking a grant, and removing a user.
Get the user's approval for each confirmation.

Never skip the preview, never guess a token, and never confirm a write the user
has not approved. `rollout audit` lists every write that has been applied.

## Release workflow

```bash
# Ship a build to internal as a draft (the default)
rollout play upload --file app.aab

# Promote what was tested, keeping its release notes
rollout play promote --from internal --to beta

# Start a production rollout at 10%
rollout play promote --from beta --to production --status inProgress --rollout 0.1

# Grow it once vitals look fine
rollout play vitals summary --days 3
rollout play release update --track production --rollout 0.5

# Finish it (two confirmations on production)
rollout play release complete --track production

# Or stop it (two confirmations)
rollout play release halt --track production
```

Rules worth knowing before you compose a command:

- **"Roll out to 100%" is `--status completed`, not `--rollout 1`.** The tool
  translates `--rollout 1` for you, but say `complete` when that is the intent.
- `inProgress` needs a fraction strictly between 0 and 1; `draft` and
  `completed` must not carry one.
- Release notes are capped at 500 characters per locale. `--notes-dir` reads a
  fastlane `metadata/android` tree.
- A release write never rewrites a track from your arguments — it changes the
  one release you named and leaves the rest alone.

## Install, rating and revenue numbers

These live in **no Play API**. Play exports them as monthly CSVs to a Cloud
Storage bucket, and `rollout play reports` reads it:

```bash
rollout play reports installs --days 30 --format table   # daily installs/uninstalls/active devices
rollout play reports ratings --days 30                   # daily average rating
rollout play reports list --kind sales                   # what months exist
rollout play reports get --kind sales --month 2026-07 --out sales.csv
```

Kinds are `installs`, `ratings`, `crashes`, `store_performance`,
`subscriptions`, `reviews`, `sales`, `earnings`. `reports get` also takes
`--dimension` (`overview`, `country`, `device`, `os_version`, `app_version`,
`carrier`, `language` — the set varies by kind).

Facts worth carrying into an answer:

- **The exports run a few days behind.** The last 3–7 days of any window are
  normally absent. `installs`/`ratings` return them as `missing_days` with a
  `data_through` date — report the gap, never read a missing day as zero.
- If the command says no bucket is configured, ask the user to run
  `rollout config play set-reports-bucket <bucket>` with the
  `pubsite_prod_rev_…` name from Play Console → Download reports. **Never guess
  a bucket name.** A `403` afterwards usually means they signed in before
  setting it and need to run `rollout login play` again.
- `reports get` caps its JSON rows and reports `row_count`, the file's real
  size. For a whole month of a wide breakdown, pass `--out file.csv` and analyse
  the file with a script instead of pulling rows into context. `--out` only ever
  creates a file — pick a fresh path, and if one is in the way say so rather
  than replacing it.
- Several files can match one month (subscriptions have one per product id); the
  tool refuses to guess and lists them. Use `reports list`, then `--object`.

## Store listings

```bash
rollout play listing set --locale en-US --title "Example"
rollout play listing sync --dir metadata/android --images
```

`sync` reconciles a whole fastlane-layout directory: it previews a per-locale
plan, skips images whose SHA-256 already matches the store, and applies
everything in one edit — if any locale fails, none of it lands. Limits are title
30, short description 80, full description 4000 characters.

## Monetization

```bash
rollout play products --format table            # managed and one-time products
rollout play product get --id premium           # one-time product and options
rollout play product offers --id premium --purchase-option buy
rollout play product offer get --id premium --purchase-option buy --offer sale
rollout play product offer create --id premium --purchase-option buy --offer sale --from-file sale.json
rollout play product offer update --id premium --purchase-option buy --offer sale --from-file discount.json
rollout play product offer set-state --id premium --purchase-option buy --offer sale --state active
rollout play product offer cancel --id premium --purchase-option buy --offer preorder
rollout play product offer delete --id premium --purchase-option buy --offer winter
rollout play subscriptions --format table       # base plans and offers inlined
rollout play subscription get --id premium
rollout play convert-region-prices --price USD:4.99 --format table

rollout play product set --sku coins_100 --from-file product.json
rollout play product set-prices --id premium --purchase-option buy --price IN:INR:199
rollout play product purchase-option create --id premium --purchase-option permanent --from-file option.json
rollout play product purchase-option update --id premium --purchase-option weekend --from-file rental.json
rollout play product purchase-option set-regions --id premium --purchase-option permanent --from-file regions.json
rollout play product purchase-option set-state --id premium --purchase-option weekend --state inactive
rollout play product purchase-option delete --id premium --purchase-option seasonal
rollout play product create --id premium --from-file product.json
rollout play product update --id premium --from-file changes.json
rollout play product delete --id premium
rollout play subscription base-plan set-prices --id premium --base-plan monthly --price IN:INR:199
rollout play subscription base-plan create --id premium --base-plan quarterly --from-file plan.json
rollout play subscription base-plan update --id premium --base-plan monthly --from-file changes.json
rollout play subscription base-plan set-regions --id premium --base-plan monthly --from-file regions.json
rollout play subscription base-plan migrate-prices --id premium --base-plan monthly --from-file migrations.json
rollout play subscription base-plan set-state --id premium --base-plan monthly --state inactive
rollout play subscription base-plan delete --id premium --base-plan monthly
rollout play subscription offer create --id premium --base-plan monthly --offer trial --from-file trial.json
rollout play subscription offer update --id premium --base-plan monthly --offer trial --from-file tags.json
rollout play subscription offer set-state --id premium --base-plan monthly --offer intro --state active
rollout play subscription offer delete --id premium --base-plan monthly --offer trial
rollout play subscription create --id pro --from-file subscription.json
rollout play subscription update --id pro --from-file changes.json
rollout play subscription delete --id premium
```

Things to get right here, because the API is unforgiving and the words are
misleading:

- `convert-region-prices` takes one tax-exclusive price and uses Play's
  default product tax category. Check the category before comparing a quote
  with a specific product. Local prices include tax. USD and EUR other-region
  defaults exclude tax. Never apply the quote automatically.
- Both `set-prices` commands change only the named regions. Repeat `--price REGION:CURRENCY:AMOUNT`
  for each region, using its current currency. Show the old and new prices.
  If a requested price changes, preview again and get fresh approval.
- `product offers` reads one buy or rent option at a time. Get its exact
  ID from `product get`. If `truncated` is true, the list is incomplete.
  Never conclude that an offer is absent from a partial list. In MCP,
  pass each `next_page_token` back as `page_token` until absent. Use
  `play_get_product_offer` for the regional terms of a specific offer.
- **`product offer create` and `product offer update` take one confirmation.**
  Supply all three IDs separately from the JSON file. Review the kind,
  schedule, redemption limit, purchase option prices and regional terms.
  Supplied kind objects replace the full schedule and limit. Regions merge
  by code. List removals in `removeRegions`. Creation requires an unused ID
  and leaves the offer in draft. Pause external edits because Play can
  overwrite an offer created between the final check and submission.
  Preview again if the file or reviewed terms change.
- **`product offer set-state` takes one confirmation.** Check the parent
  option, offer kind, schedule and regional terms. Activate eligible drafts
  with `active`. Discounted offers and game rewards can also be deactivated
  with `inactive` and reactivated. Never substitute cancellation for
  deactivation of a pre-order. Avoid promising immediate availability.
- **`product offer cancel` cancels all associated pending orders.** Only an
  active pre-order before release qualifies. Show the package, product,
  option, offer, state, release time and impact before each of the two
  confirmations. Never guess an order count. If the outcome is unclear,
  inspect the offer before taking further action.
- **`product offer delete` permanently removes one draft offer.** Verify
  the package, product, option, offer, kind, state, timing and regional
  terms. Confirm twice with distinct tokens. If the parent, offer or
  pricing changes, preview again. Never substitute pre-order cancellation
  for deletion.
- **`product purchase-option set-state` affects every offer under the option.**
  Check the complete offer list and the buy or rent kind. Configure any
  planned pre-order before activating a draft buy option. Activating without
  one permanently prevents adding a pre-order to that option. Activation takes
  one confirmation. Deactivation takes two and stops new purchases through
  that option. An active pre-order blocks deactivation. Never cancel it
  automatically. A migrated `INACTIVE_PUBLISHED` option remains visible to
  older clients but cannot be purchased. Request only `active` or `inactive`.
- **`product purchase-option delete` takes two confirmations.** Only a
  draft option with at least one sibling qualifies. Check its prices and
  the complete list of offers. Every offer must be a draft. Use `--cascade`
  only with explicit approval to delete all listed offers. Pause external
  edits because a cascade can also delete offers added after the final check.
- **`product create` requires a new one-time product ID.** Pass the ID as
  `--id`. Put localized `listings` and `purchaseOptions` in the file. Each
  option needs a unique `purchaseOptionId`, one buy or rent kind, availability
  and local prices. Review all terms and the quoted regions version before
  confirming once. Pause external edits because Play can update a product
  created after the last absence check. Activate options separately.
- **`product update` edits an existing one-time product.** Supply changed
  fields only. Merge listings by `languageCode`, giving both title and
  description for new locales. Use `removeListings` for removals and retain
  at least one listing. Check `taxAndComplianceSettings` by region. Review
  the full `offerTags` and `restrictedPaymentCountries.regionCodes` replacements.
  Empty arrays clear those lists. Purchase options and offers inherit product
  tags. Verify the product's regions version and confirm once.
- **`product delete` permanently removes the whole one-time product and all
  purchase options.** Its ID cannot be reused. Review all listings, settings,
  options and prices. Any dependent offer or incomplete inventory blocks
  deletion. There is no cascade or automatic pre-order cancellation. Check
  for ongoing campaigns and experiments. Pause external edits and get
  separate approval for each of the two confirmations.
- **`product set-prices` targets one existing one-time product option.**
  Use `product get --id ID` to check the option ID, regional prices and
  availability. Always pass `--purchase-option`, even for a single option.
  Verify the buy or rent kind and the product's regions version in the preview.
  Avoid concurrent edits from Play Console or a different state directory.
- **`product purchase-option create` adds one option to an existing product.**
  Pass IDs as flags. Include one of `buyOption` or `rentOption` plus initial
  `regionalPricingAndAvailabilityConfigs` in the file. Verify the local
  prices and parent regions version. Confirm once. Activate separately.
- **`product purchase-option update` preserves the option kind and state.**
  Supply changed settings only. Empty `expirationPeriod` clears the rental
  consumption limit. `offerTags` replaces the option's tags and `[]` clears
  them. Check withdrawal rights and inherited tags before confirming once.
- **`product purchase-option set-regions` keeps the option's global state.**
  Put `regionalPricingAndAvailabilityConfigs` or `newRegionsConfig` in the
  changes file. Supply availability and a full local price for new regions.
  Future defaults use USD and EUR. Use `NO_LONGER_AVAILABLE` only to disable
  a previously `AVAILABLE` setting. Review prices, availability and the
  product's automatic regions version before confirming once.
- **`subscription base-plan set-prices` keeps legacy renewal prices.**
  Prepaid top-ups count as new purchases. Prices may take a few hours to
  propagate. For older subscription catalogs, use `--regions-version YYYY/MM`
  to override Play’s current version.
- **`subscription base-plan create` adds a draft plan.** Supply one plan
  type, billing period and initial regional terms. Check the prices and
  regions version even with `--regions-version YYYY/MM`. Confirm once.
  Activate separately.
- **`subscription base-plan update` preserves state and billing period.**
  Supply changed settings only. Check full tag replacements, explicit
  resets and `clearTransitionTarget` before confirming once. Use separate
  commands for regional changes, activation and deletion.
- **`subscription base-plan set-regions` controls new signups.** For
  example, `{"regionalConfigs":[{"regionCode":"DE","newSubscriberAvailability":false}]}`
  closes Germany while preserving its price. Specify availability for
  new entries and a local price when enabling an unpriced region. Creating
  `otherRegionsConfig` requires availability and USD and EUR prices. Supply
  each price in full. Rollout never converts prices automatically. Review
  regional terms and defaults, then confirm once. Existing subscribers
  keep their renewal prices.
- **`subscription base-plan migrate-prices` affects existing subscribers.**
  Use an active or inactive auto-renewing plan. Pass a JSON array with
  one entry per priced region, for example
  `[{"regionCode":"US","oldestAllowedPriceVersionTime":"2025-01-01T00:00:00Z","priceIncreaseType":"PRICE_INCREASE_TYPE_OPT_IN"}]`.
  Never infer the RFC 3339 cutoff or consent mode. Only cohorts strictly
  before the cutoff move. Show each target price, currency, cutoff, mode
  and current regions version. Prior prices and subscriber counts are unknown.
  Play notifies affected subscribers. Decreases apply at next billing,
  increases after notice. Opt-in requires acceptance to avoid cancellation.
  `PRICE_INCREASE_TYPE_OPT_OUT` requires a first opt-out increase in Play
  Console for the app and an in-app notice. Play can fall back to opt-in
  based on regional, frequency or amount limits. Before each approval, ask
  the operator to check for a migration already in progress. Rollout cannot
  detect overlap. For subscribers in both migrations, Play cancels the pending
  change and starts a new notice period for the replacement. Get two separate approvals.
  Report acceptance separately from billing completion. If submission is
  uncertain, check Play Console before any further action.
- **Deactivating does not cancel anybody.** It stops *new* subscribers. Everyone
  already on the base plan keeps their subscription and keeps being billed. Say
  this to the user before they confirm — it is the assumption they will have
  wrong. Deactivating a base plan takes **two** confirmations.
- **`subscription create` requires an unused ID.** Before preview and
  confirmation, wait for external Play edits using the same credentials to
  finish. Checking the default language opens a temporary edit. Include a
  titled listing for that language and optionally supply `basePlans` with
  unique `basePlanId` values and regional prices. Review the package, ID,
  listings, tax settings, payment restrictions, regions version and every
  plan and price. Confirm once. All plans start in `DRAFT`. Activate them
  separately. Check Play before retrying an uncertain submission.
- **`subscription update` edits an existing subscription.** Pass only
  changed fields in the file. Merge `listings` by `languageCode` and include
  a title for new locales. Use `removeListings` for non-default locales.
  Preview and confirmation of removals open a temporary Play edit. Wait
  for other clients using the same app and credentials to finish their
  edits first, including releases using other lock directories. In CI,
  share one private `ROLLOUT_EDIT_LOCK_DIR` across readers and writers.
  Review every removal and the full replacement lists for benefits and
  `restrictedPaymentCountries.regionCodes`. Empty arrays clear those lists.
  Verify regional `taxAndComplianceSettings` and the regions version before
  confirming once. Use `--regions-version YYYY/MM` for an older catalogue.
- **`subscription delete` permanently removes the subscription and all
  its base plans.** Check the app, listings, settings, plans and regional
  terms. Any offer or incomplete inventory blocks deletion. There is no
  cascade. Only subscriptions with no plans or all plans in `DRAFT` can
  proceed. Play rejects any history of a published plan, even if it is now
  inactive. Pause external edits and get approval for each confirmation.
- **`subscription base-plan delete` permanently removes one draft plan.**
  Check the app, subscription, plan ID, state and regional prices. Any
  dependent offer or incomplete offer inventory blocks deletion. There is
  no cascade. Get separate approval before deleting any eligible draft
  offer. Confirm the plan deletion twice with distinct tokens.
- **`subscription offer create` adds a draft to an auto-renewing plan.**
  `subscription offer update` keeps the existing state. Supply the three
  IDs separately from the JSON. Review the schedule, targeting, tags,
  markets, base prices, phases and regions version. Each phase must cover
  every offer market. Regional updates merge by code. Adding a market or
  removing one with `removeRegions` requires all phases in full. Supplied
  phases, targeting and tags replace each field in full. Clear tags with
  `offerTags: []` and use `clearTargeting`, `clearStartTime` or `clearEndTime`
  set to true for explicit removals. Pause external edits and confirm once.
- **A subscription offer is only live while its base plan is active**, so activating an
  offer under an inactive plan does nothing visible.
- **`subscription offer delete` permanently removes one draft offer.**
  Verify the app, subscription, base plan, offer ID, phases and regional
  terms. Active and inactive offers are ineligible. Confirm twice with
  distinct tokens. If the offer changed, preview again. Subscription
  prices, state changes, base plan and offer deletions share a local lock. Avoid
  concurrent edits from Play Console, other tools or another state directory.
- **`product set` replaces a legacy managed product's entire price map.** A
  region missing from the JSON file loses its price. The preview lists every
  add, change, and `REMOVED` region — read those lines out; they are the reason
  this write previews.
- Subscriptions are not in `products` and cannot be written with `product set`;
  they have their own commands. `rollout` says so if you try.
- Archiving a subscription is **not supported by Play's API** and has no command.
  Do not go looking for one.

Confirmation submits these writes directly to Play without an edit. Price
changes can take time to reach customers.

## Reviews

```bash
rollout play reviews --unanswered --max-stars 3
rollout play review reply --id <review-id> --text "…"
```

A reply is **public and immediate** — it is not staged in an edit like a
release. The preview quotes the review being answered; check it is the right one
before confirming. Replies are capped at 350 characters.

## Users and permissions

These act on the developer **account**, not on an app, so they need its numeric
id from the Play Console URL — `--developer-id`, `PLAY_DEVELOPER_ID`, or
`rollout config play set-developer-id`. If it is not configured, ask; never
guess it.

```bash
rollout play users --format table
rollout play user invite --email dev@example.com --apps com.example.app --app-permissions CAN_MANAGE_TRACK_APKS
rollout play user grant --email dev@example.com --package com.example.app --permissions CAN_MANAGE_TRACK_APKS
rollout play user revoke --email dev@example.com --package com.example.app
rollout play user remove --email dev@example.com
```

Play has two permission vocabularies that differ only by a `_GLOBAL` suffix:
account-wide ones go to `--permissions` on `user invite`, per-app ones to
`--app-permissions` there and to `--permissions` on `user grant`. Read the
preview: it lists the exact enums, and `user grant` **replaces** a user's
permissions on that app rather than adding to them.

`user revoke` and `user remove` take **two confirmations** — the API cannot say
afterwards what a removed grant held, so the preview is the only record. Copy it
somewhere before confirming.

## App-level utilities

```bash
rollout play internal-share --file app.aab       # install link, no track, no release
rollout play device-tiers create --file tiers.json
rollout play data-safety set --file data-safety.csv
```

`internal-share` hands back a link that installs the build — it ships to no
track, but the Publisher API cannot withdraw the link afterwards.
`data-safety set` has **no read counterpart**: Play offers no endpoint for the
current declaration, so it cannot be shown, diffed, or restored. Do not run it
unless the user has the CSV they mean to publish.

## Microsoft Store

`rollout microsoft …` talks to Partner Center. It edits the listings, images,
trailers, properties and packages of packaged (MSIX) apps. MSI and EXE apps work
differently; see below. It changes the price of packaged apps and reads that of
add-ons. Point the user to Partner Center to change an add-on.

```bash
rollout doctor microsoft               # is the sign-in working?
rollout microsoft apps --format table  # Store IDs, for --app
rollout microsoft listing --app 9NBLGGH4R315 --locale en-us
rollout microsoft listing set --app 9NBLGGH4R315 --locale en-us --release-notes "Faster startup"
rollout microsoft listing sync --app 9NBLGGH4R315 --dir metadata/microsoft --images
rollout microsoft packages upload --app 9NBLGGH4R315 --file Contoso.msixbundle --replace-all --rollout-percentage 10
rollout microsoft submission status --app 9NBLGGH4R315
rollout microsoft rollout set --app 9NBLGGH4R315 --percentage 50   # once it is live
```

- **Confirming sends the app to certification.** It is not a draft save. Show the
  user the preview, including its markets and publication lines, before you
  confirm.
- **One submission at a time.** The next change is refused until the current one
  is through, so put related changes into one `listing sync`.
- **Applied does not mean live.** Report the stage that `submission status`
  gives.
- If an error says the outcome of the commit is unknown, check `submission
  status` first. Do not repeat the command.
- Reads show the published version. A submission in progress appears as
  `pending_submission`.
- **Percentages are 1 to 100** here, not fractions as for Google Play.
- **An upload without `--rollout-percentage` reaches every customer at once.**
  Suggest a gradual rollout unless the user already decided.
- **A rollout blocks the next update** until `rollout finalize` (everybody gets
  the packages) or `rollout halt` (nobody else does). Neither can be undone, so
  ask the user which one. After a halt, new packages come first; other changes
  are refused until then.
- **`--flight <id>` makes `packages`, `rollout` and `submission status` act on a
  package flight**, which only reaches the people in its groups. `microsoft
  flights` lists the IDs. Without the flag, an upload goes to the customers of
  the app, so never leave it out when the user asked for a beta or test build.
- A new flight needs the IDs of known user groups, which only Partner Center
  shows. Ask the user for them.
- **`microsoft addons` lists add-ons, and `microsoft pricing --app ID` or
  `--addon ID` shows a published price.** Quote amounts only from its output or
  from `pricing tiers --app ID --market US`, never from a tier's number. Add-ons
  have no amounts. Status `unknown` means the API cannot read the price, not that
  the app is free. Pass on the notes: free-form prices, scheduled changes and
  sales are never shown.
- **`microsoft pricing set` changes what customers pay.** Look up the tier with
  `pricing tiers`, and show the user the whole preview with its markets and
  amounts. A new `--base` reaches every market without a price of its own. Ask the
  user to check Partner Center for sales and scheduled price changes, which no
  command shows.
- Microsoft's API does not support subscriptions. `microsoft addons` cannot list
  the add-ons of an app that has one, and names that app in its message. That does
  not mean the app has no add-ons. `microsoft pricing --addon ID` still reads its
  one-time add-ons: ask the user for their Store IDs from Partner Center. For the
  subscription itself, send the user to Partner Center.
- A refusal about the app's price means the API cannot keep it. Do not look for
  a way around it: send the user to Partner Center.
- Leaving a field out keeps it. Empty one with `--clear <field>`.

**MSI and EXE apps** use `rollout microsoft exe …`. `--app` is the product ID, a
GUID the user finds in the app's address in Partner Center, and the account's
seller ID has to be configured. `microsoft apps` may not list these apps.

```bash
app=12345678-1234-1234-1234-123456789012
rollout microsoft exe details --app $app
rollout microsoft exe listing set --app $app --locale en-us --release-notes "Faster startup"
rollout microsoft exe packages --app $app    # installers and their IDs
rollout microsoft exe packages set --app $app --package <id> --url https://www.contoso.com/downloads/1.2/setup.exe
rollout microsoft exe submission submit --app $app
```

- **Reads show the draft**, not what is published. The API cannot show that.
- **Confirming an edit only saves the draft.** Make all the edits first, then
  submit once.
- **`submission submit` sends the whole draft**, including changes made in
  Partner Center. Show the user the full preview, and submit only when they ask
  for it. It takes two confirmations.
- **The user hosts the installers.** `exe packages set` needs an `https://`
  address with the version in it, and the file behind it must never change. Never
  make up an address. The IDs change after `packages add` and `packages delete`,
  so read them again.
- Partner Center downloads the installer after you confirm. Check that `exe
  submission status` says `ready_to_submit` before you submit.
- If an error says something could not be put back, tell the user what it names
  and do not submit.

If the sign-in is missing, ask the
user to run `rollout login microsoft` themselves. Never ask for the client
secret in the conversation.

## Command reference

Every command below is `rollout play <command>`; the shared ones (`confirm`,
`audit`, `doctor`, `config`) are `rollout <command>`.

**Reads**: `apps`, `tracks`, `releases`, `artifacts`, `listing`, `images`,
`details`, `testers`, `countries`, `device-tiers`, `users`, `edit status`,
`products`, `product get`, `product offers`, `product offer get`,
`convert-region-prices`, `subscriptions`,
`subscription get`, `reviews`, `review get`,
`vitals`, `vitals summary`, `errors`, `error reports`, `anomalies`,
`reports list`, `reports get`, `reports installs`, `reports ratings`.

**Microsoft Store reads**, run as `rollout <command>`: `microsoft apps`,
`microsoft listing`, `microsoft images`, `microsoft trailers`,
`microsoft details`, `microsoft packages`, `microsoft rollout`,
`microsoft flights`, `microsoft addons`, `microsoft pricing`,
`microsoft pricing tiers`, `microsoft submission status`, `microsoft exe listing`,
`microsoft exe images`, `microsoft exe details`, `microsoft exe packages`,
`microsoft exe submission status`.

**Microsoft Store writes** (preview then confirm): `microsoft listing set`,
`microsoft listing sync`, `microsoft images upload`, `microsoft images reorder`,
`microsoft images delete`, `microsoft trailers upload`,
`microsoft trailers reorder`, `microsoft trailers delete`,
`microsoft details set`, `microsoft pricing set`, `microsoft packages upload`,
`microsoft packages delete`, `microsoft rollout set`,
`microsoft rollout halt`, `microsoft rollout finalize`,
`microsoft flights create`, `microsoft flights delete`,
`microsoft exe listing set`,
`microsoft exe listing sync`, `microsoft exe images upload`,
`microsoft exe images reorder`, `microsoft exe images delete`,
`microsoft exe details set`, `microsoft exe packages add`,
`microsoft exe packages set`, `microsoft exe packages delete`,
`microsoft exe submission submit`.

**Writes** (preview then confirm): `upload`, `release create`, `release update`,
`release halt`, `release resume`, `release complete`, `promote`, `testers set`,
`countries set`, `deobfuscation upload`, `listing set`, `listing delete`,
`listing sync`, `images upload`, `images delete`, `details set`,
`product set`, `product create`, `product update`, `product delete`, `product set-prices`,
`product purchase-option create`, `product purchase-option update`,
`product purchase-option set-regions`,
`product purchase-option set-state`,
`product purchase-option delete`,
`product offer create`, `product offer update`, `product offer set-state`,
`product offer cancel`,
`product offer delete`, `subscription base-plan set-prices`,
`subscription base-plan create`, `subscription base-plan update`,
`subscription base-plan set-regions`,
`subscription base-plan migrate-prices`,
`subscription base-plan set-state`,
`subscription base-plan delete`, `subscription offer create`, `subscription offer update`,
`subscription offer set-state`, `subscription offer delete`,
`subscription create`, `subscription update`, `subscription delete`,
`review reply`, `internal-share`,
`device-tiers create`, `data-safety set`, `user invite`, `user grant`,
`user revoke`, `user remove`.

Run `rollout play <command> --help` for the flags. Full documentation is in the
repository's `docs/play.md`, with the CSV exports in `docs/reports.md`
and the Microsoft Store in `docs/microsoft.md`.

## Guard rails

The user may have configured limits that refuse a write outright:
`blocked_operations`, `max_rollout_fraction` (a cap on how far a rollout may
go), and `production_lock` (every production write takes two confirmations).
These are re-checked at confirm time. If one refuses a command, report what it
said — do not work around it.
