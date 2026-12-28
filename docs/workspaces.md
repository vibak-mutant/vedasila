# Workspaces

One installation can serve the documentation of several clients. A workspace is
the context of one client: its own tree, search, history and favourites. Equal
headings and file names in two workspaces stay separate documents.

Workspaces are off by default. Without `WORKSPACES_CONFIG` the server behaves as
before.

## Workspaces are not access rights

> **Warning.** Rights apply to the whole installation. Everyone who may read
> reads all workspaces. Every credential that may edit can create, change and
> **delete** documents in all present and future workspaces, including keys
> issued before you turned workspaces on.

- Do not use workspaces to hide one client's documents from another client's
  readers. Run separate installations for that.
- Personal keys, the shared key and OAuth keep their
  [separate switches for editing](personal-keys.md#let-chosen-accounts-edit).
  Keys are neither reissued nor bound to a workspace. A key without editing does
  not gain it.
- While editing is on, only a Git credential without write access or the branch
  rules of the Git server keep a Git source read-only. `atlas_api` sources are
  always read-only.
- Public search follows the explicit list `MCP_PUBLIC_SEARCH_REPOS`. The sources
  of a new workspace are not added to it.
- Editing rights do not open maintenance or the keys of other accounts.

## Register clients

A client can have a Git repository of its own, a directory of a shared one, or
several sources of both kinds:

| Workspace | Source | Git repository | `client_root` | `path` |
| --- | --- | --- | --- | --- |
| Alpha | `alpha-kb` | `alpha.git` | empty | `docs` |
| Beta | `beta-kb` | `clients.git` | `clients/beta` | `clients/beta/docs` |
| Gamma | `gamma-kb` | `clients.git` | `clients/gamma` | `clients/gamma/docs` |
| Delta | `delta-infra` | `infrastructure.git` | empty | `docs` |
| Delta | `delta-ops` | `operations.git` | empty | `handbook` |

Describe the sources in [`REPOS_CONFIG`](configuration.md#storage-and-sources).
Two fields are new:

| Field | Meaning |
| --- | --- |
| `remote_id` | Stable ID of the Git repository, independent of its address. Give all sources of one repository the same ID, also if their URLs differ, for example HTTPS and SSH. |
| `client_root` | Directory which belongs to the client, from the root of the Git repository. Empty means the whole repository. |

`path` still starts at the root of the Git repository, not at `client_root`, and
must lie within `client_root`.

```json
[
  {"name":"alpha-kb","source_type":"git","url":"https://git.example.org/docs/alpha.git","remote_id":"alpha","branch":"main","path":"docs","extensions":[".md"]},
  {"name":"beta-kb","source_type":"git","url":"https://git.example.org/docs/clients.git","remote_id":"clients","client_root":"clients/beta","branch":"main","path":"clients/beta/docs","extensions":[".md"]},
  {"name":"gamma-kb","source_type":"git","url":"https://git.example.org/docs/clients.git","remote_id":"clients","client_root":"clients/gamma","branch":"main","path":"clients/gamma/docs","extensions":[".md"]},
  {"name":"delta-infra","source_type":"git","url":"https://git.example.org/delta/infrastructure.git","remote_id":"delta-infrastructure","branch":"main","path":"docs","extensions":[".md"]},
  {"name":"delta-ops","source_type":"git","url":"https://git.example.org/delta/operations.git","remote_id":"delta-operations","branch":"main","path":"handbook","extensions":[".md"]}
]
```

Then group them in `WORKSPACES_CONFIG`:

```json
[
  {"id":"alpha","name":"Alpha","sources":["alpha-kb"]},
  {"id":"beta","name":"Beta","sources":["beta-kb"]},
  {"id":"gamma","name":"Gamma","sources":["gamma-kb"]},
  {"id":"delta","name":"Delta","sources":["delta-infra","delta-ops"]}
]
```

- `id` is permanent. `name` is for display and can change without reindexing.
- The order of the list is the order of display. The first source of a workspace
  is its primary one and gives the start page. It is never an implied target of
  an edit.
- Every source belongs to exactly one workspace. Duplicate IDs, unknown or
  unassigned sources, empty workspaces, overlapping client directories of one Git
  repository and a `path` outside `client_root` are configuration errors.
- Source names identify indexed data. Do not reuse a name for another client.
- Each source keeps its own shallow clone, also for a shared repository. Allow
  for the disk space and traffic.

With Helm set `repositories` and `workspaces` instead, as in
[examples/workspaces.yaml](../charts/vedasila/examples/workspaces.yaml). Chart 0.4.0 includes workspace support by default.

## Choose a client in MCP requests

An MCP client does not follow the page open in a browser. Each request says what
it is about. The tool `list_workspaces` returns the workspaces and their sources.
A [personal key](personal-keys.md) opens it with the scope `read`, also if the
key was issued earlier. A key with only `search` or `edit` does not open it: name
a `repo` or `workspace`, or take one from the choices in a refused request.

| Request | Search and lists | One document |
| --- | --- | --- |
| `repo` | that source, which also determines the workspace | that source |
| `workspace` | the sources of the workspace | its only suitable source; with several, `repo` is required |
| `repo` and `workspace` which disagree | refused | refused |
| neither, [default of the connection](#set-a-default-workspace-for-a-connection) set | as with `workspace` | as with `workspace` |
| neither, one workspace configured | that workspace | its only suitable source; with several, `repo` is required |
| neither, several workspaces | refused with the list of workspaces | refused with the list of workspaces |
| `all_workspaces=true` | all workspaces; refused together with `repo` or `workspace` | refused |

Reading and editing one document follow the same rules, but for an edit only Git
sources are suitable. A refused edit changes nothing in Git, and the server never
tries another source instead.

`all_workspaces` and `scope` are independent. `scope=all` and `search_all` cover
operational, research and archive material of the chosen workspace. Only
`all_workspaces=true` adds the other clients. See
[search scopes](search.md#search-scopes).

One key can edit `kubernetes/index.md` first with `repo=beta-kb` and then with
`repo=gamma-kb`. The first call changes only
`clients/beta/docs/kubernetes/index.md`, the second only
`clients/gamma/docs/kubernetes/index.md`.

### Set a default workspace for a connection

An agent which mostly works for one client can send the HTTP header
`X-VedaSila-Workspace` with the `id` of its workspace. Add it to the headers of
the MCP connection next to the credential. The format of the settings depends on
your MCP client, for example:

```json
{
  "mcpServers": {
    "vedasila": {
      "type": "http",
      "url": "https://docs.example.org/mcp",
      "headers": {
        "X-Api-Key": "${VEDASILA_API_KEY}",
        "X-VedaSila-Workspace": "beta"
      }
    }
  }
}
```

- The header stands in for `workspace` only in calls which name no `workspace`,
  no `repo` and no `all_workspaces=true`. An edit in a workspace with several
  suitable sources still needs `repo`.
- Arguments always win: with the header above, `repo=gamma-kb` reads and edits
  Gamma.
- It is a convenience, **not a restriction**. The key keeps its rights in all
  workspaces.
- When the header applies, an unknown ID or a repeated header refuses the call
  before anything is searched or changed. An empty header counts as absent.
- The server reads it from every request and does not store it in the session. The
  web interface, the public search and installations without workspaces ignore it.

## Lay out a client directory

Use the same structure for every client, so that readers and agents find their
way. This is a suggestion, not a requirement:

```text
clients/
  beta/
    mkdocs.yml
    docs/
      index.md
      infrastructure/index.md
      runbooks/index.md
      research/index.md
      archive/index.md
```

- A template is an ordinary copy in Git. Later changes to it do not reach the
  clients which were made from it.
- The menu comes from a `mkdocs.yml` or `mkdocs.yaml` between the document
  directory and `client_root`, both included. Without one the tree follows the
  folders. A menu above `client_root` is ignored, so clients do not inherit a
  common one.
- Set `corpus_roots` per source to mark research and archive directories, with
  paths from the root of the Git repository, such as `clients/beta/docs/archive`.
- Relative links and pictures do not reach beyond `client_root`, and `root=true`
  does not lift that boundary. Copy shared material to each client.

To add a client, commit its directory first, then add the source and the
workspace and restart the server. A source whose directory is
[not in the branch](sources.md#a-configured-path-that-is-not-in-the-branch) fails
its polls.

## Move an existing installation

Documents, source names and keys stay as they are. The index in PostgreSQL is
kept too if the table `source_bindings` already records which data it holds. A
release with workspaces writes that record after a successful pass over a source.
Without it the switch removes the index of the source and builds it again.

1. Back up PostgreSQL and keep the current configuration.
   See [backup and upgrade](operations.md#backup-and-upgrade).
2. List who can edit: accounts in `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS`, and
   the shared key and OAuth if `MCP_ENABLE_WRITES=true`. All of them will edit
   every client. Withdraw the access which must not reach that far. Check for
   every source which branch its Git credential can write.
3. Upgrade every replica to a release with workspaces, without
   `WORKSPACES_CONFIG`. Check that everything works as before, then
   [check the bindings](#check-the-bindings-before-the-switch).
4. Put all existing sources into one workspace and change nothing else about
   them: keep `name`, `source_type`, `url`, `branch`, `path`, `extensions`,
   `exclude` and the Atlas credentials. You can add `remote_id` and
   `client_root`. Try the configuration on a copy first.
5. Apply it to all replicas at once. Replicas with and without workspaces
   resolve requests differently, so stop the old ones first. With Helm, for the
   release `kb` and `image.digest` of the upgraded release in `values.yaml`:

   ```sh
   kubectl -n knowledge scale deployment/vs-kb --replicas=0
   kubectl -n knowledge rollout status deployment/vs-kb
   kubectl -n knowledge get pods
   helm upgrade kb charts/vedasila -n knowledge -f values.yaml --wait --timeout 30m
   ```

   Go on to the upgrade only when the list shows no `vs-kb` application pod, not
   even a terminating one. The upgrade restores the replica. The service is down
   in between. Suspend a GitOps controller which would scale the deployment back
   too early.
   The default repository for calls about one document no longer applies: in a
   workspace with several sources they must name `repo`.
6. [Check](#check) the result, then add clients one at a time. From the second
   workspace on, requests with neither `repo` nor `workspace` are asked to
   choose, unless the connection sets a default. Update the instructions of your
   agents before.

### Check the bindings before the switch

Let every source complete a successful poll after the upgrade and after the last
change of its settings, see
[checks after startup](operations.md#checks-after-startup). Then run this query
in the database of VedaSila. It selects neither credentials nor addresses:

```sql
SELECT repo, kind, branch, client_root, workspace = '' AS without_workspace
FROM source_bindings ORDER BY repo;
```

Go on when every source of `REPOS_CONFIG` has a row. On a first switch
`without_workspace` is true. If a row is missing, look for `source poll failed`
or `source binding not recorded` in the log and wait for the next successful
poll.

After the switch each source stays hidden until its first pass has claimed the
index. The log line `source index removed` names a source whose index did not
match and is built again.

## Change settings later

With workspaces on, the server shows only an index which was built for the
current settings of its source:

| Change | Effect on the index of that source |
| --- | --- |
| `name` or order of a workspace | none |
| `client_root` only | kept, except for documents outside the new directory; hidden until the next pass starts |
| `url`, with the same `remote_id` before and after | kept |
| `url` to another repository address without that, `remote_id` to another value, `source_type`, `branch` | removed and built again |
| `path`, `extensions`, `exclude` | removed and built again |
| address or credential of an `atlas_api` source | removed and built again |
| `id` of the workspace, or another workspace for the source | removed and built again |

- The new configuration hides the former index immediately. As a Git source
  rebuilds its index, individual files can appear in search before the entire
  pass succeeds. An unavailable Git server or Atlas delays the rebuild. Other
  sources are unaffected. The service reuses cached embeddings for unchanged text.
- Rotating an Atlas credential counts as a change, because another one can show
  another model. A new credential for a Git source does not.
- Do not run replicas with different settings at the same time when you add,
  remove or reassign Git sources or change `client_root` or `path`. Stop the old
  replicas first, as in step 5 above: the rolling update of the Helm chart
  overlaps them. A replica that starts takes over its sources. One with other
  settings for such a source then no longer finds its documents, and its polls
  fail with `the source is bound to another workspace or repository by another
  instance`.

## Check

- `/readyz` answers 200 and the polls of every source succeed, see
  [checks after startup](operations.md#checks-after-startup).
- The web interface lists every workspace, and each tree shows only its own
  documents.
- A phrase which occurs in one client only is found with its `workspace` and with
  `all_workspaces=true`, not with another workspace. Results name client, source
  and path.
- With several workspaces and no default of the connection, a search with neither
  `workspace` nor `repo` asks for a choice.
- On test copies of the repositories, edit the same relative path of two clients
  in a shared repository. Each commit must change one file, in the right
  directory. A key without editing must be refused.

## Roll back

Rolling back the application never undoes commits in Git. Revert unwanted ones
there.

- **While all sources are in one workspace**, remove `WORKSPACES_CONFIG` or empty
  `workspaces`, and replace all replicas at once as above. Stay on a release with
  workspaces and keep the sources unchanged: the index and its bindings are then
  kept, also for switching back on with the same workspace `id`. After changing a
  source meanwhile, check the bindings again before that.
- **After you added clients**, go back only to a release which supports
  workspaces, and keep both lists. Without `WORKSPACES_CONFIG` a request without
  `repo` follows the rules of an installation without workspaces and can mix
  clients.
- **To return to a release without workspaces**, restore the original
  configuration and database backup, and rehearse it on a copy. Such a release
  does not know `client_root` and does not enforce it. It does not update
  `source_bindings` either, so do not let it index a database which you want to
  use with workspaces again.
