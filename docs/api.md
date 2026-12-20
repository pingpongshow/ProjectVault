# ProjectVault API

Everything is on one port (7700 in the container). JSON in and out. Errors are
`{"error": "text for people", "code": "machine_code"}` with a fitting HTTP status.

## Auth

A device token (`pvt_…`) in `Authorization: Bearer <token>`. git over HTTP takes
the same token as Bearer, or as the password of Basic auth (any user name).
Without a valid token: `401 {"code":"unauthorized"}`. More than 10 bad tokens or
passwords a minute from one address are refused for that address only.

### Sign a device in

| Request | Answer |
|---|---|
| `POST /api/device/start` `{"name":"MacBook"}` (no auth) | `200 {"code":"ABCD-EFGH","secret":"…","approve_at":"/settings#devices"}` |
| `POST /api/device/poll` `{"secret":"…"}` (no auth) | `202 {"state":"waiting"}` · `200 {"state":"approved","token":"pvt_…"}` (once) · `404 {"code":"expired"}` |

The owner approves the code in the web UI (Settings, Devices). Pending sign-ins
expire after 15 minutes. Poll every 2 s.

## Projects

| Request | Answer |
|---|---|
| `GET /api/whoami` | `{"device":"MacBook","id":"…"}` |
| `GET /api/projects` | `[Project]` |
| `GET /api/projects/{name}` | `Project` · 404 `not_found` |
| `POST /api/projects` `{"name":"x"}` | `201` · 409 `exists` · 400 `bad_name` |
| `DELETE /api/projects/{name}?empty=1` | `200 {"removed":"x"}` only for a project with nothing in it (no commits, files or checkouts): a failed import takes back the project it made · 409 `not_empty` |
| `GET /api/projects/{name}/large?min=BYTES` | `{"paths":[…],"bytes":N}`: files at the head from that size up, for `checkout --lean` |

```json
Project = {
  "name": "geoboom", "branch": "main", "head": "<sha or empty>",
  "changed": ["paths with uncommitted edits on the server"],
  "last_time": 1700000000, "last_line": "subject of the last commit",
  "checkouts": [Checkout]          // open or in conflict
}
Checkout = {
  "id": "k3j9xq2a", "project": "geoboom", "device_id": "…", "device": "MacBook",
  "folder": "/Users/…/geoboom", "base": "<sha the checkout started from, or empty>",
  "started": "RFC3339", "last_seen": "RFC3339",
  "state": "open" | "conflict" | "returned" | "ended",
  "conflicts": ["paths"], "handed": "<sha>", "merged": "<sha>", "branch": "returned/…"
}
```

## Checkouts

| Request | Answer |
|---|---|
| `POST /api/projects/{name}/checkouts` `{"folder":"/abs/path"}` | `201 {"checkout":Checkout,"others":[Checkout],"git_url":"/git/geoboom","ref":"refs/projectvault/checkouts/<id>"}` |
| `GET /api/checkouts/{id}` | `Checkout` plus `"ref"`, `"server_ahead"` (commits on the server's main that this checkout's base lacks), `"server_edits"` (uncommitted server paths), `"others"` (other open checkouts) |
| `POST /api/checkouts/{id}/return` | `200 {"state":"returned","head":"<sha>","merged":bool}` · `409 {"state":"conflict","head":"<server main>","conflicts":["paths"]}` (no `code` field) · 409 `returned` · 409 `server_edits` (an edit on the server landed in a file the return changes while it was taken in; save it under Changes and return again) · 400 `nothing_handed` · 404 |
| `POST /api/checkouts/{id}/end` | `200 {"state":"ended","branch":"returned/…"}` — closes it without merging. Work it handed back that isn't in the project yet is kept as that branch (`branch` is empty if there was none) · 409 `returned` |

Starting a checkout saves the server's uncommitted edits as a commit first; `base`
is the server's `main` after that. Several checkouts of one project may be open.

### Return, step by step (what projectvault does)

1. Commit all local changes (`git add -A`; `.gitignore` is respected).
2. `git push <server>/git/<name> HEAD:refs/projectvault/checkouts/<id>` — plain
   push, never forced. The server only accepts pushes under
   `refs/projectvault/checkouts/` and `refs/projectvault/import/`, and never a
   delete or a non-fast-forward of them.
3. `POST /api/checkouts/{id}/return`.
   - `returned`: done. The server's `main` (`head`) contains the work.
   - `conflict`: the work is kept on the server under the ref; `main` didn't move.
     Next: `projectvault sync` (fetch `main`, merge locally, resolve), then return again
     — the new push is a fast-forward of the ref.

## Import

1. `POST /api/projects` `{"name":"x"}` makes an empty project (an existing empty one may be used).
2. Push every ref under `refs/projectvault/import/`: `refs/heads/*:refs/projectvault/import/heads/*`, `refs/tags/*:refs/projectvault/import/tags/*`.
3. `POST /api/projects/{name}/import` `{"branch":"main"}` → `200 Project`: the refs become the project's branches and tags, `branch` is checked out in the server's folder. `409 not_empty` if the project has history already.

## git

`/git/{name}` (also `/git/{name}.git`) is git's smart HTTP protocol. Clone, fetch,
and push to the refs above. The branch is `main` (see the project's `branch`).

## Publish

`POST /api/projects/{name}/lineup-again` → `200 {"base":"lined-up"|"new"}`: the
public history starts over from the project's head; the next publish brings
GitHub in line with it. `409 refused` if GitHub has commits that are neither from
this project's publishes nor in its history.

| Request | Answer |
|---|---|
| `POST /api/projects/{name}/publish` `{"dry_run":true}` | `200 Result` · `409 {"code":"refused","error":"…","result":Result}` when the check found something or GitHub moved |

```json
Result = {
  "github": "https://github.com/…", "branch": "main",
  "new_commits": 3, "public_head": "<sha>", "github_head": "<sha or empty>",
  "pushed": bool,
  "findings": [{"path":"a.go","line":12,"kind":"access token","commit":"<public sha>"}]
}
```
