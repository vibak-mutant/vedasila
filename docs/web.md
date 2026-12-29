# Web interface

VedaSila can show the documents of its sources in a browser. The pages are
rendered on the server from the same files that MCP reads, and they can be
[searched](#search) as with MCP. The interface does not edit documents and has no
maintenance actions. Where they are switched on, readers manage their
[personal access keys](personal-keys.md) for MCP clients in it. Accounts which you
list can make keys there that [edit through MCP](personal-keys.md#let-chosen-accounts-edit),
and can [add workspaces](workspaces.md#add-a-workspace-in-the-web-interface).

### Try it with Compose

Run `docker compose up -d` and follow the [quick start](quickstart.md). Upgrade both the engine and the demo Git server together. The 1.0.0 server cannot serve the shallow clones used by 1.1.0.


## Turn it on

The interface is off by default. Set `VEDASILA_WEB=true`, restart the service
and open `/ui/` on the same origin as `/mcp`, for example
[http://127.0.0.1:8000/ui/](http://127.0.0.1:8000/ui/). The Compose demo turns
it on. With Helm set `webEnabled: true`.

| Setting | Meaning |
| --- | --- |
| `VEDASILA_WEB` | `true` serves the interface. Default `false`. |
| `VEDASILA_WEB_SESSION_KEY` | Secret of at least 32 characters which encrypts the session cookie, for example from `openssl rand -base64 32`. Keep it in your secret store. |
| `VEDASILA_WEB_SESSION_TTL` | Lifetime of a sign-in as a Go duration, default `12h`. |
| `VEDASILA_WEB_TRUSTED_PROXIES` | CIDR blocks of your reverse proxies, separated by commas, see [behind a reverse proxy](#behind-a-reverse-proxy). Empty by default. |
| `VEDASILA_WEB_OIDC_*` | Sign-in through an OpenID provider, see [single sign-on](#single-sign-on). Off by default. |

Without `VEDASILA_WEB_SESSION_KEY` the server creates a key for each process and
logs a warning. Sessions then end on every restart and one replica does not
accept the sessions of another. Set the key for anything but a single local
instance.

## Sign in

Readers sign in with the API key of `MCP_API_KEY`, through an
[OpenID provider](#single-sign-on), or with either if both are configured. For
the demo, transfer the
contents of `/run/api/key` from the `vedasila` container directly to your local
clipboard. For example, on macOS run
`docker compose exec -T vedasila cat /run/api/key | pbcopy`. Paste it into the
form, then clear your clipboard. Avoid shared clipboard services and clipboard
history when handling credentials.

The interface grants no more than the MCP endpoint. Without a session it shows
no document, title or folder. With `MCP_AUTH_DISABLED=true` and no other
authentication, `/mcp` is open and the interface asks for no sign-in either. An
installation with OAuth only and no API key needs single sign-on.

Over a network use HTTPS. Plain HTTP works for loopback addresses such as
`localhost`. A sign-in over plain HTTP from another address is refused: a browser
which sends an `http` origin would drop the cookie. `X-Forwarded-Proto: https`
overrides that only from an address in `VEDASILA_WEB_TRUSTED_PROXIES`.

### Single sign-on

The interface can sign readers in through the provider which issues the tokens
for `/mcp`. The sign-in page then has a button which leads to the provider and
back to the requested page and section. Without these settings there is no
button.

| Setting | Meaning |
| --- | --- |
| `VEDASILA_WEB_OIDC_CLIENT_ID` | Client of the interface at the provider. |
| `VEDASILA_WEB_OIDC_CLIENT_SECRET` | Its secret. Keep it in your secret store. |
| `VEDASILA_WEB_OIDC_REDIRECT_URL` | Public address of `/ui/login/oidc/callback`, for example `https://kb.example.org/ui/login/oidc/callback`. HTTPS, or HTTP on loopback. |
| `VEDASILA_WEB_OIDC_GROUP` | Optional. Only members of this group sign in or get a [new personal key](personal-keys.md#confirmation-by-the-provider) confirmed. |

The first three belong together: a part of them stops the start. They need
[OAuth for `/mcp`](configuration.md#access-boundaries), whose settings also
decide who may read:

```sh
OAUTH_ENABLED=true
OAUTH_ISSUER=https://id.example.org/realms/docs
OAUTH_AUDIENCE=https://kb.example.org/mcp
OAUTH_REQUIRED_SCOPES=kb.read
VEDASILA_WEB=true
VEDASILA_WEB_OIDC_CLIENT_ID=vedasila-ui
VEDASILA_WEB_OIDC_REDIRECT_URL=https://kb.example.org/ui/login/oidc/callback
VEDASILA_WEB_OIDC_GROUP=kb-readers
# From your secret store: VEDASILA_WEB_OIDC_CLIENT_SECRET, VEDASILA_WEB_SESSION_KEY
```

**At the provider** register a confidential client:

- Allow the authorization code flow with PKCE (`S256`) and register exactly the
  redirect URL above.
- The issuer must offer OpenID Connect Discovery under the address in
  `OAUTH_ISSUER`, for the browser and the server alike. The server needs to
  reach its discovery, token and key endpoints.
- The access tokens of this client must be JWTs signed with RS256, RS384 or
  RS512 which name `OAUTH_AUDIENCE` in `aud`. The interface sends no `resource`
  parameter, so configure the audience at the client. In Keycloak add an
  audience mapper.
- Allow the client the scopes of `OAUTH_REQUIRED_SCOPES`. The interface requests
  them together with `openid`.
- To show the reader's full name in a tooltip, include the `name` claim in the
  ID token. If it is absent or blank, the tooltip falls back to the username or
  email. It is the tooltip of **Profile**, or of **Sign out** where personal keys
  are not configured, and is populated when the reader signs in.
- For `VEDASILA_WEB_OIDC_GROUP` the access token must list the groups in the
  claim `groups`. The name has to match exactly. A Keycloak group mapper with
  the full path gives `/kb-readers`, not `kb-readers`.

**What is checked.** The server exchanges the code itself. The ID token must be
signed by the provider, issued for this client, current and belong to this
sign-in. The access token must pass the same checks as a token sent to `/mcp`:
issuer, signature, audience, lifetime and scopes. The group restricts the web
interface only: a reader outside it is refused there, but can still use `/mcp`
with a valid token. Both tokens are dropped after the sign-in. The browser never
gets them. The confirmation of a new personal key repeats these checks, the group
included. Requests with a personal key do not check this group but
[the one for personal keys](personal-keys.md#turn-it-on).

A sign-in has to finish within ten minutes in the browser and at the address
where it began. Up to three can be open in different tabs; a further one ends
the oldest. Open the interface at the host of the redirect URL, as the cookies of
another host are not found.

The requested address waits in a cookie meanwhile, compressed. Search addresses
with the longest query and the usual pages and sections fit in any language. The
limits are 4,096 characters of the escaped address with its section, and 2,400
bytes for the cookie, which hold about 1,400 characters of random letters and
several times as many of escaped text. A longer address returns to its page
without the query and section, or to the start page if the page alone is too
long. Cookies which other applications set for the same host leave less room:
all cookies together are kept within 8,000 bytes, a common limit of proxies, and
older open sign-ins give way first. If the cookies of other applications leave no
room even for the start page, single sign-on does not begin: the sign-in page
asks the reader to open a private window or to clear the cookies of the site.
Cookies of other applications are never removed, and the form for the API key
stays available. The redirect to the sign-in repeats the
address with its percent signs escaped. If a proxy answers `502` to addresses
longer than about 2,000 characters, enlarge its buffer for response headers, in
nginx `proxy_buffer_size 8k`.

**When it fails** the reader returns to the sign-in page with a short message.
The log and `mcp_kb_ui_login_failures_total` name the reason:

| Reason | Check |
| --- | --- |
| `oidc_state` | The sign-in took too long, was repeated, or began at another host or in another browser. |
| `oidc_provider` | The provider refused, or answered for another issuer. See its log. |
| `oidc_unavailable` | Discovery, token or key endpoint out of reach or failing, or discovery names another issuer. It is tried again after five seconds. |
| `oidc_exchange` | The provider rejected the code: client secret, redirect URL or PKCE. |
| `oidc_id_token` | Signature, issuer, client or lifetime of the ID token. Compare the clocks. |
| `oidc_access_token` | The access token is no JWT, or `/mcp` would refuse it: most often `OAUTH_AUDIENCE` is missing in `aud`. |
| `oidc_scope` | A scope of `OAUTH_REQUIRED_SCOPES` is missing. |
| `oidc_group` | The group is missing in the claim `groups` of the access token. |
| `oidc_cookies` | Other applications on the same host set about 7 KB of cookies or more. Shorten them or give the interface a host of its own. |
| `oidc_login_required` | New personal key: the provider could not confirm a session without asking the reader (`login_required`, `interaction_required`, `consent_required` or `account_selection_required`). |
| `oidc_account` | New personal key: the provider named another account, or the web session changed or ended meanwhile. |
| `oidc_key_request` | New personal key: the request took too long, was replaced by a later one, belongs to another browser or was already used, also when the page with the new key is loaded again. |

The [confirmation of a new personal key](personal-keys.md#confirmation-by-the-provider)
returns to the profile instead. It counts when the browser comes back from the
provider without a confirmation, under the last three reasons, `rate_limited` or
any of the others except `oidc_state` and `oidc_cookies`. A request which does
not get as far as the provider, because discovery fails or its cookie has no
room, is answered in the profile with `503` or `400` and does not count here. An
ordinary sign-in counts in both cases.

With Compose put the settings into an override file, as `compose.yaml` passes
only the variables it names:

```yaml
# compose.override.yaml
services:
  vedasila:
    environment:
      OAUTH_ENABLED: "true"
      OAUTH_ISSUER: https://id.example.org/realms/docs
      OAUTH_AUDIENCE: https://kb.example.org/mcp
      VEDASILA_WEB_OIDC_CLIENT_ID: vedasila-ui
      VEDASILA_WEB_OIDC_REDIRECT_URL: http://127.0.0.1:8000/ui/login/oidc/callback
      VEDASILA_WEB_OIDC_CLIENT_SECRET: ${VEDASILA_WEB_OIDC_CLIENT_SECRET:?}
```

For Helm see the [chart](../charts/vedasila/README.md#single-sign-on).

### Sessions

The session is an encrypted and authenticated cookie. The server stores nothing.
The cookie is `HttpOnly`, `SameSite=Lax`, limited to `/ui/` and `Secure` behind
HTTPS. A TLS proxy should pass `X-Forwarded-Proto: https`. The cookie is not
accepted by `/mcp` and does not itself permit a change of documents. With
[personal access keys](personal-keys.md) it also holds the account of the reader.

- Signing out removes the cookie from that browser. A copy of it stays valid
  until it expires, because there is no list of sessions to delete from.
- Changing `MCP_API_KEY` ends every session started with the old key.
- Changing the issuer, client ID, audience, required scopes or group ends every
  session started through the provider, as does switching single sign-on off. A
  new client secret does not.
- A session started through the provider lasts for `VEDASILA_WEB_SESSION_TTL`,
  whatever happens to the account meanwhile: a reader who is blocked or leaves
  the group keeps access until then. Choose a lifetime you can accept, and
  change `VEDASILA_WEB_SESSION_KEY` to end all sessions at once.
- Signing out ends the session of the interface, not that of the provider.
- Changing `VEDASILA_WEB_SESSION_KEY` ends every session.
- A shorter `VEDASILA_WEB_SESSION_TTL` also applies to sessions already issued.

After ten failed attempts an address has to wait, then it may try once every six
seconds. IPv6 addresses of one /64 count together. Sign-ins which the provider
or its tokens fail count too. The count is kept by each
process. Client addresses are not logged.

### Behind a reverse proxy

The address counted is that of the connection. Behind a reverse proxy it is the
proxy's, so all readers share one limit and anybody who fails ten times locks
out the others. Name the proxies to count each reader by itself:

```sh
VEDASILA_WEB_TRUSTED_PROXIES=192.0.2.10/32,2001:db8:1::/64
```

A single address is a `/32` or `/128` block. For a connection from one of these
blocks the server reads `X-Forwarded-For` from the right and counts the first
address which is not a trusted proxy. The header of any other connection is
ignored, and so is everything left of that address. Every proxy in the chain
must append the address it was called from and has to be listed. List proxies
only: an address in these blocks may claim to be any client. This limit does not
apply to `/mcp`, so also limit requests at the proxy if the service is public.

## Read documents

![The sample handbook in the web interface](images/web.png)

The tree on the left follows the folders of the repository, or the
[menu of `mkdocs.yml`](#menu-from-mkdocsyml) if there is one, and loads a folder
or section when you open it. The arrow before its name points right while it is
closed and down while it is open. A page is named after its first level one heading,
or after its file, unless that menu names it. The sidebar hides two-digit sort
prefixes followed by a space in automatically named folders, keeping prefixes
where sibling names would become equal. A name longer than 200 characters,
also that of a file or folder, is cut with an ellipsis in the tree, the
breadcrumbs, the window title, folder listings, the titles of search results and
the list of sections. The heading on the page and the address stay whole. The
page in the middle has breadcrumbs, and **On this page** lists its sections. On
narrower screens that list moves above the text, and on phones the tree opens
with the menu button.

`/ui/` opens `index.md` or `README.md` of the first configured repository, or the
first page of its tree. With several repositories a switcher in the header, on a
phone at the top of the menu, chooses between them.

Every page and section has a permanent address such as
`/ui/r/handbook/guides/setup.md#inspection`. It contains the repository name and
the path below the configured `path` of the source. The address opens in a new
tab with the same session. Without one you sign in and arrive at that page.

The interface shows the files that the source serves: the configured `path`,
`extensions` and `exclude` rules apply, and symbolic links and submodules are not
followed. A file in another format than Markdown is shown as plain text. Pages
reflect the current clone, which can be newer than the search index. One file
outside these rules is read, the [`mkdocs.yml`](#menu-from-mkdocsyml) above the
configured `path`.

Pages and folders in the [`corpus_roots`](search.md#search-scopes) of a source
are marked **Research** or **Archive** in the tree and above the page, by the
same rules as search uses. A section of a menu is marked when all its pages
belong to one of them.

While a repository is indexed for the first time, is empty or cannot be read, the
page says so. A repository without a commit is empty. A configured `path` or
`branch` which does not exist counts as unreadable. If there is no local clone
and creating one fails, visits within the next 15 seconds do not try again. The
interface is available in English, Russian, Spanish, French and German. It
starts in a supported language from the browser's preferences. Use the
language button next to the theme control, or in the menu on a phone. The
choice is saved in the current browser.
Documents are not translated.

## Reading

The page shows the tree on the left, the article, and its sections on the right
with the current one marked. In windows narrower than 1100 pixels a list above
the text chooses the section instead. The end of the article leads to the next
one of the tree.

The button with four corners hides the tree and the contents for reading, and
the paragraph being read stays where it was. The button is not shown in windows
narrower than 700 pixels. **Ctrl+K**, or **⌘K** on a Mac, goes to the search
line. The star beside the title keeps an article, and **Favourites** above the
tree lists the kept and the last 20 opened ones.

The theme is light or dark as the system asks. The switch in the header, on a
phone in the menu, chooses the other one and the browser remembers it. Choosing
the theme of the system follows the system again. Without JavaScript the page is
complete, in the theme of the system.

**What the browser keeps.** The theme and reading without panels are settings of
the browser and hold for everyone who uses it. The choice of another interface,
its theme and its text size, which earlier versions stored, are ignored.
Favourites and recent pages hold titles and addresses of documents, so they
belong to one session: they are stored under a random-looking name which the
server derives from the session cookie, and they are removed when the reader
signs out and when a page of another session is opened. After a session has
expired they stay in the browser until then; the sign-in page alone does not
remove them. They are not sent to the server and do not move to the next session or another browser. An open
installation has no sessions, so its lists stay until the browser removes them.

## Search

The search line in the header lists results while you type, from the second
character on. Choose the area below it: **Operational**, **Research**,
**Archive** or **All**, and with several repositories one of them or all.
Enter opens the results on a page of their own, at `/ui/search`, which also
works without JavaScript. On wide screens search begins just to the right of
the sidebar. Hover highlights the field, and its shortcut is shown when there
is room. On phones the search stays in the header.

The search is that of the [MCP tools](search.md) `search_documents`,
`search_research`, `search_archive` and `search_all` in their accurate mode: the
same ranking, repositories, `exclude` rules and `corpus_roots`. It needs a
session. The cookie of the interface opens nothing on `/mcp` or `/api/search`.

A result opens the current page of the file at the found section. The server
first checks that the file is still the indexed revision and holds what was
found. If it does not, or the section cannot be told apart, the page opens at
its top with a warning. A file which is gone answers `404`. The address of a
result holds the revision and a digest of the found text, not the text.

Indexing cuts passages at `##` and `###` headings only, so a passage of Markdown
can run into the next chapter. Its result opens the section which holds the
lines with words of the query; the address holds the numbers of these lines
within the passage. Where the lines lie in several sections, or none holds a
word of the query and the passage itself runs over sections, the page opens at
its top with a warning.

To check a result the server reads the file as indexing does, in the pool which
[formats documents](#cost-of-formatting), and once for each content. A file
which would be too costly to read this way is not read and opens at its top with
a warning: more than 262,144 lines, more than 16,384 lines which can be
headings or definitions of code, headings whose paths add up to more than
4 MiB, a long `kb-section` declaration above many headings, or YAML over 512 KiB
or of more than 256 documents. A result which waits for the pool for more than
30 seconds answers `503`. These bounds do not apply to indexing itself.

Headings of Atlas and of an older index can lack a revision. The search then
takes that of the current file, and opening the result checks as above that the
file holds the heading.

The results say what MCP says about their quality: that the query could not be
embedded and only full-text search ran, that a configured reranker did not
answer, and that the index of a repository may be out of date or its age is
unknown.

The cost of searches is bounded. A query holds at most 200 characters and a
search returns at most 10 documents. Four searches of the interface run at
once, in each process; another one waits up to three seconds and then answers
`503`. A query which is typed on drops the former request, and the server ends
its search.

The query is part of the address of the results page, so a reverse proxy which
logs addresses records it. VedaSila logs neither queries nor the text of
documents.

## Menu from mkdocs.yml

If a Git source has a `mkdocs.yml` with a `nav`, the tree shows what the author
wrote there: the same order, sections and titles. Documents which the `nav` does
not name follow in the group **Other**, by their folders. A page listed without
a title is named like any other page. Links to `http` and `https` addresses are
shown, other schemes are not.

**Which file.** MkDocs keeps its configuration beside the folder of the
documents, so the file is looked for in the configured `path` of the source and
then in each folder above it, up to the root of the repository. The first
`mkdocs.yml`, or `mkdocs.yaml`, which is a regular file and not excluded by
`exclude` is used. Folders below `path` are not searched, and `extensions` does
not apply to the file. This is the only file the interface reads from outside
`path`: its section titles and external links are shown to signed-in readers.
Exclude it if they must not be.

**Which page.** As in MkDocs, an entry of `nav` is a path relative to
`docs_dir`, and `docs_dir` is relative to the folder of `mkdocs.yml`, `docs` by
default. A source may index the whole repository, `docs_dir` or a folder below
it. Only documents which the source serves appear, so an entry which is missing,
excluded, of another extension or outside `path` is left out, as are sections
which become empty. Paths which contain `..` or start with `/` are left out too.

**A menu without documents.** A `nav` which names no document of the source,
for example one of external links or of missing and excluded pages only, still
is the menu: it keeps its links, every document is under **Other**, and the
repository opens on the first of them if it has no `index.md` or `README.md`.

**When the folders are shown instead.** The tree follows the folders, and pages
work as usual, when there is no such file, when its `nav` is missing or empty,
and when the file cannot be used:

- it is not valid YAML or larger than 256 KiB;
- it is not UTF-8 or has a line starting with `%`, such as a `%TAG` or `%YAML`
  directive, with which a small file can take gigabytes of memory;
- `nav` is not a list, uses a YAML alias, is nested deeper than 16 levels or
  has more than 4,096 entries;
- `docs_dir` is not a relative path of a folder other than that of the file.

The log says which, once for each content of the file, without quoting it.

The file is read as data. Tags such as `!ENV` or `!!python/name:` are not
evaluated and nothing is executed; an entry which needs one is left out, and the
usual configurations of Material for MkDocs work. `INHERIT`, plugins which
build the `nav`, `exclude_docs` and `not_in_nav` are not applied. The file is
parsed once for each content, in the same pool as Markdown documents.

## Markdown

Headings, lists, task lists, tables, code blocks, links, strikethrough,
admonitions, diagrams and pictures are rendered. Front matter, a YAML mapping
between `---` lines at the top, is not shown; a block which is not UTF-8 or has
a line starting with `%` is read as Markdown instead. A wide table scrolls inside its
own block. The colours follow the [theme](#reading) of the page.

Constructs of other generators, such as content tabs (`===`), macros
(`{{ ... }}`), attribute lists outside headings or draw.io files, show as text.
Raw HTML is removed, together with what it encloses up to the next blank line.
The one exception is an [anchor marker](#links-and-anchors).

### Links and anchors

Links between documents and to their sections work as written for MkDocs:
relative to the file, or from the configured `path` when they start with `/`. A
section answers to these anchors:

| Form | `## Ümlaut & Co – part 2` |
| --- | --- |
| Git hosts: lower case, dashes for spaces, punctuation dropped. A repeated one gets `-1`. | `#ümlaut--co--part-2` |
| The same with runs of dashes made one. | `#ümlaut-co-part-2` |
| MkDocs by default: accents removed, other letters outside ASCII and descriptions of pictures dropped. A repeated or empty one gets `_1`. | `#umlaut-co-part-2` |

A heading may set its own anchor with `{#name}` or `{: #name }` and then has
that one only.

The anchors written for MkDocs are settled first: those which headings set, then
the MkDocs form of every other heading. No other form takes one of them from its
heading. Of `## Step - two` and `## step two`, `#step-two` leads to the first, as
in MkDocs, and the Git host form of the second is `#step-two-1`.

An empty `<div id="old-name"></div>` on a line of its own, written exactly so,
keeps an old address working. The server makes an anchor of the name, which may
hold letters and digits of any alphabet, `-`, `_`, `.` and `:`, up to 200 bytes.
With any other attribute, content or character the line is raw HTML and removed.
A marker takes no anchor from a heading, except the second form of the table
above, and of markers with the same name the first one counts.

A link to an `.html`, `.json` or `.zip` file of the repository shows as text with
the name of the file, for example "Report (report.html)", unless `extensions` of
the source includes that format or is empty: the interface does not serve the
file. A link to a folder of such a name with documents in it stays a link, with or
without a final `/`. Links to missing documents stay links and answer `404`.

### Code

Fenced code is highlighted on the server for common languages, among them shell,
YAML, JSON, TOML, SQL, Go, Python, C#, Java, JavaScript, TypeScript, Rust, HCL,
Dockerfile, nginx, PowerShell and diff. A block over 16 KiB, and code past 64 KiB
on one page, is shown plain, as is a block which takes too long to highlight.

### Admonitions

```markdown
!!! warning "Before you start"
    Content indented by four spaces, with any Markdown.

??? tip
    Collapsed until the reader opens it. `???+` starts open.
```

The types of MkDocs Material and their aliases have their own colour: `note`,
`abstract`, `info`, `tip`, `success`, `question`, `warning`, `failure`,
`danger`, `bug`, `example` and `quote`. Another type looks like a note. Without
a title the type is the title, and `!!! note ""` has none.

### Diagrams

A `mermaid` fence is drawn by the reader's browser. The library, Mermaid
11.17.2, is part of the server, see
[third-party materials](../licenses/README.md#diagram-library), and is loaded on
pages with a diagram only. It runs with `securityLevel: strict`. A diagram which
cannot be drawn, or a browser without JavaScript, shows the source.

The library writes styles into its drawings, so the content security policy of
a page with a diagram also allows inline styles (`style-src 'unsafe-inline'`).
Scripts stay limited to the files of the server there too, and no other origin
is allowed. Other pages keep the strict policy.

### Pictures

PNG, JPEG, GIF, WebP and SVG files of a Git source are shown, at most 5 MiB
each. They need a session, lie below the configured `path` and obey `exclude`;
`extensions` does not apply to them. Symbolic links and submodules are not
followed. The content of a file, not its name, decides how it is served, and a
file which is no picture is not served at all. An SVG file is served with a
sandboxing content security policy, so its scripts do not run, also when its
address is opened by itself. It is recognised by the name of its first element,
which has to begin within the first 64 KiB.

External pictures appear as links, so a page requests nothing from other
origins. A picture which is missing shows its description.

### Cost of formatting

A small file can be built to keep the Markdown parser busy for a very long time,
and parsing cannot be interrupted. Two things limit the effect:

- At most two documents are formatted at a time, and no more than half of the
  processors, but at least one. The rest of the server keeps answering. The
  result for a file is kept in memory, up to about 32 MiB in all, so an
  unchanged file is formatted once and not on every visit.
- Constructs known to be costly have bounds: containers nested deeper than 128,
  more than 393,216 parsed objects, 262,144 lines or 4,096 headings, more than
  1 MiB of link addresses and titles, a page of more than 8 MiB of HTML, and
  similar limits on emphasis, definitions and long runs of `~`. Addresses count
  in full, with the path of the directory which a relative link leaves out. A
  document past a bound is shown as source text with a warning and is named after
  its file.

Parsed objects are what the parser allocates memory for: blocks, inline
elements, table cells, lines of paragraphs. Dense tables, lists or links of
several hundred kilobytes are within the bounds, as is 2 MiB of plain prose. A
file of 1 MiB with headings, lists, tables and links every few lines is close to
them, and 2 MiB of it is shown as source text.

The bounds are estimates and do not cover every costly input. A document within
them can still take long and delay the formatting of others. A page which waits
for more than 30 seconds answers `503` and asks to reload; the tree shows file
names for documents whose title is not ready within 3 seconds, and folders while
the [menu](#menu-from-mkdocsyml) is not ready within that time.

### Memory

The bounds on objects, lines, headings, highlighted code and the size of a page
are there for the memory limit of the Helm chart, 512 MiB. The figures are peaks
measured on amd64 with files up to 2 MiB built to be as costly as the bounds
allow:

| Measured | Peak |
| --- | --- |
| Two files formatted at once, full cache of results | 400 MiB |
| Server in a container limited to 512 MiB, 16 such pages asked for at once | 410–490 MiB |
| The same with 48 requests at once | 440–490 MiB |
| 48 pages and 16 pictures of 5 MiB at once | 450–475 MiB |
| 16 pages without `GOMEMLIMIT` | 512 MiB, at the limit |

The first row is the resident memory of the test process, the others are
`memory.peak` of the container over several runs, with PostgreSQL and the model
outside it. No run was killed for lack of memory, but the margin is small.
Without the bounds one such file took about 950 MiB.

Pictures are read into at most 20 MiB of memory at once, further requests for
them wait. The number of requests for pages is not bounded: each one holds its
document while it is answered. The chart sets `GOMEMLIMIT` to 400MiB, which
makes the Go runtime collect garbage sooner. Change it together with
`resources.limits.memory`, and limit concurrent requests at the reverse proxy if
the service is public.

Repository content cannot run in the browser. Raw HTML is removed, only `http`,
`https`, `mailto`, `tel` and relative links remain, and a content security policy
allows no inline or external scripts and, except on pages with a diagram, no
inline styles. Signed-in pages and pictures are not cached.

## Metrics

| Metric | Meaning |
| --- | --- |
| `mcp_kb_ui_requests_total{route,code}` | Requests below `/ui/`. `route` is `page`, `tree`, `picture`, `search` (the results page), `results` (the list below the search line), `found` (a result which is opened), `profile`, `login`, `logout`, `static` or `other`. `code` 499 is a request which its reader dropped. |
| `mcp_kb_ui_searches_total{scope,outcome}` | Searches of the interface. `scope` is the area. `outcome` is `ok`, `full_text` (without embedding), `failed`, `busy`, `cancelled` or `too_long`. |
| `mcp_kb_ui_search_duration_seconds{outcome}` | Time of the searches which ran, without the wait for a free slot. |
| `mcp_kb_ui_render_errors_total{repo}` | Pages which could not be formatted. |
| `mcp_kb_ui_login_failures_total{reason}` | Refused sign-ins and refused confirmations of new personal keys: `invalid_key`, `rate_limited`, `cross_origin`, `insecure` or a reason of [single sign-on](#single-sign-on). |

Searches of the interface also count in `mcp_kb_fusion_search_duration_seconds`
and `mcp_kb_fusion_search_failures_total`, like those of MCP.

Neither the key, the cookie, the client secret, a code or token of the provider,
the name of a reader, a search query nor document text is logged. The return from
the provider carries a code in its address, which works once and only with the
cookie of that browser; a reverse proxy which logs addresses records it.
