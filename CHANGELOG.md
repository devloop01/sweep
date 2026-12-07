# Changelog

What changed in each release. Each `## vX.Y.Z` section becomes that
release's notes on GitHub (see DEVELOPMENT.md, Releasing), so write for
people who use sweep. Inside a section, use bold lines, not `##` headings.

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
