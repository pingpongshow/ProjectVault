# ProjectVault

Keeps your software projects on your own server, with their whole history, private
files included, and publishes a filtered copy to GitHub.

- **One app.** A web page, git over HTTP and publishing, on one port. git does the
  storing; ProjectVault is a thin layer on top. No forge: no pull requests,
  issues, CI or user accounts.
- **Plain folders.** Each project is a normal git working tree in
  `/data/projects/<name>`. Plans, notes and private tools are committed too, so
  they have history.
- **Three ways to work:** edit the folder over a network share; check a project out
  to a computer with `projectvault` and put it back; or use plain git.
- **Publishing that leaves things out.** Per-project rules name the paths that
  never go public. The same history always gives the same public commits, so
  GitHub only ever gets fast-forward pushes. A check before each push looks for
  keys, tokens, addresses, emails and your own private words.
- **Comments.** Notes about a project, written on its page in the web UI and
  shown there and in the project list. They are kept in the server's state file,
  not in the project's history, so they never go public.

## Run it

```sh
docker run -d --name projectvault -p 7700:7700 -v /mnt/docker/projectvault:/data \
  --user 99:100 ghcr.io/pingpongshow/projectvault:latest
```

Open `http://<server>:7700/`; the first visit sets the password (at least 8 characters). On ArkNAS it is
an app in the list; `packaging/projectvault.toml` is its entry.

| Setting | Default | |
|---|---|---|
| `PV_DATA` | `/data` | projects in `projects/`, the app's state in `projectvault.json` |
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
projectvault status
projectvault sync                         # take the server's changes in
projectvault return [-m msg] [--keep|--empty]  # hand the work back; the local copy is removed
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

Every command takes `--json`. Exit codes: 0 done, 1 error, 2 refused (a conflict,
the check found something).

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
`.git.bundle` (`git clone .git.bundle` gets it back). `--dry-run` shows all this and sends nothing;
`--each <folder>` imports every folder and zip in a folder.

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
