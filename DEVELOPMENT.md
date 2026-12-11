# Developing sweep

[![test](https://github.com/devloop01/sweep/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/devloop01/sweep/actions/workflows/test.yml)

sweep is a small Go program. Its dependencies are [Charm](https://github.com/charmbracelet)'s
Bubble Tea, Bubbles and Lip Gloss, which run and style the interactive screen (`tui.go`).
It builds for Apple Silicon Macs only (`//go:build darwin && arm64`).

## Build and test

Needs Go 1.27 or later.

```sh
make test      # go vet + go test -race
make lint      # staticcheck, every check
make build     # ./bin/sweep
make release   # dist/sweep-darwin-arm64
make demo      # re-record demo/sweep.gif for the README (needs vhs)
```

Tests only touch folders under `t.TempDir()`. The mount test attaches small
disk images with `hdiutil` and skips itself if that isn't possible.

To use your local build as `sweep`, run `go install .`. That replaces whatever
is in `~/go/bin/sweep`.

### Try it on a throwaway folder

sweep refuses to run in `/tmp` (it's under `/private`), so make the folder
somewhere in your home:

```sh
mkdir -p ~/sweep-playground/app/node_modules/pkg ~/sweep-playground/app/.next ~/sweep-playground/site/dist
echo keep > ~/sweep-playground/app/package.json
cd ~/sweep-playground && ~/path/to/sweep/bin/sweep -n
```

## Layout

| File | What's in it |
|---|---|
| `main.go` | Flags, prompt, output and exit codes |
| `term.go` | Scan status line, colors, terminal checks |
| `tui.go` | The interactive screen: list (by project with t), search (/), keys, key list, drawing, confirm dialog |
| `upgrade.go` | `sweep upgrade` and the new-version check (at most once a day; off with `SWEEP_NO_UPDATE_CHECK=1`) |
| `internal/sweep/doc.go` | What the package does |
| `internal/sweep/targets.conf` | Built-in target lists, embedded in the binary |
| `internal/sweep/targets.go` | Parsing and validating `targets.conf` and the user's config |
| `internal/sweep/guard.go` | Which folders sweep refuses to run in |
| `internal/sweep/scan.go` | Walking, matching, sizes, and the re-check before delete (`Vet`) |
| `internal/sweep/git.go` | Whether a target may hold real files: tracked, or build output git doesn't ignore |
| `internal/sweep/project.go` | Which project a folder belongs to, for grouping on the screen |
| `internal/sweep/remove.go` | Moving the vetted folders to the Trash, or deleting them, through an `os.Root` |
| `internal/sweep/trash.go` | Finding the Trash (`FindTrash`), naming folders in it, and the move itself |
| `CHANGELOG.md` | What changed in each release; each section is that release's notes |
| `install.sh` | The `curl … \| sh` installer |

## Safety rules

Every rule has tests. When in doubt, sweep skips a folder rather than deleting it.

- **Refused folders.** `/`, the home folder and every folder above it (such as
  `/Users`), `~/Library`, `~/Applications`, hidden folders directly in home
  (`~/.nvm`, `~/.vscode`, …), `/System`, `/Applications`, `/Library`, `/opt`,
  `/usr`, `/private` (so `/tmp` and `/var`), `/Volumes` itself, and anything in
  a `*.app`. Paths are compared by component and ignoring case, like APFS.
  "Home" means both `$HOME` and the home folder macOS has on record, since
  `$HOME` can be changed. Running as root is refused, because under `sudo`
  both can point at root's home.
- **No symlinks.** The walk never follows them, and a symlink or file with a
  target's name is skipped.
- **Never inside** `.git` folders, `*.app` bundles, or Trash folders
  (`.Trash`, `.Trashes`), so what's already in the Trash is never listed.
  None of these can be a target in `targets.conf` either.
- **Folders that may hold real files are kept** (`keep` in `git.go`). Inside
  a git repo, a target is kept if `git ls-files` lists anything in it (a
  committed `dist`, scripts in `build`) or if git can't answer: it isn't
  installed, times out, or the repo is broken. `dist`, `build`, `out` and
  `target` are also kept unless `git check-ignore -v` shows a rule that names
  the folder: untracked but not ignored may be new work, and a catch-all `*`
  (a repo around the whole home folder) says nothing about it. Outside a
  repo, git isn't run and those four are kept, since without git there's no
  way to tell they're only build output. Kept folders aren't listed; sweep
  prints how many it skipped. Checked during the scan and again before
  deleting, when git is asked afresh, once per repository for each batch
  of folders being deleted.
- **`.sweepignore`.** A folder containing an entry with this name is never
  entered, and a target containing one is skipped. The walk skips marked
  folders, and the re-check before delete looks for a marker at every level
  from DIR down, so a marker added after the scan still counts.
- **One volume.** The walk doesn't cross mount points, and a target with
  anything mounted inside it is skipped.
- **Prune on match.** sweep never looks inside a folder it already matched, so
  nothing is listed twice.
- **Re-check before delete.** Each folder must still be strictly inside DIR,
  reached without going through a symlink, a real directory on the same
  volume, and still a target. Deletion then goes through an `os.Root` opened
  before the scan, so nothing can lead outside DIR, and it deletes a folder
  only if it's the very one the scan saw (same device and inode), so a
  symlink or rename swapped in at the last moment can't redirect it to
  another folder inside DIR either. Known limit: a different folder swapped
  into the target's exact place between that check and the delete (see
  `remove.go`); that folder only ends up in the Trash.
- **Trash, never delete.** sweep only moves folders to the Trash; there's
  no way to delete for good. `FindTrash` picks `~/.Trash` when DIR is on the
  home folder's volume, otherwise the volume's `.Trashes/<uid>`, creating
  either if it's missing; it must be a real folder (not a symlink) on DIR's
  volume, so the move is one rename and never a copy. sweep finds it before
  scanning and stops if there's none (a dry run doesn't need one). The move
  is a `renameatx_np` from the parent folder `Remove` holds open, with
  `RENAME_EXCL`, so it moves exactly the checked folder and never replaces
  anything in the Trash. The folder is named after where it came from
  (`Code › web › node_modules`, numbered like Finder if taken), since
  Finder's Put Back only works for what Finder trashed; starting with DIR's
  name also keeps `.next` and friends visible in Finder. Tests replace `findTrash`
  with a temporary folder (`TestMain`), so they never touch the real Trash.
- **Interactive screen** (`tui.go`, when stdin and stdout are terminals and
  neither `-n` nor `-y` is given). It opens at once and the scan fills it in
  (`Progress.OnFound`). Space or enter selects (enter on a project's row
  collapses or opens it, and never deletes). `d` or ⌫ opens a confirm dialog
  for the selection (or the highlighted folder), and each confirmed folder
  goes through the same `Remove` re-check. The dialog keeps the folders'
  paths, so a re-sort while it's open can't change what gets deleted, and
  Cancel has focus first and other keys are ignored, so a held-down `d`
  never deletes. `/` opens a search line that filters the list as you
  type (by project name in the project view, by path otherwise); while it
  has focus every key types, so a `d` or `y` in a name never acts, and
  pasted text only reaches it (control characters dropped). `a` selects
  only what's listed, but a selection the search hides is kept, and `d`
  still acts on it; the search line says how many are hidden. As the list
  re-sorts, the cursor and selections stay on their folders, not rows;
  until the first key the cursor stays on the top row. Finished deletions
  are matched by path. Anything typed before the screen opens is discarded.
  Folders found while scanning are queued and added in batches, so the
  list is sorted once per batch, not once per folder. The folders of one
  confirm go to `RemoveEach` together and run in the background, at most
  one per CPU; quitting waits for them, also on SIGTERM and SIGHUP. Bubble Tea restores the terminal on
  every exit.
- **Prompt** (stdin a terminal but stdout not). Only `y`/`yes` proceeds.
  Piped input cancels unless `--yes` is given.
- **Output.** Control, format and line-separator characters in names print as
  `?`, so a folder name can't fake the list. Colors (sizes over 1 GB red,
  over 100 MB yellow, under 1 MB dim) are used only when stdout is a terminal
  and `NO_COLOR` isn't set. With more than 20 folders, those under 1 MB are
  folded into one counted line; they're still deleted. The scan status line goes to stderr, only when
  it's a terminal, and is erased before the list prints.

### Config validation

The built-in `targets.conf` and a user's `~/.config/sweep/targets.conf` use
the same flat, `.gitignore`-like format. Each line is a folder name or
`parent/child`; a trailing `/` is ignored. The user's lines add names, and
`!name` removes one. Paths, a leading `/`, wildcards, spaces, control
characters, `.`, `..`, `.git` and `*.app` are rejected, and so is a `!name`
that isn't in the list, so a typo can't silently leave a folder deletable. Any
mistake stops the run with the line number before scanning. A nested target is
dropped when its parent is a target too, so adding `.vercel` doesn't list
`.vercel/output` twice.

What goes in the built-in list: only folders tools regenerate for free.
Nothing that would make someone set a project up again (`.vercel`,
`.netlify`, `.wrangler`) is a default.

## Sizes

Sizes are allocated disk blocks (`Stat_t.Blocks * 512`, like `du`), not
apparent size. A file hard-linked into several targets is counted once, against
the first target in path order, so totals and order are the same every run.

## install.sh

Options for the installer:

```sh
curl -fsSL https://raw.githubusercontent.com/devloop01/sweep/main/install.sh | sh -s -- v0.3.0   # a specific release
curl -fsSL https://raw.githubusercontent.com/devloop01/sweep/main/install.sh | SWEEP_INSTALL_DIR=/some/dir sh
```

It checks the download against `SHA256SUMS`, times out and retries stalled
downloads, and installs to `~/.local/bin` by default. Files downloaded with
`curl` aren't quarantined by macOS, which is why the binary runs even though
it isn't signed. Signing and notarising would need an Apple Developer account.

CI runs the installer on every push.

The workflows pin each action to a commit SHA. Dependabot opens a pull request
each month when one of them has a new version.

## Releasing

First add a `## v0.4.0` section to `CHANGELOG.md`, saying what changed for
people who use sweep, and merge it to `main` like any other change. Then tag
that commit on `main`:

```sh
git tag -a v0.4.0 -m v0.4.0 && git push origin v0.4.0
```

GitHub Actions does the rest: it runs the tests, builds `sweep-darwin-arm64`,
checks that it reports the tag's version, writes `SHA256SUMS`, attests the
build, and publishes the release. The release notes are the tag's
`CHANGELOG.md` section, plus install commands and a link to the full list of
commits. The workflow reads `CHANGELOG.md` as it is at the tag, so a section
merged after tagging is missed. Without a section, the notes list the commit
subjects since the last release instead, and the run shows a warning. You can
still edit the notes on GitHub afterwards.

A tag with a `-`, like `v0.4.0-rc.1`, becomes a pre-release, which the
installer and `go install …@latest` ignore. Its notes are the commit
subjects, since no `CHANGELOG.md` section has its exact name. Use one to try a release first,
then delete it with `gh release delete v0.4.0-rc.1 --cleanup-tag`.

### Verifying a release binary

```sh
gh attestation verify ~/.local/bin/sweep -R devloop01/sweep
```

This confirms the binary was built by this repo's release workflow from the
tagged source.
