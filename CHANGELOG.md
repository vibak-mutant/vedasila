# Changelog

## 1.3.1 - 2026-12-30

- The Editing grant on existing and new personal keys also lets authorized editors create and delete workspaces through MCP. The key form offers a single Editing checkbox.

## 1.3.0 - 2026-12-30

- Editors can register Git workspaces and remove catalog-managed workspaces through MCP. Creation and deletion each have a separate personal-key scope.

## 1.2.4 - 2026-12-29

- The document tree has right-side disclosure indicators, clearer nesting and a solid highlight for the current document. Automatically named folders hide numeric sort prefixes in the sidebar.
- Document search aligns with the sidebar on desktop. Hover highlights the input, and the shortcut appears when there is room for it.
- CI checks local links and Markdown anchors in the product documentation.
- Without personal keys, the Sign out button shows the reader's name in its tooltip.
- Search describes a Deployment or StatefulSet without `spec.replicas` as having one replica instead of none. Files already indexed keep their description until they change or are indexed anew.

## 1.2.3 - 2026-12-29

- The Profile tooltip shows the name supplied by single sign-on, with the username as a fallback. The header only shows the Profile label.

## 1.2.2 - 2026-12-29

- The web interface adds Spanish, French and German, with a language switcher and a favicon.

## 1.2.1 - 2026-12-29

- The Workspaces page puts the add button beside the workspace search.

## 1.2.0 - 2026-12-28

