//go:build darwin && arm64

// sweep finds node_modules and framework build/cache folders (.svelte-kit,
// .turbo, .next, ...) under a directory and moves them to the Trash.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/devloop01/sweep/internal/sweep"
)

var version = "dev" // set with -ldflags "-X main.version=..."

// findTrash is where folders go; tests swap it for a temporary folder so
// they never touch the real Trash.
var findTrash = sweep.FindTrash

const usage = `sweep moves node_modules and build/cache folders (.svelte-kit,
.turbo, .next, ...) under a folder to the Trash.

Usage:
  sweep [flags] [DIR]    DIR defaults to the current folder
  sweep upgrade          install the latest release

In a terminal, sweep opens a list that fills in as it scans, biggest first:
  ↑/↓ or j/k    move (g/G: top/bottom)
  space/enter   select or unselect a folder (enter on a project: collapse/open)
  a             select or unselect everything in the open tab
  d or ⌫        move the selected folders, or the highlighted one, to the Trash
                (in the caches tab: clear them, each with its own tool)
  1 / 2         folders tab, or package caches tab
  y / n         confirm or cancel
  s             sort by size, name, or last change
  t             group folders by project
  ←/→ or h/l    collapse or open a project (tab: next project, c: all)
  o             show the folder in Finder
  ?             list all keys
  q             quit
  The mouse works too: scroll, click rows, checkboxes and column names;
  double-click a row to select it.

Flags:
  -n, --dry-run   print the list, move nothing
  -y, --yes       move everything in the list to the Trash without asking
  -h, --help      show this help
      --version   print the version

A second tab (2) lists package manager caches (npm, bun, Go, Homebrew,
pip, uv). They don't go to the Trash: sweep runs the tool's own clean
command, and they download again when needed.

Folders in the Trash still take up space until you empty it. Everything
sweep removes by default comes back with npm/pnpm install or the next dev
or build run.

To change which folders it deletes, list names in
~/.config/sweep/targets.conf, one per line (!name to stop deleting one). See
https://github.com/devloop01/sweep#customize

sweep checks for a new release at most once a day; set
SWEEP_NO_UPDATE_CHECK=1 to turn that off.

To sweep a folder named upgrade, run sweep ./upgrade.
`

// env is everything run needs from the outside world, so tests can fake it.
type env struct {
	configPath     string // user's targets.conf; "" for built-in lists only
	statePath      string // where the screen remembers its view; "" to not remember
	asRoot         bool
	homes          []string // every path naming the home folder
	system         []string // refused system roots
	stdin          io.Reader
	isTTY          bool                                     // stdin is a terminal
	color          bool                                     // stdout takes ANSI colors
	cols           int                                      // stdout's width; 0 when it isn't a terminal
	size           func() (cols, rows int)                  // terminal size for the interactive screen
	afterScan      func()                                   // tests: called when the interactive scan ends
	replyWait      time.Duration                            // tests: how long quitting waits for the terminal's color reply; 0 means a second
	live           bool                                     // stderr is a terminal: show scan progress
	flushInput     func()                                   // discards type-ahead before the prompt; nil in tests
	caches         func(*sweep.Progress, func(sweep.Cache)) // finds package caches for the screen; nil in tests
	clean          func(sweep.Cache) (int64, error)         // clears one; tests swap in a fake
	stdout, stderr io.Writer
	workers        int
}

