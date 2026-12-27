# ProjectVault

ProjectVault keeps all your software projects in one place on your own server, each
with its complete git history, including the files you would never put on GitHub.
It then publishes a filtered copy of each project to GitHub, with those private
files left out of every public commit.

## What it is for

It's for one person (or a small household) with many projects spread over
computers, folders and GitHub, who wants:

- **One place that has everything.** Project folders end up on a desktop, on a
  second computer, in a zip, half on GitHub. Plans, notes, test data, scratch
  scripts and API experiments never get committed because they shouldn't be
  public, so they have no history and no backup. ProjectVault brings each project
  in once, with its history, uncommitted work and ignored files, and from then on
  everything is versioned on your server.
- **Private files with history, public repositories without them.** You commit
  `PLAN.md`, `notes/` or `private/` like any other file. Per-project rules name
  what never goes public, and ProjectVault builds the public history from the
  private one with those paths removed. A check before every push looks for keys,
  tokens, addresses, emails and words you name as private.
- **Easy movement between computers.** Check a project out to any computer, work
  on it (with Claude Code, an editor, Xcode, …) and hand it back. Several
  computers may have it out at once; each return is merged on the server.
- **A view of all your projects.** A web page lists every project with its status,
  description, size, last change, GitHub state and your own comments, and shows
  each one's README, files, history and what would go public.

It is not a forge: there are no pull requests, issues, CI or user accounts. git
does the storing, and ProjectVault is a thin layer on top.

## How it works

- **One app on one port.** The server is a single program in a container: a web
  page, git over HTTP and publishing. Each project is a normal git working tree in
  `/data/projects/<name>`, so you can read it without ProjectVault.
- **Three ways to work:** check a project out to a computer with `projectvault`
  and put it back; edit the folder over a network share and save a version on the
  web page; or use plain git.
- **Nothing handed back is lost.** Work comes back under refs of its own and
  moves `main` only through a return; nothing pushed is ever deleted or
  replaced, unless you delete the whole project yourself. If a return clashes with other changes, it is kept and marked as a
  conflict to sort out.
- **The server's copy is kept byte for byte.** Line endings are never rewritten,
  and nothing is committed unless you save a version or a return needs it.
- **Publishing gives the same result every time.** The same private history
  always gives the same public commits, so GitHub only ever gets fast-forward
  pushes, and only what passes the check.

## The web page

- **Projects:** every project with its status (active, paused, idea or archived),
  description, last change, size, GitHub state (public or private repository, in
  step or how many commits are waiting) and your newest comment. Filter as you
  type, sort by any column, and show or hide archived projects. Archiving only
  takes a project off the list; nothing is deleted.
- **Search** across project names, descriptions, comments, file names and file
  text.
- **Overview** of each project: the README rendered, comments (add, edit, pin one
  to the top; links work), description and status, and facts: commits, files,
  private files, size, unsaved edits, checkouts, whether its history is whole, and
  GitHub state.
- **Files:** browse any commit, with Markdown rendered, images shown, code
  highlighted, and a list of only the private files.
- **History:** the whole project's, or one file's or folder's. Each commit shows
  its files with lines added and removed, and the coloured diff.
- **Changes:** edits made on the server through the share, saved as a version
  when you choose.
- **Public:** the rules, with a live view of which files each rule matches as you
  type. A dry run shows exactly what a publish would change on GitHub (files
  added, changed and removed, the new commits, the whole diff) before you press
  Publish.
- **Settings:** the devices signed in, the GitHub token, your private words, the
  password, the daily checks, and deleting projects.
- **Deleting a project** (from Settings or its own page) asks you to type its name,
  then moves it to `/data/deleted`, history, comments and all. Settings lists the
  deleted projects: **Restore** puts one back as it was, **Delete for good** frees the
  space and can't be undone. Only the signed-in owner can delete; the `projectvault`
  command can't. The repository on GitHub isn't touched.

Comments, descriptions and statuses are kept in the server's state file, not in
the projects' history, so they never go public.

## Daily checks

Every day the server measures each project, asks GitHub about its public repository
and, if the project's branches or tags changed, checks that nothing in its history is
missing (`git fsck --connectivity-only`). A restart doesn't repeat what was already done
that day. **Run now** under Settings does the day's checks at once.

A full check (`git fsck`) reads everything, so it is spread out: a new project gets one,
then each project about every four weeks, on a day of its own. A project whose last check
found a problem gets a full one every day until it passes. **Check now** on a project's
page runs one at once. The memory a container shows after a full check is mostly file
cache, which the system takes back when it needs it.

Backups are not ProjectVault's job:
back up its data folder (`/data` in the container) with the server's own backups.

## Run it

```sh
docker run -d --name projectvault -p 7700:7700 -v /mnt/docker/projectvault:/data \
  --user 99:100 ghcr.io/pingpongshow/projectvault:latest
```

Open `http://<server>:7700/`; the first visit sets the password (at least 8 characters). On ArkNAS it is
an app in the list; `packaging/projectvault.toml` is its entry.

