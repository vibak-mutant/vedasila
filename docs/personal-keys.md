# Personal access keys

The **Editing** grant also lets authorized editors register and remove
[workspaces through MCP](workspaces.md#manage-workspaces-through-mcp).

Readers who sign in to the [web interface](web.md) through
[single sign-on](web.md#single-sign-on) can make named keys for their own MCP
clients, instead of sharing `MCP_API_KEY`. A key belongs to one account, opens
search, reading or both and stops working when the account is disabled or leaves
the group. Accounts which you name can also make keys that
[edit documents](#let-chosen-accounts-edit). The feature is off by default.

Keys are for people. An integration signs in as itself with the OAuth
`client_credentials` grant and sends its access token to `/mcp`, see
[access boundaries](configuration.md#access-boundaries). VedaSila creates no
service accounts and gives them no keys.

## Turn it on

Personal keys need PostgreSQL, OAuth for `/mcp`, the web interface with single
sign-on, and Keycloak as the provider. Add to that configuration:

| Setting | Meaning |
| --- | --- |
| `VEDASILA_PERSONAL_KEYS` | `true` offers personal keys. Default `false`. |
| `VEDASILA_PERSONAL_KEYS_GROUP_PATH` | Full path of the Keycloak group whose direct members may use keys, for example `/kb-readers`. |
| `VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_ID` | Client with which the server looks up accounts. It must differ from the client of the web interface. |
| `VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_SECRET` | Its secret. Keep it in your secret store. |
| `VEDASILA_PERSONAL_KEYS_STATUS_SCOPES` | Optional. Scopes which the server requests with the token of that client, separated by spaces or commas, for example `kc-admin-api`. Default: none. They do not affect the sign-in of readers. |
| `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS` | Optional. Accounts whose keys may [edit documents](#let-chosen-accounts-edit): exact OIDC subjects (`sub`), separated by commas. Default: empty, nobody. |

All but the last two are required. With an incomplete configuration the server does not
start. While the feature is off, the other settings are ignored.
`OAUTH_ISSUER` must be the address of a realm, such as
`https://id.example.org/realms/docs`, over HTTPS (HTTP on loopback only). The
`master` realm is refused.

**In Keycloak** create a confidential client in the same realm for the lookups:

- Turn on service accounts and turn off the standard flow and direct access
  grants.
- Let its service account read the members of the group and nothing else. Where
  the realm has fine-grained admin permissions, allow it `view` and
  `view-members` on that one group and give it no role of `realm-management`.
  Only where that is not possible give it the role `view-users`, which opens all
  accounts of the realm, and no other.
- If the Admin API accepts only tokens with the scope `kc-admin-api`, assign that
  scope to the client as optional and set
  `VEDASILA_PERSONAL_KEYS_STATUS_SCOPES=kc-admin-api`. Keycloak 26.8.2 answered
  `401` to both lookups while the scope was not requested.
- The server must reach the token endpoint and `/admin/realms/<realm>/users/`
  under the address of the issuer. The browser does not need the latter.

With permissions on the group only, Keycloak answers `403` for every account
outside it. That is expected: VedaSila refuses such an owner like one who is not a
member. Do not widen the permissions because of it. If members are refused too,
check the permissions on the group.

The clients of the web interface must return the same `sub` in the ID token and
the access token. Tokens of a provider which leaves `sub` out of the access token
start a session as before, but without the profile.

The subject must also equal the Keycloak user ID returned by the Admin API.
If a mapper replaces that ID with a username or a pairwise identifier,
VedaSila cannot verify the owner and refuses the key.

Each membership check reads at most ten pages of 100 groups. If the configured
group is missing from those pages, the check denies access even if a later
page would contain it. For accounts with many memberships, restrict the
status client's visibility to the relevant group and verify the result.

Two group settings are independent of each other:

| Setting | Applies to | Checked |
| --- | --- | --- |
| `VEDASILA_PERSONAL_KEYS_GROUP_PATH` | personal keys | when a key is made and on each request, against direct membership in Keycloak |
| `VEDASILA_WEB_OIDC_GROUP`, if set | the web interface | at sign-in and when the provider [confirms a new key](#confirmation-by-the-provider), against the claim `groups` of the access token issued for it |

With both set, making a key needs both. A key that exists is checked against the
first only: leaving the group of the web interface does not stop it.

Membership of a subgroup does not count. Access tokens and service accounts sent
as `Authorization: Bearer` keep their rules: neither group applies to them.

## Let chosen accounts edit

> **Warning.** A key with editing access creates, changes and **deletes** files.
> Each call commits and pushes at once to the configured remote and branch of the
> source, without a review by VedaSila. It reaches every Git source whose
> credential can write, not a selected one.

Editing with personal keys has a switch of its own, off by default. List the
accounts and restart the server:

```dotenv
VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS=<sub of the first account>,<sub of the second account>
```

- An entry is the exact `sub` of an account at the current `OAUTH_ISSUER`, which
  is its Keycloak user ID. There are no wildcards, and names, email addresses and
  groups do not match.
- The list adds a condition and replaces none: the account must still be enabled
  and a direct member of `VEDASILA_PERSONAL_KEYS_GROUP_PATH`.
- The sources need a [credential with write access](configuration.md#write-access).
  Check their `url` and `branch` first. To keep a source read-only, give it a
  credential which cannot write. Branch protection and server hooks apply.

The two switches do not affect each other:

| Credential | Editing is opened by |
| --- | --- |
| Shared `MCP_API_KEY`, OAuth access token | `MCP_ENABLE_WRITES=true` only |
| Personal key | an owner in `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS` and a key made with editing access, also with `MCP_ENABLE_WRITES=false` |

Existing keys never gain editing. A listed reader makes a new key and chooses
editing for it.
An existing key with Editing can also manage catalog workspaces.

The list is read at startup, so a change applies after a restart of every
replica. During a rolling update the old replicas still use the old list. Once
an account is off the list, its keys with editing are refused as a whole,
including their search and reading. Its other keys keep working. If the account
returns to the list, those keys work again unless they expired or were revoked.

To stop an editing key without a restart, let its owner revoke it, or disable the
account or remove it from the group in Keycloak, which stops all its keys. None of
this undoes commits or stops a write which has already started. Revert unwanted
commits in Git.

## Make and revoke a key

Open **Profile** in the header, `/ui/profile`. Sessions from before the feature
was switched on, and those started with the API key, name no account and lead to
a new sign-in.

1. Give the key a name, a lifetime of 1 to 365 days or 0 for no expiration (the default) and its
   access. The form is there at once, without another sign-in.
2. Send the form. Your browser then
   [confirms your session at Keycloak](#confirmation-by-the-provider) by itself.
3. Copy the key. It is shown once. The database holds its SHA-256 digest only.
   Sending the form again makes no second key.

| Access | Tools |
| --- | --- |
| Search | `search_documents`, `search_all`, `search_archive`, `search_research`, `search_headings` |
| Reading | `get_document`, `get_toc`, `read_section`, `browse_documents`, `list_documents`, `regex_scan` |
| Editing, only for [listed accounts](#let-chosen-accounts-edit) | `create_document`, `update_document`, `delete_document`, `patch_section`, `insert_section` |

The three are independent: editing includes neither search nor reading. An editing
client normally needs reading too, for the revision of a file and the headings of
its sections. Give editing its own key with a short lifetime.

Search results contain fragments of documents, so a key for search alone also
discloses text. Maintenance and reindexing, and any tool a later release adds,
stay closed to personal keys whatever `MCP_ENABLE_WRITES` and
`MCP_ENABLE_MAINTENANCE` say.

An account can have 20 keys which are neither expired nor revoked. The form for
one more answers `422` and makes no key. Keys with editing whose owner is no
longer [listed](#let-chosen-accounts-edit) do not work but still count. To make
room, revoke a key you do not need or wait until one expires.

### Confirmation by the provider

When the form is sent, the browser goes to the same Keycloak provider with
`prompt=none`, which checks for a live session without showing a sign-in page.
While that session is live you enter no password, however long ago you signed in.

No key is made if Keycloak cannot confirm a session without asking you something,
if it names another account than the web session, or if the check cannot be
carried out. In the first two cases sign in through single sign-on with the
account that is to own the key, then send the form again.

If `VEDASILA_WEB_OIDC_GROUP` is set, the access token of the confirmation must
name that group too, as at sign-in. Otherwise no key is made.

The request waits in a cookie meanwhile, under the same
[limits](web.md#single-sign-on) as a sign-in: the oldest open sign-ins in other
tabs may give way to it. If cookies of other applications leave no room, the
profile says so and the browser does not go to Keycloak.

A browser keeps one waiting request. If you send several forms at once, for
example from different tabs, the request whose answer from VedaSila reaches the
browser last replaces those still waiting. That need not be the form sent last.
Only this request can still be confirmed. The replaced ones make no key and the
profile says so. Send those forms again one by one. Keys already made stay valid.

The confirmation comes on top of the other checks: the web session and the form
must be valid, and the account must be enabled, in the group and
[listed](#let-chosen-accounts-edit) if the key is to edit. Viewing and revoking
keys need no confirmation.

### List and revoke

The list shows the public beginning of each key, its state, when it was
made and last used (to the minute) and when it expires. Readers see their own
keys only. **Revoke** ends a key for every request that follows. To rotate a key,
make a new one, change the client and revoke the old one.

## Connect a client

Copy the MCP address from **Personal access keys** in VedaSila. Replace
`https://kb.example.org/mcp` in the examples with that address. Set
`VEDASILA_PERSONAL_KEY` in the environment that launches your client, using
your local secret manager. Keep the actual key out of configuration files
and version control.

### Codex

Add the following to `~/.codex/config.toml`.

```toml
[mcp_servers.vedasila]
url = "https://kb.example.org/mcp"
env_http_headers = { "X-Api-Key" = "VEDASILA_PERSONAL_KEY" }
```

Start a new Codex session and run `/mcp` to check the connection. See the
[Codex MCP configuration guide](https://developers.openai.com/codex/mcp).

### Claude Code

Add the following to `.mcp.json` at the project root. If the file already
contains servers, add `vedasila` to the existing `mcpServers` object.

```json
{
  "mcpServers": {
    "vedasila": {
      "type": "http",
      "url": "https://kb.example.org/mcp",
      "headers": {
        "X-Api-Key": "${VEDASILA_PERSONAL_KEY}"
      }
    }
  }
}
```

Start Claude Code from the project, approve the project MCP server if prompted
and run `/mcp` to check the connection. See the
[Claude Code MCP guide](https://code.claude.com/docs/en/mcp).

### Verify access

With a key that has **Search**, ask the client to call `search_documents`.
For **Reading**, ask it to call `get_document` or `read_section` on a result.
If the installation serves several workspaces, follow
[workspace selection](workspaces.md#choose-a-client-in-mcp-requests).

Send only the personal key for this connection. A personal key is valid only
on `/mcp`. Browser sign-in and maintenance routes use separate credentials.

Every request is checked by itself, including those of a long MCP connection:
the key, then the account and its groups in Keycloak. An `Mcp-Session-Id` carries
no rights and is ignored. There is no server stream, so `GET /mcp` answers `405`,
which the streamable HTTP transport allows.

| Answer | Reason |
| --- | --- |
| `400` | Another credential was sent along with the key. Send one only. |
| `401` | The key is malformed, unknown, expired or revoked, or the account is gone, disabled, a service account or outside the group. Also a key with editing whose owner is no longer [listed](#let-chosen-accounts-edit). |
| `405` | Another method than `POST`. |
| `503` | The database or Keycloak could not be asked. The request is refused, not let through. Try again after `Retry-After`. |

Acceptance is never remembered, so a change of the account in Keycloak applies to
the next request. A refusal of an account is remembered for up to five seconds: a
reader who has just been added to the group may have to wait that long. At most
eight accounts are looked up at once, a check takes six seconds at most, and
after a failure Keycloak is left alone for a second. These limits hold for each
process.

## Operate

`mcp_kb_personal_key_checks_total{outcome}` counts the checks. Watch
`unavailable` for trouble with Keycloak or its client, such as a missing scope,
and `unknown`, `revoked` and `denied` for clients which keep trying. The log
records the issue, the revocation and refusals with the public identifier of the
key, never the key, its name or the account.

The outcome `denied` has two causes, which the `reason` of the log message
`personal key refused` tells apart:

- `denied`: the directory check refused the account.
- `not_editor`: the key has editing and its owner is no longer
  [listed](#let-chosen-accounts-edit). Keycloak was not asked.

The metric covers requests to `/mcp` only. A refusal to make a key is not counted
in it. Failed [confirmations](#confirmation-by-the-provider) count in
[`mcp_kb_ui_login_failures_total`](web.md#single-sign-on).

An edit is logged and counted like [other writes](operations.md#writes). The
trailer `mcp-actor` of its commit is `personal-key:` with the public identifier
of the key, so the Git history shows which key made it.

The table `personal_access_keys` is created when the server first starts with the
feature on. The recorded schema version does not change, so an earlier release
starts with the same database.

**Another issuer** in `OAUTH_ISSUER` makes all existing keys invalid. They are
valid again if the former issuer returns, unless they expired or were revoked.

### Switch off or roll back

Neither a setting nor a rollback deletes or revokes keys. What a key opens
depends on the server which then runs. A change applies once every replica has
restarted:

| Server which then runs | Keys without editing | Keys with editing |
| --- | --- | --- |
| This release, `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS` empty | work | refused as a whole |
| Any release with `VEDASILA_PERSONAL_KEYS=false` | refused | refused |
| An earlier build with personal keys but without editing, feature on | work | cannot edit, even with `MCP_ENABLE_WRITES=true`. **Any search and reading they have works**, also for an owner who is off the list, because that build ignores the list. A key for editing alone is accepted but opens no tool. |
| A release without personal keys | refused | refused |

Lifetimes go on meanwhile. When this release returns with its settings, the keys
work as before, editing included, unless they expired or were revoked. Revoke
first what must not come back. Revoking is final and keeps the row. The profile,
where owners revoke, is there only while the feature is on.

To roll back to a build with personal keys but without editing:

1. Empty `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS` and restart every replica. From
   then on nobody can make or use a key with editing.
2. Revoke the keys with editing if their search and reading must not work on the
   earlier build, or if their editing must not return later. Each owner can do it
   in the profile. To revoke those of all owners, run this in the database:

   ```sql
   UPDATE personal_access_keys SET revoked_at = clock_timestamp()
   WHERE revoked_at IS NULL AND 'edit' = ANY (scopes);
   ```

3. Start the earlier build. To refuse all personal keys there, start it with
   `VEDASILA_PERSONAL_KEYS=false`.

A release without personal keys refuses them without these steps. Before such a
rollback revoke only what must not come back.

To give up personal keys for good, revoke the active ones, set
`VEDASILA_PERSONAL_KEYS=false`, restart every replica and run
[the down migration](../migrations/personal_keys.down.sql) by hand. It deletes
the table and refuses while there are active keys.

To stop accepting the shared key as well, leave `MCP_API_KEY` empty. OAuth then
serves integrations. With Helm see
[without the shared key](../charts/vedasila/README.md#without-the-shared-key).
A scheduled smoke check (`MCP_SMOKE_PROFILE`) still needs `MCP_API_KEY`.