- Personal access keys can be issued without an expiration date. Existing keys retain their expiration dates.
- Accounts which may edit can add a workspace in the web interface from a name, a Git URL, a branch and a documents folder, without a change of the configuration or a restart. Any HTTPS or SSH repository can be added, without a limit of their number. See [workspaces](docs/workspaces.md#add-a-workspace-in-the-web-interface).
- Git credential helpers and HTTP headers which name no URL, client certificates and the `default` entry of `~/.netrc` are now used only with the HTTPS servers of configured sources. For other HTTPS servers `GIT_ASKPASS`, `SSH_ASKPASS` and `core.askPass` are switched off. Bind a credential to its server with `credential.<url>.helper`. See [repository addresses and credentials](docs/workspaces.md#repository-addresses-and-credentials).
- Every installation has a workspace. Without a configured list all sources are in the workspace `default`; MCP calls without `workspace` work as before until a second workspace exists. The index is kept.
- An installation can start without any repository (`REPOS_CONFIG=[]`) and connect the first one in the web interface. The Helm chart accepts an empty list for images newer than 1.1.0.
- The workspaces are recorded in two new PostgreSQL tables, `catalog_workspaces` and `catalog_sources`. Releases up to 1.1.0 ignore them.

## 1.1.0 - 2026-12-28

### Breaking changes

- The GitLab API source and its client are removed without a transition period. The server exits at startup for `source_type: gitlab`. Use `source_type: git` with `url`; `project` is ignored. Unchanged files keep their index when name, branch and path stay the same. See [replace a GitLab source](docs/operations.md#replace-a-gitlab-source).
- An omitted `source_type` means `git`, so such an entry needs `url` and `branch`.
- `GITLAB_URL` and `GITLAB_TOKEN` are no longer read. Git credentials give read and write access.
- Symbolic links that the API source had indexed leave the index.
- A Git source keeps a disposable clone of depth one instead of a persistent bare cache. Earlier file versions can no longer be read: `read_section` refuses a reference to a changed or deleted file as stale.
- HTTPS remotes must speak smart HTTP. Static file hosting (dumb HTTP) does not support shallow clones.
- Helm: `cache.*` and `existingClaim` are removed and fail rendering when set. The application uses an emptyDir and RollingUpdate. A retained `vs-<release>-cache` claim must be deleted manually.
- Helm: an `ssh://` source fails rendering without `ssh.existingSecret`. A custom image that carries its own SSH files has to hand them over to a Secret.
- Compose: the `git-cache` volume is removed. The sample Git server now speaks smart HTTP and must be upgraded together with the engine.
- `MCP_ENABLE_GITLAB_WRITES` is renamed to `MCP_ENABLE_WRITES`. The old name is ignored with a warning and editing stays off.
- `update_document` and `delete_document` require `expected_revision`, the blob ID of the file. It replaces the optional `expected_last_commit_id`. A file over 2 MiB can no longer be updated.
- `get_document` shows `revision` instead of `last_commit_id`.

- The search page at `/ui/` is removed. `VEDASILA_WEB=true` now serves a web interface with a sign-in by API key. The page no longer takes a credential for MCP, so an OAuth bearer token cannot be used in the browser.
- `VEDASILA_WEB` is read as a boolean: a malformed value stops the start.

See the [upgrade notes](docs/operations.md#upgrading-from-100).

### Changed

- With `MCP_ENABLE_WRITES=true` or accounts in `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS` a stopping server waits up to 75 seconds for requests in flight instead of 20, so a Git write that has started is answered and logged. Without editing the deadline stays 20 seconds. See [stopping the server](docs/operations.md#stopping-the-server).
- Helm: `terminationGracePeriodSeconds` is 105 instead of 60. Compose: `stop_grace_period` is 90 seconds. Raise the stop timeout of other deployments that enable editing.
- A failed poll of a public Git source no longer makes `/readyz` answer 503 once the process has confirmed every public source, so the pod stays in its Service. Anonymous `/api/search` still answers 503 for that source until the next successful poll. Monitor `mcp_kb_source_poll_errors_total` and `mcp_kb_source_last_success_timestamp_seconds`; readiness no longer reports the failure. A restarted process still waits for its own confirmation. See [public sources and readiness](docs/operations.md#public-sources-and-readiness).
- A Git source whose configured `path` is not in the branch fails its poll and keeps its index, instead of removing every document of the source. This includes a directory whose last file was removed, because Git keeps no empty directory. See [configured path](docs/sources.md#a-configured-path-that-is-not-in-the-branch).
- `get_document` returns a Git file over 2 MiB truncated and marked, instead of failing.
- A Git file over 2 MiB no longer fails every poll of its source. The other files are indexed, anonymous search stays available, and what an earlier, smaller version left in the index is removed. The log has a warning with the repository and path. See [sources](docs/sources.md#reading-a-search-result).
- `get_document` reads the current file of the local clone, which can be newer than the search index until indexing finishes.
- A search or embedding which its caller cancels counts as `status="cancelled"` in `mcp_kb_embed_request_duration_seconds` instead of `error`, and no longer counts as a failed ranking leg.
- A Git clone that is lost, damaged or left locked by an interrupted Git process is created again on the next poll without new embeddings.
- Every replica keeps its own Git clone current, also while another replica holds the indexing lock, and creates a missing clone when a document is read.

### Security

- Indexing a `.yml` or `.yaml` file could end the process or take gigabytes of memory, also in 1.0.0: an alias of an enclosing anchor overflowed the stack, and nested aliases, a `%TAG` directive or long keys of `HelmRelease` values multiplied a small file. The generated description of a manifest is now bounded, see [sources](docs/sources.md#reading-a-search-result). Documents over 256 KiB get none.

### Added

- `create_document`, `update_document` and `delete_document` work on Git sources over HTTPS and SSH: one commit per change, pushed without force, with retries when other files move and refusal when the target file changed. A push that the server applied but reported as rejected counts as success. If the branch cannot be read after a rejection, the write fails and asks to check the document.
- `patch_section` and `insert_section` work on Git sources. No revision is needed: the edit is applied to the current file, again if the branch moves, at most three attempts in total. In a workspace only attempts that lost to a change of the same file count towards the three, and any Git write makes at most twelve, so commits of other clients to a shared branch do not make it fail early. A write with an unknown outcome is never repeated. See [writing to a Git source](docs/sources.md#writing-to-a-git-source). Changes to other sections are kept and of two edits of one section the later one wins.
- `VEDASILA_COMMIT_AUTHOR_NAME` and `VEDASILA_COMMIT_AUTHOR_EMAIL` set the identity of those commits.
- Metric `mcp_kb_git_writes_total{repo,op,outcome}`.
- Metric `mcp_kb_source_oversized_files_total{repo}`: files over 2 MiB which a poll left out of the index, counted in every poll.
- [Workspaces](docs/workspaces.md), off by default: `WORKSPACES_CONFIG` groups the sources of `REPOS_CONFIG` by client, and `client_root` and `remote_id` of a source describe a directory of a shared Git repository. The optional `X-VedaSila-Workspace` header sets a default for the connection. MCP requests override it with `workspace` or `repo`, and a search covers all clients only with `all_workspaces=true`. Workspaces are not access rights: every credential that may edit, also one issued earlier, edits the documents of all present and future workspaces. Without `WORKSPACES_CONFIG` nothing changes.
- Helm: `workspaces` sets `WORKSPACES_CONFIG`. An empty list leaves the manifest unchanged.
- A read-only [web interface](docs/web.md) below `/ui/`: pages of every configured source rendered on the server, a folder tree loaded as it is opened, a page outline, permanent links to pages and sections, English and Russian, and a layout for wide and narrow screens. Raw HTML and script links are removed and a strict content security policy applies.
- Pages of the web interface show syntax highlighting, the `!!!`, `???` and `???+` admonitions of Python-Markdown and PyMdown, and Mermaid diagrams, which the reader's browser draws with a copy of Mermaid 11.17.2 embedded in the binary. Pages with a diagram also allow inline styles in their content security policy; no page runs inline or external scripts.
- The web interface serves the PNG, JPEG, GIF, WebP and SVG pictures of a Git source to signed-in readers, up to 5 MiB each, under its `path` and `exclude` rules. The content of a file decides its type, and an SVG file runs no script.
- Section anchors also answer to the form MkDocs gives them by default, and that form wins where another one would be the same. An empty `<div id="name"></div>` on its own line keeps an old anchor working; other raw HTML is still removed.
- Links in the web interface to `.html`, `.json` and `.zip` files which the source does not serve show as text with the file name instead of leading to `404`.
- The tree of the web interface follows the `nav` of a `mkdocs.yml` in or above the configured `path`, with the remaining pages under **Other**. Without a usable `nav` it follows the folders. YAML directives are not read in `mkdocs.yml` or front matter. See [menu from mkdocs.yml](docs/web.md#menu-from-mkdocsyml).
- Folders in the tree of the web interface have a thin arrow which turns down when they open, without the animation if the system asks for reduced motion. Pages in a folder line up with its subfolders.
- A repository switcher in the header of the web interface.
- [Search in the web interface](docs/web.md#search): a search line in the header with results while typing and a results page which works without JavaScript, the four search areas and a repository filter, with the ranking and visibility of the MCP search tools. A result opens the current page at the found section and warns when the file no longer matches the index or the section cannot be told. Checking a result reads the file in the pool which formats documents, within bounds on lines, headings and YAML. Metrics `mcp_kb_ui_searches_total{scope,outcome}` and `mcp_kb_ui_search_duration_seconds{outcome}`.
- Pages and folders in `corpus_roots` are marked as research or archive in the web interface.
- A light or dark theme in sage colours follows the system, with a switch in the header which the browser remembers.
- [Reading](docs/web.md#reading) in the web interface: the current section is marked, the panels can be hidden without losing the place, and favourites and recent pages stay in the browser and belong to one session. The page is complete without JavaScript. The choice of another interface, its theme and its text size, which a development version stored in the browser, are ignored.
- Names of pages and folders, taken from a heading, a file or a folder, are cut at 200 characters in the tree, the breadcrumbs, the window title, folder listings, the titles of search results and the list of sections. Addresses and the heading on the page stay whole.
- Sign-in by API key with an encrypted session cookie for `/ui/` only, limited in time and in failed attempts. `VEDASILA_WEB_SESSION_KEY` and `VEDASILA_WEB_SESSION_TTL` configure it.
- [Single sign-on](docs/web.md#single-sign-on) for the web interface through the OpenID provider of `/mcp`: authorization code flow with PKCE on the server and a return to the requested page. A reader gets in with an access token which `/mcp` would accept, optionally only as a member of `VEDASILA_WEB_OIDC_GROUP`. `VEDASILA_WEB_OIDC_CLIENT_ID`, `VEDASILA_WEB_OIDC_CLIENT_SECRET` and `VEDASILA_WEB_OIDC_REDIRECT_URL` turn it on. The sign-in by API key stays, and existing sessions stay valid. If cookies of other applications on the host leave no room for the cookie of a sign-in, it does not start and the sign-in page says what to do.
- [Personal access keys](docs/personal-keys.md), off by default: readers who signed in through Keycloak make, list and revoke named keys for their MCP clients in the profile of the web interface. Making a key asks for no password while the session at Keycloak is live, however old it is: the browser confirms it with `prompt=none` when the form is sent, and no key is made if there is no such session, the account differs or the check fails. A key opens the search tools, the reading tools or both, never maintenance, and expires after 1 to 365 days. An account can have 20 active keys: the form for one more answers `422` and makes no key. Each request checks the key and, in Keycloak, that its owner is enabled and a direct member of the group; without an answer it is refused. `VEDASILA_PERSONAL_KEYS`, `VEDASILA_PERSONAL_KEYS_GROUP_PATH`, `VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_ID` and `VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_SECRET` configure them, and `VEDASILA_PERSONAL_KEYS_STATUS_SCOPES` where the Admin API of Keycloak requires a scope such as `kc-admin-api`. The table is added without a new schema version. Metric `mcp_kb_personal_key_checks_total{outcome}`.
- [Editing with personal access keys](docs/personal-keys.md#let-chosen-accounts-edit), off by default: `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS` lists the exact OIDC subjects whose new keys may have the access `edit`, which opens `create_document`, `update_document`, `delete_document`, `patch_section` and `insert_section` on every Git source whose credential can write. Existing keys do not gain it, and maintenance and reindexing stay closed. A key with `edit` is refused as a whole once its owner is off the list, which is read at startup. `MCP_ENABLE_WRITES` still governs the shared key and OAuth only.
- Helm: `apiKeyEnabled: false` runs an installation with OAuth without the shared `MCP_API_KEY`.
- `VEDASILA_WEB_TRUSTED_PROXIES` names the reverse proxies whose `X-Forwarded-For` gives the client of the sign-in limit. Helm: `webTrustedProxies`.
- A document too costly to format is shown as source text with a warning. At most two documents, and no more than half of the processors, are formatted at a time and results are kept in memory, so other requests are served while a slow document is formatted. Among the bounds are 393,216 parsed objects, 262,144 lines, 4,096 headings and 8 MiB of HTML for a page, so that two files of 2 MiB formatted at once fit the 512 MiB limit of the Helm chart; see [Markdown](docs/web.md#markdown).
- Metrics `mcp_kb_ui_requests_total{route,code}`, `mcp_kb_ui_render_errors_total{repo}` and `mcp_kb_ui_login_failures_total{reason}`.
- Helm: `extraEnv.GOMEMLIMIT` is 400MiB by default, the soft memory limit of the Go runtime below the 512 MiB limit of the pod.
- Helm: `webSessionTTL`, a generated `VEDASILA_WEB_SESSION_KEY` in the credentials Secret and an Ingress path `/ui` with `webEnabled`.
- Helm: `ssh.existingSecret` mounts the private key and `known_hosts` of SSH sources from a Secret, readable by the unprivileged application user. Host key verification stays on.
- Add a Kubernetes Helm chart for VedaSila 1.0.0 with optional PostgreSQL/pgvector, Ollama and persistent volumes.
- Generate and retain application and PostgreSQL credentials for new bundled installations.
- Reuse the VedaSila image for Helm model preparation to avoid a second Ollama image download on a different node.