| Setting | Default | |
|---|---|---|
| `PV_DATA` | `/data` | projects in `projects/`, deleted ones in `deleted/`, the app's state in `projectvault.json` |
| `PV_LISTEN` | `:7700` | |
| `PV_PUBLISH_NAME`, `PV_PUBLISH_EMAIL` | the GitHub noreply identity | on every public commit and the server's own commits |
| `PV_SHARE_URL` | | where the projects folder is on the network, shown on each project's page |
| `PV_MAX_PUSH` | `16G` | the largest push taken (one return or import); pushes are stored in `<data>/.push-spool` while they come in |

## On your computers

The same `projectvault` program, for macOS, Linux and Windows (builds are served
by the app at `/download/`). Its commands are for people, scripts and Claude Code;
`projectvault tray` is a small menu-bar app with the same actions.

```
projectvault login http://server:7700     # approve the code under Settings, Devices
projectvault list
projectvault checkout <name> [dir]        # to ~/ProjectVault/<name> unless set otherwise; an empty folder is filled in place
projectvault checkout <name> --lean       # leave files over 20 MB on the server (they stay as they are)
projectvault status [name]                # in the checkout you're in, or the one named
projectvault sync [name]                  # take the server's changes in
projectvault return [name] [-m msg] [--keep|--empty]  # hand the work back; the local copy is removed
                                          # --keep leaves it; --empty deletes what's inside and keeps the folder
                                          # ignored files (not build output) go back as private files first
projectvault end <name>                   # a checkout whose folder was deleted: its work stays on the server
projectvault publish [name] [--dry-run]
projectvault publish [name] --line-up-again   # start the public history over from the project as it is now
projectvault open [name]
projectvault config [key [value]]         # server, device, folder
projectvault checkouts                    # what this computer has checked out
projectvault import <folder|zip> [--dry-run]   # bring a project in, history and private files too
projectvault tray [--login on|off]        # the menu-bar / tray app
projectvault serve                        # the server
```

Every command takes `--json`. Exit codes: 0 done; 1 error (the message says what
failed and, where it can, what to do); 2 refused: nothing was changed or lost, and
the message says what to do first (a conflict to fix, a question to answer, a check
finding to allow).

Several computers may have a project at once. Each return is merged on the
server. If the same lines changed, the return is refused, the work is kept on the
server, and `projectvault sync` brings the conflict to the computer to resolve. Nothing
handed back is ever deleted or replaced.

### The Mac app

`ProjectVault.app` is the tray as a menu-bar app (no Dock icon), with the
`projectvault` command inside it. Its menu shows this Mac's checkouts and has
Check out, Return, Open in Finder, Open in Claude and Open web page. Use
**Install command-line tool** once, so the terminal and Claude Code can run
`projectvault`: it links `/usr/local/bin/projectvault`, or `~/.local/bin` if
that can't be written. Sign in once from the terminal with `projectvault login`.

## Bringing projects in

`projectvault import <folder|zip>` copies the project to a temporary folder and
works only on the copy: the original is never changed. Its git history comes
across with all branches and tags (a `.git` file or `--git-dir DIR` points to a
history kept elsewhere). Uncommitted work becomes a commit "Work not yet
committed". Files git ignored are added as private files, and the rules mark them
never public; build output (`node_modules`, `build`, `.DS_Store`, …) is left out.
Large files and nested repositories need a choice: asked at the terminal, or
given with `--unsure private|leave`. A git repository inside what goes in, at
any depth, goes in as plain files, with its history beside them as a private
`.git.bundle` (`git clone .git.bundle` gets it back); its files go in byte for
byte, whatever its own `.gitattributes` says. A shallow clone gets the rest of its
history from its origin first (in the copy). The GitHub address is taken from
`origin` and shown; `--github ''` leaves it out, `--github <url>` sets another.
If an import fails after it made the project on the server, the empty project is
removed again. `--dry-run` shows all this and sends nothing; `--each <folder>`
imports every folder and zip in a folder.

## Public rules

`.projectvault.toml` in each project (never public itself):

```toml
[public]
github = "https://github.com/you/project"
branch = "main"
never = ["PLAN.md", "planning/", "private/", "notes/"]
```

Paths are in `.gitignore` style. `.env`, `*.key` and SSH keys are always left out,
but examples (`.env.example`, `*.sample`, `*.template`) are public; `!name` brings
any file back. A file already on GitHub that only these defaults would hide is
kept as GitHub has it, with a warning: decide with a rule of your own.

New rules apply to every commit not yet on GitHub, so a path made private later
never appears in the public history. What GitHub already has stays as it is. While
GitHub has nothing that isn't in the project's history, **Line up again** on the
Public page (or `projectvault publish --line-up-again`) starts the public history
over from the project as it is now.

The API is in [docs/api.md](docs/api.md).

## Build

```sh
go test ./...
go build ./cmd/projectvault     # server, commands and tray in one program
make mac-app                    # dist/ProjectVault.app, .zip and .dmg (on a Mac)
make image                      # the server's container image
```

Needs git 2.38 or newer on the server.

## Licence

MIT. See [LICENSE](LICENSE).