func main() {
	if bi, ok := debug.ReadBuildInfo(); ok && version == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = bi.Main.Version // go install ...@v1.2.3
	}
	if len(os.Args) == 2 && os.Args[1] == "upgrade" {
		exe, err := os.Executable()
		if err == nil {
			exe, err = filepath.EvalSymlinks(exe)
		}
		if err == nil {
			err = upgrade(repoURL, exe, version, os.Stdout)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "sweep:", err)
			os.Exit(1)
		}
		return
	}
	// Look for a newer release while sweep runs; say so at the end if the
	// answer is in by then. Never waits, and only for a person at a
	// terminal. GitHub is asked at most once a day, and not at all with
	// SWEEP_NO_UPDATE_CHECK set.
	notice := make(chan string, 1)
	if _, release := numbers(version); release && isTerminal(os.Stderr) && os.Getenv("SWEEP_NO_UPDATE_CHECK") == "" {
		go func() {
			ask := func() (string, error) { return latest(repoURL) }
			if tag, err := latestCached(stateFile("latest.json"), time.Now(), ask); err == nil && newer(tag, version) {
				notice <- fmt.Sprintf("sweep %s is out (you have %s). Run sweep upgrade to update.", tag, version)
			}
		}()
	}
	cols := 0
	if isTerminal(os.Stdout) {
		cols = termWidth(os.Stdout)
	}
	code := run(os.Args[1:], env{
		configPath: configPath(), statePath: statePath(), cols: cols,
		size:   func() (int, int) { return termSize(os.Stdout) },
		asRoot: os.Geteuid() == 0, homes: sweep.Homes(), system: sweep.SystemRoots,
		stdin: os.Stdin, isTTY: isTerminal(os.Stdin), flushInput: flushTypeahead,
		color:  colorOK(isTerminal(os.Stdout), os.Getenv),
		live:   isTerminal(os.Stderr) && os.Getenv("TERM") != "dumb",
		stdout: os.Stdout, stderr: os.Stderr,
		workers: runtime.NumCPU(),
		caches: func(p *sweep.Progress, found func(sweep.Cache)) {
			if home, err := os.UserHomeDir(); err == nil {
				sweep.FindCaches(home, os.Getenv, p, found)
			}
		},
		clean: func(c sweep.Cache) (int64, error) {
			home, err := os.UserHomeDir()
			if err != nil {
				return 0, err
			}
			return sweep.ClearCache(home, c)
		},
	})
	select {
	case msg := <-notice:
		fmt.Fprintln(os.Stderr, msg)
	default:
	}
	os.Exit(code)
}

// configPath is $XDG_CONFIG_HOME/sweep/targets.conf, or
// ~/.config/sweep/targets.conf when that isn't set.
func configPath() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "sweep", "targets.conf")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "sweep", "targets.conf")
}

// statePath is where the screen remembers its view: stateFile("screen.json").
func statePath() string { return stateFile("screen.json") }

// stateFile is $XDG_STATE_HOME/sweep/name, or ~/.local/state/sweep/name
// when that isn't set; "" if there's no home folder.
func stateFile(name string) string {
	if dir := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "sweep", name)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "sweep", name)
}

// flushTypeahead discards anything typed while scanning, so a "y" and
// Enter pressed early can't answer the prompt before the list is shown.
func flushTypeahead() {
	fread := int32(1) // FREAD from <sys/fcntl.h>: flush input only
	syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), syscall.TIOCFLUSH, uintptr(unsafe.Pointer(&fread)))
}

