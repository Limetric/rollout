# rollout

**Ship an Android release without opening Play Console.** `rollout` is the CLI
and MCP server that lets you (or your favorite AI agent) push a build to a
track, watch a staged rollout climb, halt it if things look wrong, and answer
"why did our crash rate spike" — all from a terminal instead of a maze of
dashboard tabs. Store listings and user reviews come along for the ride. It
talks straight to the Android Publisher and Play Developer Reporting APIs from
your own machine — no relay server sitting between you and your app's data.

It ships as a single binary with two front-ends over one shared set of tools:

- **CLI** — `rollout play releases`, `rollout play tracks`, `rollout play
  promote …`. Scriptable, pipeable into `jq`, usable in CI. This is what the
  bundled agent **skill** drives.
- **MCP server** — `rollout mcp` serves the same tools over stdio to MCP hosts
  (Claude Desktop, Cursor, …), so an agent can manage your release the same
  careful way you would.

```bash
rollout play releases --format table
```

```
track       | status     | version_codes | rollout_percent | name
------------+------------+---------------+-----------------+------
production  | completed  | ["41"]        |                 | 1.4.0
production  | inProgress | ["42"]        | 10              | 1.5.0
beta        | completed  | ["43"]        |                 | 1.6.0
```

Nothing mutates on the first ask. Every write — halting a rollout, promoting a
build, editing a listing — comes back as a preview and a confirm token first.
You (or the agent) apply it on purpose, or it expires.

## Platforms

| Platform | Setup guide | Surface |
| --- | --- | --- |
| Google Play | [`docs/play.md`](docs/play.md) | 83 tools — tracks, releases, listings, in-app products and subscriptions, reviews, Android vitals, and the CSV report exports |
| Microsoft Store | [`docs/microsoft.md`](docs/microsoft.md) | Listings, images, properties, packages and submission status of packaged (MSIX) apps and of MSI and EXE apps, plus trailers, gradual rollouts, package flights, and reading prices and add-ons for packaged ones. Prices cannot be changed yet |

Each store is set up on its own and you only need the ones you use. Another
store (App Store Connect is the obvious next one) is a set of new files rather
than an edit to the shared auth, config, and safety plumbing.

## Install

Three ways in, no wrong answer:

- **Homebrew** (macOS/Linux):

  ```bash
  brew install Limetric/tap/rollout
  ```

