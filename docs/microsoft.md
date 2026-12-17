# Microsoft Store

How to connect `rollout` to Partner Center, and what it can do there today.

- [Prerequisites](#prerequisites)
- [Guided setup](#guided-setup)
- [Manual setup (CI)](#manual-setup-ci)
- [Checking the setup](#checking-the-setup)
- [Tool coverage](#tool-coverage)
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

This uses the
[submission API for packaged (MSIX) apps](https://learn.microsoft.com/en-us/windows/uwp/monetize/get-all-apps).
MSI and EXE apps have a separate API that cannot list apps, so do not read a
missing one as proof that it does not exist. Listings, releases and pricing are
not supported yet.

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
- **409 from Partner Center.** The API does not support apps that use mandatory
  app updates or Store-managed consumable add-ons.
- **The saved client secret belongs to another application.** The config or
  environment names a different client ID than the one that signed in. Sign in
  again, or set `MICROSOFT_CLIENT_SECRET`.

Error messages include Partner Center's correlation ID when there is one.
Microsoft support asks for it.