func run(args []string, e env) int {
	fs := flag.NewFlagSet("sweep", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() {}
	var dryRun, yes, showVersion bool
	for _, f := range []struct {
		p           *bool
		short, long string
	}{{&dryRun, "n", "dry-run"}, {&yes, "y", "yes"}} {
		fs.BoolVar(f.p, f.short, false, "")
		fs.BoolVar(f.p, f.long, false, "")
	}
	fs.BoolVar(&showVersion, "version", false, "")

	// flag stops at the first positional, so take it and keep parsing to
	// allow flags after DIR. Everything after "--" is positional.
	var dirs []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(e.stdout, usage)
				return 0
			}
			fmt.Fprint(e.stderr, usage)
			return 2
		}
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			dirs = append(dirs, rest...)
			break
		}
		dirs, args = append(dirs, rest[0]), rest[1:]
	}
	if showVersion {
		fmt.Fprintln(e.stdout, version)
		return 0
	}
	if len(dirs) > 1 {
		fmt.Fprintf(e.stderr, "sweep: expected at most one DIR, got %d\n%s", len(dirs), usage)
		return 2
	}
	dir := "."
	if len(dirs) == 1 {
		dir = dirs[0]
	}
	if e.asRoot {
		// Under sudo both $HOME and the user record can point at root's
		// home, so the home-folder guard can't be trusted.
		fmt.Fprintln(e.stderr, "sweep: refusing to run as root. Run it without sudo.")
		return 1
	}

	root, err := sweep.Resolve(dir)
	if err == nil {
		err = sweep.CheckRoot(root, e.homes, e.system)
	}
	var r *os.Root
	if err == nil {
		r, err = sweep.Open(root) // before scanning: deletion stays in this folder
	}
	if err != nil {
		fmt.Fprintln(e.stderr, "sweep:", printable(err.Error()))
		return 1
	}
	defer r.Close()

	targets, custom := sweep.DefaultTargets(), false
	if e.configPath != "" {
		if targets, custom, err = sweep.LoadTargets(e.configPath); err != nil {
			fmt.Fprintln(e.stderr, "sweep:", printable(err.Error()))
			return 1
		}
	}
	if custom {
		fmt.Fprintf(e.stdout, "Using targets from %s\n", printable(e.configPath))
	}
	// Folders go to the Trash. Find it before scanning, so a disk without
	// one stops the run up front.
	var trash string
	if !dryRun {
		if trash, err = findTrash(root); err != nil {
			fmt.Fprintln(e.stderr, "sweep: can't use the Trash here:", printable(err.Error()))
			return 1
		}
	}
	// In a terminal, deleting is interactive: the list opens at once and
	// fills in as the scan runs. -n only lists; -y deletes everything.
	if !dryRun && !yes && e.isTTY && e.cols > 0 {
		return interactive(e, r, targets, root, trash)
	}
	fmt.Fprintf(e.stdout, "Scanning %s ...\n", printable(root))
	var progress sweep.Progress
	stop := watch(e, &progress, root)
	cands, kept := sweep.Scan(root, targets, e.workers, &progress)
	stop()
	// Kept folders aren't listed, but a dist/ that survives shouldn't be a mystery.
	skipped := func() {
		if len(kept) > 0 {
			fmt.Fprintln(e.stdout, skipped(len(kept)))
		}
	}
	if len(cands) == 0 {
		fmt.Fprintln(e.stdout, "Nothing to clean.")
		skipped()
		return 0
	}
	// Paths on the left, then when it fits how long ago each folder changed,
	// then sizes, right-aligned in columns after the longest path and kept
	// within the terminal. A longer path isn't cut (it's a list of what gets
	// deleted); it just pushes its own columns along.
	//
	// In a long list, folders under 1 MB are folded into one line: they're
	// most of the rows but hardly any of the space. They're still deleted.
	shown := len(cands)
	if len(cands) > 20 {
		shown = slices.IndexFunc(cands, func(c sweep.Candidate) bool { return c.Size < 1_000_000 })
		if shown < 0 {
			shown = len(cands)
		}
	}
	paths := make([]string, shown)
	var total, folded int64
	var foldedTouched time.Time
	for i, c := range cands {
		total += c.Size
		if i >= shown {
			folded += c.Size
			if c.Touched.After(foldedTouched) {
				foldedTouched = c.Touched
			}
			continue
		}
		rel, _ := filepath.Rel(root, c.Path)
		paths[i] = printable(rel)
	}
	foldLabel := "+ " + strings.Replace(folders(len(cands)-shown), "folder", "small folder", 1) + " (under 1 MB each)"
	totalLabel := folders(len(cands))
	if free := diskFree(root); free > 0 {
		totalLabel += " · " + human(free) + " free"
	}
	col := utf8.RuneCountInString(totalLabel)
	for _, l := range paths {
		col = max(col, utf8.RuneCountInString(l))
	}
	if shown < len(cands) {
		col = max(col, utf8.RuneCountInString(foldLabel))
	}
	width := e.cols
	if width == 0 {
		width = 80
	}
	ageW := 0 // "3mo ago" plus its gap, only where there's room for it
	if width >= 50 {
		ageW = 10
	}
	col = max(min(col, width-13-ageW), 1) // 2 spaces + 10 for the size + 1 spare
	now := time.Now()
	row := func(label, labelStyle string, touched time.Time, size int64, style string) {
		pad := strings.Repeat(" ", max(col-utf8.RuneCountInString(label), 0))
		ages := ""
		if ageW > 0 {
			ages = e.paint(dim, fmt.Sprintf("  %8s", age(touched, now)))
		}
		fmt.Fprintf(e.stdout, "%s%s%s  %s\n", e.paint(labelStyle, label), pad, ages, e.paint(style, fmt.Sprintf("%10s", human(size))))
	}
	for i, p := range paths {
		row(p, "", cands[i].Touched, cands[i].Size, sizeStyle(cands[i].Size))
	}
	if shown < len(cands) {
		row(foldLabel, dim, foldedTouched, folded, dim)
	}
	fmt.Fprintln(e.stdout, strings.Repeat("-", col+12+ageW))
	row(totalLabel, bold, time.Time{}, total, bold)
	skipped()

	if dryRun {
		fmt.Fprintln(e.stdout, "Dry run: nothing moved.")
		return 0
	}
	if !yes && !confirm(e) {
		fmt.Fprintln(e.stdout, "Cancelled.")
		return 0
	}

	deleted, errs := sweep.Remove(r, targets, cands, e.workers, trash)
	var freed int64
	for _, c := range deleted {
		freed += c.Size
	}
	for _, err := range errs {
		fmt.Fprintln(e.stderr, "sweep:", printable(err.Error()))
	}
	if len(errs) > 0 {
		fmt.Fprintln(e.stdout, summary(len(deleted), len(cands), freed))
		return 1
	}
	fmt.Fprintln(e.stdout, e.paint(green, summary(len(deleted), len(deleted), freed)))
	fmt.Fprintln(e.stdout, emptyHint)
	return 0
}