- **Prebuilt binary** — grab one from the
  [releases page](https://github.com/Limetric/rollout/releases/latest).

- **Build from source**:

  ```bash
  go build -o build/rollout .
  ```

## Quick start

```bash
rollout login play                              # guided setup + live check
rollout config play set-package com.example.app # so --package can be omitted
rollout play tracks
```

CI skips the wizard:

```bash
export PLAY_SERVICE_ACCOUNT_FILE=/path/to/key.json
export PLAY_PACKAGE_NAME=com.example.app
rollout doctor play
```

Don't forget to invite the credential in Play Console → **Users & permissions**
— authenticating isn't the same as having access. Details in
[`docs/play.md`](docs/play.md#prerequisites).

## Integrations

### As an MCP server

`rollout mcp` serves the same tools over stdio, under a platform prefix —
`play_tracks`, `play_releases`, `play_reviews`, … Point your host at the
binary and pass credentials through the environment, no config file needed:

```json
{
  "mcpServers": {
    "rollout": {
      "command": "rollout",
      "args": ["mcp"],
      "env": {
        "PLAY_SERVICE_ACCOUNT_FILE": "/path/to/key.json",
        "PLAY_PACKAGE_NAME": "com.example.app"
      }
    }
  }
}
```

A platform whose credentials don't resolve is skipped with a note on stderr
rather than taking the whole server down, so an unconfigured second store
never blocks the first. Microsoft Store tools use the `microsoft_` prefix and
[`MICROSOFT_*` variables](docs/microsoft.md#manual-setup-ci).

### As a Claude Code plugin

The repo bundles a skill (`plugins/rollout/skills/rollout/SKILL.md`) that
teaches an agent when and how to drive the CLI. If you installed `rollout` via
Homebrew and don't have the repo cloned, install it as a plugin instead:

```text
/plugin marketplace add Limetric/rollout
/plugin install rollout@rollout
```

### As a Codex plugin

Codex reads the same skill through its own plugin manifest. Install the
`rollout` binary using one of the [install options](#install), make sure it is
on your `PATH`, then add the plugin:

```bash
codex plugin marketplace add Limetric/rollout
codex plugin add rollout@rollout
```

Complete the [quick start](#quick-start) to configure Google Play access, then
start a new Codex thread to use the skill. For example: "What version is live
on production?"

### With the `skills` CLI

For any other agent the [`skills`](https://github.com/vercel-labs/skills) CLI
supports — Cursor, Gemini CLI, GitHub Copilot, OpenCode, … — install the same
skill straight from the repo. As with the plugins, the `rollout` binary has to
be installed and on your `PATH`:

```bash
npx skills add Limetric/rollout --skill rollout            # into the current directory
npx skills add Limetric/rollout --skill rollout --global   # for all directories
```

`skills` asks which agents to enable it for; pass `--agent <name>` to pick one
up front. Run `npx skills update` later to pull in the latest skill.

## Concepts

### Writes preview first

Every mutating call returns a preview and a confirm token before it touches
anything:

```bash
rollout play release halt --track production
# → preview + confirm token, valid for 10 minutes
rollout confirm <token>       # applies it (or re-run with --confirm <token>)
rollout audit                 # log of every write rollout has applied
```

A release write opens a fresh edit, mutates one
release, validates, and commits, deleting the edit on any failure, so nothing
is left half-staged. It also reads the track first and touches only the
release it names, so an in-progress rollout is never dropped by a write that
didn't mention it. Monetization writes go directly to Play. Irreversible
operations such as deleting a draft subscription base plan, a draft offer
on a one-time product or subscription, a listing or an image type require
a second confirmation.
So do halting a rollout, completing a production rollout and deactivating
or deleting a one-time product's purchase option. Deleting a draft option
with offers requires explicit `--cascade` approval for all its draft offers.
Deleting a whole one-time product takes two confirmations and removes all
its purchase options. Any remaining offer blocks product deletion.
Deleting a subscription also requires two confirmations, no remaining
offers and no history of a published base plan.
Cancelling a pre-order offer also requires
two confirmations because Play cancels all associated pending orders.

[Create a one-time product](docs/play.md#creating-a-one-time-product)
with localized listings, purchase options and local prices in one request.
Activate options separately after reviewing the new product.

Update [a one-time product](docs/play.md#one-time-product-metadata) or
[a subscription](docs/play.md#subscription-metadata) to change localized
listings, tax and compliance settings or payment restrictions. One-time
product tags also reach purchase options and offers in the billing library.

[Create or update a purchase option](docs/play.md#creating-and-updating-purchase-options)
to configure buy or rental terms. New options require separate activation.
Use [purchase option regions](docs/play.md#purchase-option-regions) to
set availability and prices for one buy or rent option.
[Create or update a base plan](docs/play.md#creating-and-updating-base-plans)
to configure auto-renewing, prepaid or installment terms on an existing
subscription. Activate new plans separately.
Use [base plan regions](docs/play.md#base-plan-regions) to control new
signups and set prices for current and future markets.
Changing a base plan's catalogue prices leaves existing subscribers on
their legacy prices. [Migrating legacy renewal prices](docs/play.md#migrating-legacy-renewal-prices)
requires two confirmations and triggers subscriber notifications from Play.

Guard rails are optional and off by default — a production lock, a rollout
percentage ceiling, a blocked-operations list — and they're re-checked at
confirm time, not just when the preview is issued. See
[`docs/play.md`](docs/play.md#guard-rails) for the full list.

### Where the refresh token lives

`rollout login play` writes the refresh token to a per-platform **token
store** (`0600`, under the config directory), never to `config.toml` and
never to an environment variable:

```bash
rollout doctor play                     # store location, writability, sign-in age
export ROLLOUT_TOKEN_STORE=/path/to/tokens   # containers/CI: mount a writable volume
```

A service-account JSON key skips the token store entirely and wins when both
credential modes are configured — it's what CI and Google's own docs
recommend for the Publisher API.

`rollout login microsoft` keeps the application's client secret in the same
store. CI passes it as `MICROSOFT_CLIENT_SECRET` instead.

### Defaults and output

```bash
rollout config play set-package com.example.app   # drop --package everywhere else
rollout play releases --format table               # or --format csv for a spreadsheet
rollout play vitals --metric crashrate --dimension versionCode | jq '.rows'
```

Reads print JSON by default, so they pipe straight into `jq`. Human-facing
output — `login`, `doctor`, `config show`, table headers, write previews — is
colored on a terminal and plain everywhere else, so scripts and `rollout
audit` stay byte-identical either way. Override with `--color always|never|auto`;
`NO_COLOR` and `TERM=dumb` are honored too.

## Documentation

- [`docs/play.md`](docs/play.md) — setup, tool coverage, release semantics, troubleshooting
- [`docs/microsoft.md`](docs/microsoft.md) — Microsoft Store setup, tool coverage, troubleshooting
- [`docs/reporting.md`](docs/reporting.md) — vitals metric sets, dimensions, thresholds
- [`docs/reports.md`](docs/reports.md) — the CSV report exports: installs, ratings, financials
- [`docs/name-map.md`](docs/name-map.md) — CLI ↔ MCP name map

See [`AGENTS.md`](AGENTS.md) for the contributor workflow and conventions.

## License

Apache-2.0. See [`LICENSE`](LICENSE).
