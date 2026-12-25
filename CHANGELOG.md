# Changelog

What changed in each release. Each `## vX.Y.Z` section becomes that
release's notes on GitHub (see DEVELOPMENT.md, Releasing), so write for
people who use sweep. Inside a section, use bold lines, not `##` headings.

## v1.4.1

**Fixes**
- Holding `⌫` to erase a search no longer opens the "Move to Trash?" dialog. On an empty search it now does nothing; `esc` or `enter` closes the search.
- `d` works on selected folders when the search matches nothing.
- An error is no longer cut off by the search on the same line, and a long search keeps its end and the number of hidden selected folders in view.
- Accented names match however macOS stores the accent.
- `ctrl+w` no longer breaks the search after a no-break or full-width space.

## v1.4.0

**Search**
- Press `/` and type to filter the list as you type. When folders are grouped by project (`t`), it matches project names; otherwise it matches each folder's path. Case doesn't matter, and several words must all match.
- `enter` keeps the filter so you can select and delete from it; `esc` clears it. With no search, `esc` quits as before.
- While you type, every key goes into the search, so a `d` or `y` in a name never deletes anything.
- `a` selects only what's listed. Folders you selected before searching stay selected and are still moved by `d`; the line under the list says how many are hidden.
- The key bar no longer shows `1` and `2` when the tabs above the list already do, to make room for `/`.

**Development**
- Updated Bubble Tea, Bubbles, Lip Gloss and other Go dependencies (#13), and actions/setup-go (#12).
- Release notes now come from this file (#15).

## v1.3.0

**Faster with big project folders**
- The list stays responsive while a scan finds thousands of folders: it's now sorted once per batch of finds instead of once per folder.
- Moving many folders to the Trash at once is quicker. The safety check before each move now asks git once per repository for the whole batch, instead of once or twice per folder. It still asks right before deleting.

**Update check**
- sweep checks for a new release at most once a day instead of on every run.
- Set `SWEEP_NO_UPDATE_CHECK=1` to turn the check off. `sweep upgrade` still always checks.

**Fixes**
- No more 10-second waits per folder when `GIT_FLUSH=0` is set in your environment.
- A folder that is both a package cache and a build folder sweep found is now listed once, in one tab. Before, it could show in both tabs, and acting on one row could act on the other.

**Development**
- `make lint` runs [staticcheck](https://staticcheck.dev), and CI runs it on every change (#14).
- A test retries detaching its disk image when macOS reports it busy (#11).