// emptyHint follows a move to the Trash, which frees nothing by itself.
const emptyHint = "Empty the Trash to get the space back."

// summary says n of the total folders asked for, holding about size
// bytes, went to the Trash.
func summary(n, total int, size int64) string {
	what := folders(total)
	if n != total {
		what = fmt.Sprintf("%d of %s", n, what)
	}
	return fmt.Sprintf("Moved %s to the Trash, about %s.", what, human(size))
}

// confirm asks once. Only y/yes proceeds; EOF or a non-terminal stdin cancels.
func confirm(e env) bool {
	fmt.Fprint(e.stdout, "Move all of these to the Trash? [y/N] ")
	if !e.isTTY {
		fmt.Fprintln(e.stdout)
		fmt.Fprintln(e.stderr, "sweep: stdin is not a terminal; use --yes to go ahead without asking.")
		return false
	}
	if e.flushInput != nil {
		e.flushInput()
	}
	line, err := bufio.NewReader(e.stdin).ReadString('\n')
	if err != nil {
		fmt.Fprintln(e.stdout)
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// folders returns "1 folder" or "n folders".
func folders(n int) string {
	if n == 1 {
		return "1 folder"
	}
	return fmt.Sprintf("%d folders", n)
}

// human formats bytes with one decimal, in the decimal units macOS uses
// (Finder, Get Info, About This Mac): 1 GB is 1,000,000,000 bytes.
func human(b int64) string {
	const k = 1000.0
	switch f := float64(b); {
	case f >= k*k*k*k:
		return fmt.Sprintf("%.1f TB", f/(k*k*k*k))
	case f >= k*k*k:
		return fmt.Sprintf("%.1f GB", f/(k*k*k))
	case f >= k*k:
		return fmt.Sprintf("%.1f MB", f/(k*k))
	default:
		return fmt.Sprintf("%.1f KB", f/k)
	}
}

// printable replaces control and format characters (newlines, bidi
// overrides, zero-width), line/paragraph separators and invalid UTF-8 with
// '?', so a folder name can't spoof the list.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return '?'
		}
		return r
	}, s)
}

// skipped says how many build folders sweep left alone.
func skipped(n int) string {
	return fmt.Sprintf("Skipped %s that may hold your files (outside git, or not ignored by git).", folders(n))
}
