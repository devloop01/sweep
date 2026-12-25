//go:build darwin && arm64

package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/devloop01/sweep/internal/sweep"
	"golang.org/x/text/unicode/norm"
)

// The interactive screen: it opens at once and fills in while the scan
// runs. Move with the arrow keys, space or enter selects, d moves the
// selected folders (or the highlighted one) to the Trash after asking, /
// filters the list by name, q quits. screen holds the list and its
// rules; Bubble Tea (model, below) runs it in the terminal.

type state int

const (
	ready state = iota
	deleting
	deleted
	failed
)

type item struct {
	cand     sweep.Candidate
	path     string // relative to DIR, printable
	state    state
	selected bool
	proj     *project     // nil outside any project
	sub      string       // path inside the project, printable
	cache    *sweep.Cache // a package manager's cache, cleared by its tool; nil for a folder
}

// layout is where view drew what clicks can hit, by line and column.
type layout struct {
	head     int       // line of the column names, -1 if none
	tabs     int       // line of the tabs, -1 if none
	tabCols  [2][2]int // columns of the folders and caches tabs: [from, to)
	cols     [3][2]int // columns of Folder, Touched, Size: [from, to)
	list     int       // line of the first list row
	shown    []string  // rowID of each list row drawn, top to bottom
	buttons  int       // line of the dialog's buttons, -1 if none
	del, can [2]int    // columns of Delete and Cancel: [from, to)
}

// savedView is what the screen remembers between runs: the project view and the
// sort order. The cursor and folded projects depend on what's on disk, so
// they start fresh.
type savedView struct {
	Projects bool   `json:"projects"`
	Sort     string `json:"sort"`
}

var orderNames = []string{bySize: "size", byName: "name", byRecent: "recent"}

func viewOf(s *screen) savedView { return savedView{s.tree, orderNames[s.order]} }

// loadView applies the view saved at path, if any, and returns it. A missing
// or broken file means the defaults.
func loadView(path string, s *screen) savedView {
	if path == "" {
		return viewOf(s)
	}
	var v savedView
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &v) == nil {
		s.tree = v.Projects
		if i := slices.Index(orderNames, v.Sort); i >= 0 {
			s.order = order(i)
		}
	}
	return viewOf(s)
}

// saveView writes v to path. Failing only means it's not remembered.
func saveView(path string, v savedView) {
	if path == "" {
		return
	}
	b, _ := json.Marshal(v)
	if os.MkdirAll(filepath.Dir(path), 0o755) == nil {
		os.WriteFile(path, append(b, '\n'), 0o644)
	}
}

// order is what the list is sorted by. s cycles through them in the
// columns' order, left to right: Folder, Touched, then back to Size.
type order int

const (
	bySize   order = iota // biggest first
	byName                // A to Z
	byRecent              // most recently changed first
)

// project is the project a folder belongs to: a monorepo, or one app.
type project struct {
	sweep.Project
	name string // relative to DIR, printable
}

// group is what the list sorts and groups folders by: the project, when
// the screen shows projects.
func (s *screen) group(it item) string {
	if s.tree && it.proj != nil {
		return "\x00" + it.proj.Dir
	}
	return it.cand.Path
}

// row is one line of the list: a folder, items[i], or the name of a project
// with more than one folder, which are items[i:i+n]. Header rows aren't
// folders and are never deleted: space and d on one act on its folders,
// enter collapses or opens it.
type row struct {
	i, n        int
	head        bool
	child, last bool // the folder is listed under its project's name
}

// screen is the interactive list, separate from the terminal so it can be
// tested with plain key names.
type screen struct {
	items     []item // folders, in list order
	rows      []row  // the list as shown, with project names; cursor and top index it
	total     int64
	freed     int64
	skipped   int
	scanning  bool
	checked   int64 // folders the scan has looked at
	cursor    int
	top       int // first visible row
	page      int // visible rows, from the last view
	quitting  bool
	message   string
	deletions int             // in progress
	moved     bool            // a key was pressed; until then the cursor stays on the top row
	topSince  time.Time       // when the top row last changed while the cursor sat there
	ask       []string        // folders the confirm dialog asks about; nil when it's closed
	tree      bool            // folders are listed under their project (t)
	order     order           // what the list is sorted by (s)
	folded    map[string]bool // projects collapsed to one row, by folder
	helping   bool            // the key list (?) is open
	reveal    string          // a folder to show in Finder (o), for the model to open
	drawn     layout          // where the last frame put things, for clicks
	lastClick struct {        // the last click on a row, to spot a double-click
		row string
		at  time.Time
	}
	finding  bool            // package caches are still being looked for
	onCaches bool            // the caches tab (2) is open, not the folders tab (1)
	cleared  int64           // bytes clearing caches freed
	free     int64           // free space on DIR's disk, 0 if unknown
	disk     int64           // DIR's disk size, 0 if unknown
	dir      string          // DIR as shown in the frame's title, printable
	yes      bool            // the dialog's Move to Trash button has focus (Cancel does at first)
	listed   map[string]bool // every item's path, so none is listed twice
	query    string          // the search (/): only folders whose name matches are listed
	typing   bool            // the search line has focus: keys type into the query
}

// moveButton is the label of the dialog's button that goes ahead.
const moveButton = "Move to Trash"

// clearButton goes ahead when the dialog clears caches.
const clearButton = "Clear"

// add puts a folder the scan just found into the list, biggest first.
func (s *screen) add(c sweep.Candidate, path string) { s.addIn(c, path, nil) }

// addIn adds a folder that belongs to project p, listed under its name.
func (s *screen) addIn(c sweep.Candidate, path string, p *project) {
	s.addAll([]found{{c, path, p}})
}

// addAll adds folders the scan found, sorting the list once for all of
// them: a scan can find thousands, faster than the list could be sorted
// for each.
func (s *screen) addAll(fs []found) {
	for _, f := range fs {
		it := item{cand: f.cand, path: f.path, proj: f.proj}
		if f.proj != nil {
			rel, _ := filepath.Rel(f.proj.Dir, f.cand.Path)
			it.sub = printable(rel)
		}
		s.put(it)
	}
	if len(fs) > 0 {
		s.sort()
	}
}

// put lists it, unless an item with its path already is: a folder the scan
// found and a package cache can be the same folder (DIR inside a cache, or
// a cache moved into DIR), and it must be listed, and acted on, only once.
func (s *screen) put(it item) bool {
	if s.listed[it.cand.Path] {
		return false
	}
	if s.listed == nil {
		s.listed = map[string]bool{}
	}
	s.listed[it.cand.Path] = true
	s.items = append(s.items, it)
	s.total += it.cand.Size
	return true
}

// addCache lists a package manager's cache, in the caches tab.
func (s *screen) addCache(c sweep.Cache) {
	where := c.Dir
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, c.Dir); err == nil && filepath.IsLocal(rel) {
			where = "~/" + rel
		}
	}
	if s.put(item{cand: sweep.Candidate{Path: c.Dir, Size: c.Size}, path: c.Name + " · " + printable(where), cache: &c}) {
		s.sort()
	}
}

// finish takes the scan's final sizes (hard links counted once) and how
// many folders it kept.
func (s *screen) finish(cands []sweep.Candidate, kept int) {
	final := map[string]int64{}
	for _, c := range cands {
		final[c.Path] = c.Size
	}
	s.total = 0
	for i := range s.items {
		if size, ok := final[s.items[i].cand.Path]; ok && s.items[i].state != deleted {
			s.items[i].cand.Size = size
		}
		s.total += s.items[i].cand.Size
	}
	s.sort()
	s.scanning, s.skipped = false, kept
}

// sort orders the list biggest first, each project's folders together
// under its name. Once a key has been pressed the cursor stays on the same
// row, not the same line, so space never deletes a folder that just slid
// under it. Before that it stays on the top line.
func (s *screen) sort() {
	var at string
	if len(s.rows) > 0 {
		at = s.rowID(s.rows[s.cursor])
	}
	// A project sorts by its folders' total size or newest change.
	sum, newest, n := map[string]int64{}, map[string]time.Time{}, map[string]int{}
	for _, it := range s.items {
		g := s.group(it)
		sum[g] += it.cand.Size
		if it.cand.Touched.After(newest[g]) {
			newest[g] = it.cand.Touched
		}
		n[g]++
	}
	slices.SortStableFunc(s.items, func(a, b item) int {
		ga, gb := s.group(a), s.group(b)
		var byGroup, byFolder int
		switch s.order {
		case bySize:
			byGroup, byFolder = cmp.Compare(sum[gb], sum[ga]), cmp.Compare(b.cand.Size, a.cand.Size)
		case byRecent:
			byGroup, byFolder = newest[gb].Compare(newest[ga]), b.cand.Touched.Compare(a.cand.Touched)
		}
		// Then by name: a project's folder, else the folder itself.
		return cmp.Or(byGroup, strings.Compare(strings.TrimPrefix(ga, "\x00"), strings.TrimPrefix(gb, "\x00")),
			byFolder, strings.Compare(a.cand.Path, b.cand.Path))
	})
	s.rows = s.rows[:0]
	shown := s.matcher()
	for i, it := range s.items {
		if !s.inTab(it) || !shown(it) {
			continue // caches have no project, and the search matches a whole project, so a project's folders stay together
		}
		g := s.group(it)
		many := n[g] > 1
		if many && (i == 0 || s.group(s.items[i-1]) != g) {
			s.rows = append(s.rows, row{i: i, n: n[g], head: true})
		}
		if many && s.folded[it.proj.Dir] {
			continue
		}
		s.rows = append(s.rows, row{i: i, n: 1, child: many, last: many && (i+1 == len(s.items) || s.group(s.items[i+1]) != g)})
	}
	switch {
	case len(s.rows) == 0:
	case !s.moved:
		if s.rowID(s.rows[0]) != at {
			s.topSince = time.Now()
		}
	case at != "":
		s.cursor = max(slices.IndexFunc(s.rows, func(r row) bool { return s.rowID(r) == at }), 0)
	}
	s.cursor = max(min(s.cursor, len(s.rows)-1), 0)
}

// matcher is what the search lists: in the project view, the folders of
// projects whose name matches, else folders whose path does. Every word of
// the query must be in it, in any case. macOS paths can hold é as e plus an
// accent where the keyboard types one character, so both are composed first.
func (s *screen) matcher() func(item) bool {
	words := strings.Fields(norm.NFC.String(strings.ToLower(s.query)))
	return func(it item) bool {
		name := it.path
		if s.tree && it.proj != nil {
			name = it.proj.name
		}
		name = norm.NFC.String(strings.ToLower(name))
		for _, w := range words {
			if !strings.Contains(name, w) {
				return false
			}
		}
		return true
	}
}

// search sets the query and lists what matches, the cursor on the top row.
func (s *screen) search(q string) {
	if q == s.query {
		return
	}
	s.query = q
	s.sort()
	s.cursor, s.top = 0, 0
}

// input applies a key while the search line has focus (k is Bubble Tea's
// name for it, text what it types): the list filters as the query changes.
// enter keeps the filter and gives the keys back to the list; esc clears it.
func (s *screen) input(k, text string) {
	switch k {
	case "esc":
		s.typing = false
		s.search("")
	case "enter":
		s.typing = false
	case "backspace", "ctrl+h":
		// On an empty search it does nothing. Closing it would hand the next
		// backspace of a held key to the list, where it deletes.
		if q := []rune(s.query); len(q) > 0 {
			s.search(string(q[:len(q)-1]))
		}
	case "ctrl+w": // the last word
		q := strings.TrimRightFunc(s.query, unicode.IsSpace)
		i := strings.LastIndexFunc(q, unicode.IsSpace)
		if i < 0 {
			s.search("")
			return
		}
		_, n := utf8.DecodeRuneInString(q[i:]) // a no-break space is 2 bytes
		s.search(q[:i+n])
	case "ctrl+u":
		s.search("")
	case "up", "ctrl+p":
		s.key("up")
	case "down", "ctrl+n":
		s.key("down")
	case "pgup", "pgdown":
		s.key(keyNames[k])
	case "ctrl+c", "ctrl+d":
		s.typing = false
		s.key("interrupt")
	default:
		// Typed or pasted text, without control characters (a pasted
		// newline must not end the search, let alone confirm anything).
		text = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				return -1
			}
			return r
		}, text)
		if text != "" {
			s.search(s.query + text)
		}
	}
}

// rowID names a row so the cursor can find it again after a re-sort.
func (s *screen) rowID(r row) string {
	if r.head {
		return "project:" + s.items[r.i].proj.Dir
	}
	return s.items[r.i].cand.Path
}

// under is the folders on the cursor's row: one, or a project's.
func (s *screen) under() []int {
	r := s.rows[s.cursor]
	var is []int
	for i := r.i; i < r.i+r.n; i++ {
		is = append(is, i)
	}
	return is
}

func (s *screen) find(path string) int {
	return slices.IndexFunc(s.items, func(it item) bool { return it.cand.Path == path })
}

// key applies one key. It returns the folders to delete, if any; only
// answering the confirm dialog does. The cursor never moves on its own.
func (s *screen) key(k string) (del []sweep.Candidate) {
	if k == "interrupt" {
		// ctrl+c and ctrl+d quit from anywhere, the key list included; q
		// there is "any key", and only closes it.
		s.helping, k = false, "quit"
	}
	if s.helping {
		s.helping = false // any key closes the key list
		return nil
	}
	if s.ask != nil && k != "quit" {
		return s.answer(k)
	}
	if k == "help" {
		s.helping = true
		return nil
	}
	if k == "search" {
		s.typing, s.moved = true, true
		return nil
	}
	if k == "esc" && s.query != "" {
		s.search("") // esc clears the search first, and quits only after
		return nil
	}
	if k == "quit" || k == "esc" {
		s.quitting, s.ask = true, nil
	}
	if k == "folders" || k == "caches" {
		if s.onCaches != (k == "caches") {
			s.onCaches, s.cursor, s.top, s.query, s.typing = k == "caches", 0, 0, "", false
			s.sort()
		}
		return nil
	}
	if len(s.rows) == 0 && k == "tree" && s.query != "" {
		// Nothing matches in this view; the other may have something.
		s.tree = !s.tree
		s.sort()
		return nil
	}
	picked := slices.ContainsFunc(s.items, func(it item) bool { return it.selected && s.inTab(it) })
	// With nothing listed, d still acts on selected folders the search hides.
	if len(s.rows) == 0 && !(k == "delete" && picked) || k == "yes" || k == "no" || !s.tree && (k == "left" || k == "right" || k == "next" || k == "prev" || k == "fold") {
		return nil // keys that do nothing here must not unpin the cursor
	}
	if !s.moved {
		s.moved = true
		// The top row just changed: this key may have been meant for the
		// folder that was there. It only stops the cursor following the top.
		if (k == "space" || k == "enter" || k == "delete") && time.Since(s.topSince) < 500*time.Millisecond {
			return nil
		}
	}
	last := len(s.rows) - 1
	switch k {
	case "up":
		s.cursor = max(s.cursor-1, 0)
	case "down":
		s.cursor = min(s.cursor+1, last)
	case "pgup":
		s.cursor = max(s.cursor-max(s.page, 1), 0)
	case "pgdn":
		s.cursor = min(s.cursor+max(s.page, 1), last)
	case "home":
		s.cursor = 0
	case "end":
		s.cursor = last
	case "space":
		s.toggle()
	case "all":
		// Select every folder still there, or unselect all if they all are.
		// Only the open tab: caches are never picked along with folders.
		// And only what the search lists; others keep their selection.
		match := s.matcher()
		shown := func(it item) bool { return s.inTab(it) && match(it) }
		all := !slices.ContainsFunc(s.items, func(it item) bool { return shown(it) && it.state == ready && !it.selected })
		for i := range s.items {
			if shown(s.items[i]) {
				s.items[i].selected = !all && s.items[i].state == ready
			}
		}

	case "left", "right", "fold":
		// Collapse or open the cursor's project (c: every project). From a
		// folder inside it, the cursor moves up to the project's row.
		dir := ""
		if it := s.items[s.rows[s.cursor].i]; it.proj != nil && (s.rows[s.cursor].head || s.rows[s.cursor].child) {
			dir = it.proj.Dir
		}
		if s.folded == nil {
			s.folded = map[string]bool{}
		}
		switch {
		case k == "fold":
			// Collapse all, or open all if they all are.
			all := true
			for _, r := range s.rows {
				all = all && (!r.head || s.folded[s.items[r.i].proj.Dir])
			}
			for _, r := range s.rows {
				if r.head {
					s.folded[s.items[r.i].proj.Dir] = !all
				}
			}
			s.refold(dir)
		case dir != "":
			s.folded[dir] = k == "left"
			s.refold(dir)
		}
	case "next", "prev":
		// Jump to the next project's row, or back to the previous one (from
		// a folder inside a project, back to its row).
		step := 1
		if k == "prev" {
			step = -1
		}
		for i := s.cursor + step; i >= 0 && i < len(s.rows); i += step {
			if s.rows[i].head {
				s.cursor = i
				break
			}
		}
	case "sort":
		s.order = (s.order + 1) % 3
		s.sort()
	case "tree":
		// Stay on the same folder; from a project's row, its first one.
		at := s.items[s.rows[s.cursor].i].cand.Path
		s.tree = !s.tree
		s.sort()
		s.cursor = max(slices.IndexFunc(s.rows, func(r row) bool { return !r.head && s.rowID(r) == at }), 0)
	case "open":
		if r := s.rows[s.cursor]; r.head {
			s.reveal = s.items[r.i].proj.Dir
		} else {
			s.reveal = s.items[r.i].cand.Path
		}
	case "enter":
		// Acts on the row: a project collapses or opens, a folder is
		// selected like with space. It never deletes.
		if r := s.rows[s.cursor]; r.head {
			s.toggleFold(s.items[r.i].proj.Dir)
		} else {
			s.toggle()
		}
	case "delete":
		// Ask first. The dialog keeps the folders' paths, so a re-sort
		// while it's open can't change what gets deleted.
		if s.quitting {
			return nil
		}
		var here []int
		if len(s.rows) > 0 {
			here = s.under()
		}
		for i, it := range s.items {
			if it.state == ready && s.inTab(it) && (it.selected || !picked && slices.Contains(here, i)) {
				s.ask = append(s.ask, it.cand.Path)
			}
		}
		s.yes = false
	}
	return nil
}

// answer applies a key while the confirm dialog is open. Cancel has focus
// first and other keys are ignored, so a held-down d leaves it open and
// deletes nothing.
func (s *screen) answer(k string) (del []sweep.Candidate) {
	switch k {
	case "left", "right", "next", "prev":
		s.yes = !s.yes
		return nil
	case "enter", "yes":
		if !s.yes && k == "enter" {
			break
		}
		at := make(map[string]int, len(s.items)) // s.find for each would be slow for thousands
		for i, it := range s.items {
			at[it.cand.Path] = i
		}
		for _, p := range s.ask {
			i, ok := at[p]
			if !ok {
				continue
			}
			if it := &s.items[i]; it.state == ready {
				it.state, it.selected = deleting, false
				s.deletions++
				del = append(del, it.cand)
			}
		}
		s.message = ""
	case "no", "esc":
	default:
		return nil // other keys leave the dialog open
	}
	s.ask = nil
	return del
}

// done records how deleting the folder at path went. Folders are matched
// by path because the list may have been re-sorted meanwhile.
func (s *screen) done(path string, err error) {
	s.deletions--
	i := s.find(path)
	if err != nil {
		s.items[i].state = failed
		s.message = printable(err.Error())
		return
	}
	s.items[i].state = deleted
	s.freed += s.items[i].cand.Size
}

// inTab reports whether it is listed in the open tab.
func (s *screen) inTab(it item) bool { return (it.cache != nil) == s.onCaches }

// cleaned records how clearing the cache at path went.
func (s *screen) cleaned(path string, freed int64, err error) {
	s.deletions--
	i := s.find(path)
	s.cleared += freed
	if err != nil {
		s.items[i].state = failed
		s.message = printable(err.Error())
		return
	}
	s.items[i].state = deleted
}

// click applies a left click at column x, line y of the last frame: it
// presses a dialog button, sorts by a column, or moves the cursor to a row
// and ticks its checkbox or folds its project if that was hit. A row is
// found by what was drawn there, so a re-sort since can't change the folder.
func (s *screen) click(x, y int) (del []sweep.Candidate) {
	in := func(r [2]int) bool { return x >= r[0] && x < r[1] }
	d := s.drawn
	switch {
	case s.helping:
		s.helping = false
		return nil
	case s.ask != nil:
		if y == d.buttons && in(d.del) {
			s.yes = true
			return s.answer("enter")
		}
		if y == d.buttons && in(d.can) {
			return s.answer("no")
		}
		return nil
	case y == d.tabs && in(d.tabCols[0]):
		s.key("folders")
		return nil
	case y == d.tabs && in(d.tabCols[1]):
		s.key("caches")
		return nil
	case y == d.head:
		for i, o := range []order{byName, byRecent, bySize} {
			if in(d.cols[i]) && s.order != o {
				s.order, s.moved = o, true
				s.sort()
			}
		}
		return nil
	}
	if y < d.list || y >= d.list+len(d.shown) {
		return nil
	}
	ri := slices.IndexFunc(s.rows, func(r row) bool { return s.rowID(r) == d.shown[y-d.list] })
	if ri < 0 {
		return nil
	}
	s.cursor, s.moved = ri, true
	switch r := s.rows[ri]; {
	case r.head && x >= 8 && x < 10: // ▾ ▸
		s.toggleFold(s.items[r.i].proj.Dir)
		return nil
	case r.child && x >= 11 && x < 14, !r.child && x >= 3 && x < 6: // [ ]
		s.toggle()
		return nil
	}
	// A second click on the same row soon after selects it, like space.
	id, now := s.rowID(s.rows[ri]), time.Now()
	if s.lastClick.row == id && now.Sub(s.lastClick.at) < 400*time.Millisecond {
		s.lastClick.row = "" // a third click starts over
		s.toggle()
		return nil
	}
	s.lastClick.row, s.lastClick.at = id, now
	return nil
}

// toggle selects the cursor row's folders (one, or a project's), or
// unselects them if they all are.
func (s *screen) toggle() {
	all := !slices.ContainsFunc(s.under(), func(i int) bool { return s.items[i].state == ready && !s.items[i].selected })
	for _, i := range s.under() {
		s.items[i].selected = !all && s.items[i].state == ready
	}
}

// toggleFold collapses the project at dir, or opens it if it's collapsed.
func (s *screen) toggleFold(dir string) {
	if s.folded == nil {
		s.folded = map[string]bool{}
	}
	s.folded[dir] = !s.folded[dir]
	s.refold(dir)
}

// refold rebuilds the rows after projects were collapsed or opened. The
// cursor stays on its row, or moves up to the row of dir's project if that
// just collapsed under it.
func (s *screen) refold(dir string) {
	at := s.rowID(s.rows[s.cursor])
	if dir != "" && s.folded[dir] {
		at = "project:" + dir
	}
	s.sort()
	s.cursor = max(slices.IndexFunc(s.rows, func(r row) bool { return s.rowID(r) == at }), 0)
}

// quit closes the screen once deletions finish, whatever is open. It's for
// signals, end of input and an empty scan; the q key goes through key.
func (s *screen) quit() { s.quitting, s.ask, s.helping = true, nil, false }

// finished reports whether the screen can close: quit was asked for and no
// deletion is still running.
func (s *screen) finished() bool { return s.quitting && s.deletions == 0 }

// look is what view needs from the terminal beyond its size: whether the
// background is dark, and the spinner's current frame.
type look struct {
	dark bool
	spin string
}

var (
	accent = lipgloss.Color("#7D56F4")
	badge  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFDF5")).Background(accent).Padding(0, 1)
	faint  = lipgloss.NewStyle().Faint(true)
	strong = lipgloss.NewStyle().Bold(true)
	warn   = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	good   = lipgloss.NewStyle().Foreground(lipgloss.Green)
	bad    = lipgloss.NewStyle().Foreground(lipgloss.Red)
	edge   = lipgloss.NewStyle().Foreground(accent).Faint(true) // panel and frame borders
)

// sizeLook is sizeStyle (shared with the plain list) as a Lip Gloss style.
func sizeLook(b int64) lipgloss.Style {
	st, code := lipgloss.NewStyle(), sizeStyle(b)
	switch {
	case strings.Contains(code, red):
		st = st.Foreground(lipgloss.Red)
	case strings.Contains(code, yellow):
		st = st.Foreground(lipgloss.Yellow)
	case strings.Contains(code, dim):
		st = st.Faint(true)
	}
	return st.Bold(strings.Contains(code, bold))
}

// view draws the screen for a w×h terminal, one string per line: a title,
// the list, a status line, and the keys that do something right now.
func (s *screen) view(l look, w, h int) []string {
	head := strong.Render(s.count() + " · " + human(s.total))
	if s.scanning || s.finding {
		head = l.spin + " " + faint.Render(fmt.Sprintf("Scanning… %d checked, %d found", s.checked, len(s.items)))
	}
	// Free space goes last, and only if it fits whole.
	if free := " · " + human(s.free) + " free"; s.free > 0 && ansi.StringWidth(" sweep   "+head+free) < w {
		head += faint.Render(free)
	}
	// A tall enough terminal frames the list and shows the column names; a
	// big one also gets the dashboard panels on top instead of the title.
	// The frame's left edge sits in the list's one-column margin, so clicks
	// land on the same columns either way.
	roomy := h >= 12
	dash := roomy && w >= 70 && h >= 20
	var lines []string
	switch {
	case dash:
		lines = s.panels(l, w)
	case roomy:
		lines = []string{"", clip(" "+badge.Render("sweep")+"  "+head, w-1)}
	default:
		lines = []string{clip(" "+badge.Render("sweep")+"  "+head, w-1), ""}
	}
	// Framed, the list runs edge to edge; its status goes in the bottom
	// border, so the key bar sits right under it.
	side, rim := " ", 0 // the list's left edge, and the columns the frame's right edge takes
	tabLine := -1
	if roomy {
		side, rim = edge.Render("│"), 1
		n := 0
		for _, it := range s.items {
			if s.inTab(it) {
				n++
			}
		}
		right, busy := folders(n), s.scanning
		if s.onCaches {
			right, busy = caches(n), s.finding
		}
		if busy {
			right = l.spin + " " + right
		}
		// Tabs: the open one bright, the other faint, each with its key.
		tab := func(key, name string, open bool) string {
			if open {
				return faint.Render(key+" ") + lipgloss.NewStyle().Foreground(accent).Bold(true).Render(name)
			}
			return faint.Render(key + " " + name)
		}
		tabs := tab("1", "folders", !s.onCaches) + "  " + tab("2", "caches", s.onCaches)
		tabLine = len(lines)
		// The path gives way first (cut from the left), so the count stays.
		by := "by " + orderNames[s.order]
		note := by
		if !s.onCaches && s.dir != "" {
			room := w - len("┌─ 1 folders  2 caches ─  · ") - len(by) - ansi.StringWidth(right) - len("  ─┐") - 2
			note = fit(s.dir, max(room, 1)) + " · " + by
		}
		lines = append(lines, frameTop(tabs, faint.Render(note), right, w))
	}
	// framed closes a list line with the frame's right edge.
	framed := func(line string) string {
		if !roomy {
			return clip(line, w-1)
		}
		return pad(line, w-1) + edge.Render("│")
	}
	s.page = max(h-len(lines)-3, 1) // a blank line, status, keys
	if roomy {
		s.page = max(h-len(lines)-2, 1) // the frame's bottom with the status, keys
	}
	if roomy && len(s.rows) > 0 {
		s.page = max(s.page-1, 1)
	}
	if s.cursor < s.top {
		s.top = s.cursor
	}
	if s.cursor >= s.top+s.page {
		s.top = s.cursor - s.page + 1
	}
	ageW := 0 // "3mo ago" column plus its gap, only where there's room for it
	if w >= 50 && !s.onCaches {
		ageW = 10
	}
	barW := 0 // size bar plus its gap, only if the path keeps 30 columns
	if w-21-rim-ageW-12 >= 30 {
		barW = 12
	}
	room := max(w-1-7-2-ageW-10-1-rim-barW, 1) // margin, cursor bar and checkbox, gap, age, status column, spare
	var biggest int64                          // the size bars' scale
	for _, r := range s.rows {
		biggest = max(biggest, s.rowSize(r))
	}
	// After "┌─ ": "1 folders  2 caches".
	s.drawn = layout{head: -1, buttons: -1, tabs: tabLine, tabCols: [2][2]int{{3, 12}, {14, 22}}}
	if roomy && len(s.rows) > 0 {
		s.drawn.head = len(lines)
		s.drawn.cols = [3][2]int{{8, 8 + room}, {8 + room + 2, 8 + room + 2 + ageW - 2}, {8 + room + 2 + ageW, 8 + room + 2 + ageW + 10}}
		// The column the list is sorted by is marked with an arrow.
		label := func(name string, o order, width int) string {
			if s.order == o {
				return lipgloss.NewStyle().Foreground(accent).Bold(true).Render(fmt.Sprintf("%*s", width, name+"↓"))
			}
			return faint.Render(fmt.Sprintf("%*s", width, name))
		}
		first := "Folder"
		if s.onCaches {
			first = "Cache"
		}
		names := side + "       " + label(first, byName, -room) + "  "
		if ageW > 0 {
			names += label("Touched", byRecent, 8) + "  "
		}
		lines = append(lines, framed(names+label("Size", bySize, 10)))
	}
	hl := lipgloss.NewStyle().Background(lipgloss.LightDark(l.dark)(lipgloss.Color("#E8E4FA"), lipgloss.Color("#2B2540")))
	s.drawn.list = len(lines)
	for ri := s.top; ri < min(s.top+s.page, len(s.rows)); ri++ {
		r := s.rows[ri]
		s.drawn.shown = append(s.drawn.shown, s.rowID(r))
		it := s.items[r.i]
		row := lipgloss.NewStyle()
		bar, pathStyle := " ", lipgloss.NewStyle()
		if ri == s.cursor {
			row, bar, pathStyle = hl, lipgloss.NewStyle().Foreground(accent).Render("▌"), strong
		}
		// A project's row sums up its folders.
		var size int64
		var touched time.Time
		var nready, nsel, ndeleting, nfailed int
		for _, f := range s.items[r.i : r.i+r.n] {
			if f.state != deleted {
				size += f.cand.Size
			}
			if f.cand.Touched.After(touched) {
				touched = f.cand.Touched
			}
			switch f.state {
			case ready:
				nready++
				if f.selected {
					nsel++
				}
			case deleting:
				ndeleting++
			case failed:
				nfailed++
			}
		}
		box := row.Render("   ")
		switch {
		case nsel > 0 && nsel == nready:
			box = lipgloss.NewStyle().Foreground(accent).Bold(true).Inherit(row).Render("[x]")
			pathStyle = pathStyle.Foreground(accent)
		case nsel > 0:
			box = lipgloss.NewStyle().Foreground(accent).Bold(true).Inherit(row).Render("[-]")
		case nready > 0:
			box = faint.Inherit(row).Render("[ ]")
		}
		status, style := human(size), sizeLook(size)
		gone, going := "✓ in Trash", " moving"
		if it.cache != nil {
			gone, going = "✓ cleared", " clearing"
		}
		switch {
		case ndeleting > 0:
			status, style = l.spin+going, warn
		case nready > 0:
		case nfailed > 0:
			status, style = "✗ failed", bad
		default:
			status, style = gone, good
		}
		var cells string
		switch {
		case r.head:
			kind := "  " + it.proj.Kind
			arrow := "▾ "
			if s.folded[it.proj.Dir] {
				arrow = "▸ "
			}
			name := arrow + fit(it.proj.name, max(room-2-ansi.StringWidth(kind), 1))
			kind = ansi.Truncate(kind, room-ansi.StringWidth(name), "")
			cells = strong.Inherit(row).Render(name) + faint.Inherit(row).Render(kind) +
				row.Render(strings.Repeat(" ", max(room-ansi.StringWidth(name+kind), 0))+"  ")
		case r.child:
			branch := "├─ "
			if r.last {
				branch = "└─ "
			}
			// Indented under the project's name: branch, checkbox, path.
			path := fit(it.sub, max(room-7, 1))
			cells = faint.Inherit(row).Render(branch) + box + row.Render(" ") + pathStyle.Inherit(row).Render(path) +
				row.Render(strings.Repeat(" ", max(room-7-ansi.StringWidth(path), 0))+"  ")
			box = row.Render("   ")
		default:
			path := fit(it.path, room)
			if it.cache != nil { // keep the name; the path after it can go
				path = ansi.Truncate(it.path, room, "…")
			}
			cells = pathStyle.Inherit(row).Render(path) + row.Render(strings.Repeat(" ", max(room-ansi.StringWidth(path), 0))+"  ")
		}
		if ageW > 0 {
			cells += faint.Inherit(row).Render(fmt.Sprintf("%8s", age(touched, time.Now()))) + row.Render("  ")
		}
		gap := strings.Repeat(" ", max(10-ansi.StringWidth(status), 0))
		cells += style.Inherit(row).Render(gap + status)
		if barW > 0 {
			cells += row.Render("  ") + meter(size, biggest, barW-2, sizeLook(size).Inherit(row), faint.Inherit(row))
		}
		lines = append(lines, framed(side+bar+row.Render(" ")+box+row.Render("  ")+cells+row.Render(" ")))
	}
	if len(s.rows) == 0 {
		var why string
		switch {
		case s.query != "" && s.tree && !s.onCaches:
			why = "No project's name matches. Press t to search folder paths."
		case s.query != "":
			why = "Nothing matches. Press esc to clear the search."
		case s.onCaches && s.finding:
			why = "Looking for package caches…"
		case s.onCaches:
			why = "No package caches found."
		case !s.scanning && slices.ContainsFunc(s.items, func(it item) bool { return it.cache != nil }):
			why = "No folders to clean here. Press 2 for package caches."
		case !s.scanning:
			why = "No folders to clean here."
		}
		if why != "" && len(lines) < h-2 {
			lines = append(lines, framed(side+"       "+faint.Render(why)))
		}
	}
	for len(lines) < h-2 {
		if roomy {
			lines = append(lines, framed(side))
		} else {
			lines = append(lines, "")
		}
	}

	var nsel int
	var selSize int64
	for _, it := range s.items {
		if it.selected && s.inTab(it) {
			nsel++
			selSize += it.cand.Size
		}
	}
	var status string
	switch {
	case s.quitting && s.deletions > 0:
		status = l.spin + " " + warn.Render("Finishing up…")
	case s.message != "":
		status = bad.Render(s.message)
	case dash: // the disk panel shows what's selected and moved
	case nsel > 0:
		status = warn.Render("Selected " + folders(nsel) + ", " + human(selSize))
	case s.freed > 0:
		status = good.Render("Moved "+human(s.freed)+" to the Trash") + faint.Render(" · empty it to get the space back")
	}
	// The search goes in front, but after an error, which must not be cut off.
	left := w - 6 // inside the frame's bottom line
	if status != "" {
		left -= ansi.StringWidth(status) + 3
	}
	if line := s.searchLine(left); line != "" {
		switch {
		case status == "":
			status = line
		case s.message != "":
			status += faint.Render(" · ") + line
		default:
			status = line + faint.Render(" · ") + status
		}
	}
	if roomy {
		lines = append(lines, frameBottom(status, w))
	} else {
		lines = append(lines, clip(" "+status, w-1))
	}
	lines = append(lines, " "+s.help(l, w-1))
	var box string
	switch {
	case s.ask != nil:
		box = s.dialog(l, w)
	case s.helping:
		box = keyList(l)
	default:
		return lines
	}
	bw, bh := lipgloss.Width(box), lipgloss.Height(box)
	bx, by := max((w-bw)/2, 0), max((h-bh)/2, 0)
	out := lipgloss.NewCompositor(
		lipgloss.NewLayer(strings.Join(lines, "\n")),
		lipgloss.NewLayer(box).X(bx).Y(by).Z(1),
	).Render()
	lines = strings.Split(out, "\n")
	for i := range lines {
		lines[i] = clip(lines[i], w)
	}
	// The buttons sit above the box's bottom padding and border. They're
	// found in the box itself, not the screen line, where list text beside
	// the box could also say "Delete" or "Move to Trash".
	if y := by + bh - 3; s.ask != nil && y < min(len(lines), h) {
		plain := ansi.Strip(strings.Split(box, "\n")[bh-3])
		find := func(label string) [2]int {
			i := strings.LastIndex(plain, label)
			if i < 0 {
				return [2]int{}
			}
			x := bx + ansi.StringWidth(plain[:i])
			return [2]int{x - 2, x + len(label) + 2} // with the button's padding
		}
		s.drawn.buttons, s.drawn.del, s.drawn.can = y, find(s.goButton()), find("Cancel")
	}
	return lines[:min(len(lines), max(h, 1))]
}

// searchLine shows the search, while typing or once kept with enter: the
// query, how many selected folders it hides (d still acts on those), and how
// many it lists. A long query is cut from the left to fit w columns, down to
// a few letters; past that the caller cuts the line's end.
func (s *screen) searchLine(w int) string {
	if !s.typing && s.query == "" {
		return ""
	}
	match := s.matcher()
	var n, of, hidden int
	for _, it := range s.items {
		if !s.inTab(it) {
			continue
		}
		of++
		switch {
		case match(it):
			n++
		case it.selected:
			hidden++
		}
	}
	what := "folders"
	if s.tree && !s.onCaches {
		what = "folders, by project name"
	}
	q := lipgloss.NewStyle().Foreground(accent).Bold(true)
	var rest string
	if s.typing {
		rest = q.Render("▏")
	}
	if hidden > 0 {
		rest += warn.Render(fmt.Sprintf(" · %d selected not shown", hidden))
	}
	if s.query != "" {
		rest += faint.Render(fmt.Sprintf(" · %d of %d %s", n, of, what))
	}
	return q.Render("/") + strong.Render(fit(printable(s.query), max(w-1-ansi.StringWidth(rest), 12))) + rest
}

// dialog is the confirm box drawn over the list.
func (s *screen) dialog(l look, w int) string {
	asked := map[string]bool{}
	for _, p := range s.ask {
		asked[p] = true
	}
	var size int64
	var first *item
	same := true // all in one project
	for i := range s.items {
		it := &s.items[i]
		if !asked[it.cand.Path] {
			continue
		}
		size += it.cand.Size
		if first == nil {
			first = it
		}
		same = same && it.proj != nil && first.proj != nil && it.proj.Dir == first.proj.Dir
	}
	what := folders(len(s.ask))
	switch {
	case len(s.ask) == 1:
		// The box adds about 35 columns around the path.
		what = fit(first.path, min(40, max(w-35, 8)))
		if first.cache != nil {
			what = first.cache.Name + " cache"
		}
	case same:
		what += " in " + fit(first.proj.name, min(30, max(w-47, 8)))
	}
	title, note := "Move "+what+" ("+human(size)+") to Trash?", ""
	if s.askedCaches() > 0 { // all of them: a tab never mixes folders and caches
		if len(s.ask) > 1 {
			what = caches(len(s.ask))
		}
		title = "Clear " + what + " (" + human(size) + ")?"
		note = faint.Render("Caches skip the Trash and download again when needed.")
		if len(s.ask) == 1 {
			note = faint.Render("Runs " + strings.Join(first.cache.Clean, " ") + ". Caches skip the Trash.")
		}
	}
	button := func(label string, focus bool) string {
		st := lipgloss.NewStyle().Padding(0, 2).Foreground(lipgloss.LightDark(l.dark)(lipgloss.Color("#4A4A4A"), lipgloss.Color("#B2B2B2"))).
			Background(lipgloss.LightDark(l.dark)(lipgloss.Color("#E4E4E4"), lipgloss.Color("#3A3A3A")))
		if focus {
			st = st.Bold(true).Foreground(lipgloss.Color("#FFFDF5")).Background(accent)
		}
		return st.Render(label)
	}
	parts := []string{strong.Render(title)}
	if note != "" {
		parts = append(parts, lipgloss.NewStyle().Width(min(lipgloss.Width(title), max(w-10, 20))).Align(lipgloss.Center).Render(note))
	}
	parts = append(parts, "", button(s.goButton(), s.yes)+"  "+button("Cancel", !s.yes))
	body := lipgloss.JoinVertical(lipgloss.Center, parts...)
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(accent).Padding(1, 3).Render(body)
}

// askedCaches is how many of the things the dialog asks about are caches.
func (s *screen) askedCaches() int {
	n := 0
	for _, p := range s.ask {
		if i := s.find(p); i >= 0 && s.items[i].cache != nil {
			n++
		}
	}
	return n
}

// goButton is the dialog's button that goes ahead.
func (s *screen) goButton() string {
	if s.askedCaches() > 0 {
		return clearButton
	}
	return moveButton
}

// dWord is what d does in the open tab, for the key bar.
func (s *screen) dWord() string {
	if s.onCaches {
		return "clear"
	}
	return "trash"
}

// count is how many folders, and caches if any, the list holds.
func (s *screen) count() string {
	nc := 0
	for _, it := range s.items {
		if it.cache != nil {
			nc++
		}
	}
	if nc == 0 {
		return folders(len(s.items))
	}
	return folders(len(s.items)-nc) + " · " + caches(nc)
}

// caches is "1 cache" or "n caches".
func caches(n int) string {
	if n == 1 {
		return "1 cache"
	}
	return fmt.Sprintf("%d caches", n)
}

// keyList is the box ? opens: every key and what it does.
func keyList(l look) string {
	var b strings.Builder
	for i, k := range [][2]string{
		{"↑ ↓  k j", "move"},
		{"pgup pgdn", "move a page"},
		{"g G", "go to the top or bottom"},
		{"space", "select a folder, or all of a project's"},
		{"a", "select all in this tab, or none"},
		{"enter", "select a folder, or collapse or open a project"},
		{"d ⌫", "move the selected folders, or the highlighted one, to the Trash"},
		{"", "(in caches: clear them, each with its own tool)"},
		{"1 2", "folders, or package caches"},
		{"s", "sort by size, name, or last change"},
		{"t", "group folders by project"},
		{"← → h l", "collapse or open a project"},
		{"tab ⇧tab", "next or previous project"},
		{"c", "collapse or open all projects"},
		{"o", "show the folder in Finder"},
		{"/", "search: type to filter, enter to keep, esc to clear"},
		{"", "(by project name in the project view, else by path)"},
		{"q esc", "quit (esc clears a search first)"},
	} {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(lipgloss.NewStyle().Foreground(accent).Bold(true).Width(11).Render(k[0]) + k[1])
	}
	body := strong.Render("Keys") + "\n\n" + b.String() + "\n\n" + faint.Render("Press any key to close")
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(accent).Padding(1, 3).Render(body)
}

// help is the key bar, showing only keys that do something right now.
func (s *screen) help(l look, w int) string {
	hm := help.New()
	hm.Styles = help.DefaultStyles(l.dark)
	hm.SetWidth(w - 1)
	show := func(k, desc string) key.Binding { return key.NewBinding(key.WithKeys(k), key.WithHelp(k, desc)) }
	if s.ask != nil {
		return hm.ShortHelpView([]key.Binding{show("←→", "choose"), show("enter", "confirm"), show("y", "trash"), show("n", "cancel")})
	}
	if s.typing {
		return clip(hm.ShortHelpView([]key.Binding{show("type", "to filter"), show("↑↓", "move"), show("enter", "done"), show("esc", "clear"), show("⌫", "delete a letter")}), w-1)
	}
	canSelect := len(s.rows) > 0 && slices.ContainsFunc(s.under(), func(i int) bool { return s.items[i].state == ready })
	nsel := 0
	for _, it := range s.items {
		if it.selected && s.inTab(it) {
			nsel++
		}
	}
	// Keys come from keyNames; help hides a binding that's switched off.
	bind := func(k, desc string, on bool, names ...string) key.Binding {
		var keys []string
		for kn, n := range keyNames {
			if slices.Contains(names, n) {
				keys = append(keys, kn)
			}
		}
		b := key.NewBinding(key.WithKeys(keys...), key.WithHelp(k, desc))
		b.SetEnabled(on)
		return b
	}
	// Kept to fit 80 columns; moving and the rest are in the ? list.
	return clip(hm.ShortHelpView([]key.Binding{
		bind("space", "select", canSelect, "space"),
		// The project view shows c in a's place; there's room for one.
		bind("a", "all", !s.tree && slices.ContainsFunc(s.items, func(it item) bool { return it.state == ready }), "all"),
		bind("c", "fold all", s.tree && slices.ContainsFunc(s.rows, func(r row) bool { return r.head }), "fold"),
		bind("d", s.dWord(), !s.quitting && (nsel > 0 || canSelect), "delete"),
		// The tabs above the list show 1 and 2 when there's room for them.
		bind("2", "caches", !s.onCaches && s.drawn.tabs < 0, "caches"),
		bind("1", "folders", s.onCaches && s.drawn.tabs < 0, "folders"),
		bind("t", "projects", !s.onCaches && (len(s.rows) > 0 || s.query != ""), "tree"),
		bind("/", "search", s.query == "" && slices.ContainsFunc(s.items, s.inTab), "search"),
		bind("esc", "clear", s.query != "", "esc"),
		bind("?", "help", true, "help"),
		bind("q", "quit", true, "quit"),
	}), w-1)
}

type result struct {
	path  string
	err   error
	free  int64 // the disk's free space after it, read off the UI thread
	cache bool  // path was a package cache, cleared
	freed int64 // what clearing it freed
}

// interactive scans root inside the screen, lets the user move folders to
// trash until they quit, then prints what went. It returns the exit code.
func interactive(e env, r *os.Root, t sweep.Targets, root, trash string) int {
	s := &screen{scanning: true}
	before := loadView(e.statePath, s)
	defer func() {
		if v := viewOf(s); v != before {
			saveView(e.statePath, v)
		}
	}()
	if err := runScreen(e, s, r, t, root, trash); err != nil {
		fmt.Fprintln(e.stderr, "sweep:", err)
		return 1
	}

	var n, nc, nfailed, ncfailed int // folders moved, caches cleared, and those that failed
	for _, it := range s.items {
		switch {
		case it.state == deleted && it.cache != nil:
			nc++
		case it.state == deleted:
			n++
		case it.state == failed && it.cache != nil:
			ncfailed++
		case it.state == failed:
			nfailed++
		}
	}
	if s.skipped > 0 {
		fmt.Fprintln(e.stdout, skipped(s.skipped))
	}
	switch {
	case len(s.items) == 0 && !s.scanning:
		fmt.Fprintln(e.stdout, "Nothing to clean.")
	case n == 0 && nc == 0 && nfailed == 0 && ncfailed == 0:
		fmt.Fprintln(e.stdout, "Nothing moved.")
	default:
		if n > 0 || nfailed > 0 {
			fmt.Fprintln(e.stdout, e.paint(green, summary(n, n, s.freed)))
		}
		if nc > 0 || s.cleared > 0 {
			fmt.Fprintln(e.stdout, e.paint(green, fmt.Sprintf("Cleared %s, %s.", caches(nc), human(s.cleared))))
		}
		if n > 0 {
			fmt.Fprintln(e.stdout, emptyHint)
		}
	}
	if ncfailed > 0 {
		fmt.Fprintf(e.stderr, "sweep: couldn't clear %s.\n", caches(ncfailed))
	}
	if nfailed > 0 {
		fmt.Fprintf(e.stderr, "sweep: couldn't move %s to the Trash.\n", folders(nfailed))
	}
	if nfailed > 0 || ncfailed > 0 {
		return 1
	}
	return 0
}

// found is a folder the scan found, ready to list.
type found struct {
	cand sweep.Candidate
	path string
	proj *project
}

// foundQueue holds the folders the scan found until the screen takes them.
// The scan finds folders faster than the screen could sort its list for
// each one, so the screen takes whatever has piled up in one go, and at
// most one of the scan's workers waits for the screen at a time.
type foundQueue struct {
	mu    sync.Mutex
	items []found
	sent  bool // a foundMsg is on its way: the screen will take what's here
}

// push queues f. It reports whether the screen must be told (with a
// foundMsg): only when it isn't already about to take the queue.
func (q *foundQueue) push(f found) (tell bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, f)
	tell, q.sent = !q.sent, true
	return tell
}

// take empties the queue; the next push tells the screen again.
func (q *foundQueue) take() []found {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	fs := q.items
	q.items, q.sent = nil, false
	return fs
}

// Messages the scan, deletions and signals send to the screen.
type (
	foundMsg      struct{} // folders are waiting in the model's foundQueue
	cacheMsg      struct{ c sweep.Cache }
	cachesDoneMsg struct{}
	scanDoneMsg   struct {
		cands []sweep.Candidate
		kept  int
	}
	signalMsg struct{}
)

// model runs the screen inside Bubble Tea, which owns the terminal: raw
// input, the alternate screen, resizes, and restoring it all on exit.
type model struct {
	s        *screen
	e        env
	w, h     int
	progress *sweep.Progress
	found    *foundQueue
	// remove moves folders to the Trash, calling each with how each went,
	// as soon as it's known (from other goroutines).
	remove   func(cs []sweep.Candidate, each func(result))
	clean    func(sweep.Cache) result // a package cache, cleared by its tool
	send     func(tea.Msg)            // delivers a message from a running command: the program's Send
	spin     spinner.Model
	spinning bool // a spinner tick is pending
	dark     bool // the terminal's background, once it has said
	answered bool // the background query was answered or timed out
}

// bgTimeout stops waiting for a terminal that never answers the query.
type bgTimeout struct{}

// keyNames maps Bubble Tea's key names to the screen's.
var keyNames = map[string]string{
	"up": "up", "k": "up", "down": "down", "j": "down",
	"pgup": "pgup", "pgdown": "pgdn", "home": "home", "g": "home", "end": "end", "G": "end",
	"space": "space", "enter": "enter", "a": "all", "d": "delete", "backspace": "delete", "delete": "delete",
	"q": "quit", "esc": "esc", "ctrl+c": "interrupt", "ctrl+d": "interrupt",
	"left": "left", "h": "left", "right": "right", "l": "right", "tab": "next", "shift+tab": "prev", "c": "fold", "s": "sort",
	"y": "yes", "n": "no", "t": "tree", "o": "open", "?": "help", "1": "folders", "2": "caches",
	"/": "search",
}

// Init asks for the background color. Quitting waits for the answer (up to
// a second, for a slow SSH link; only if it hasn't come yet), so it can't
// arrive after the terminal is restored and land in the shell.
func (m *model) Init() tea.Cmd {
	wait := cmp.Or(m.e.replyWait, time.Second)
	return tea.Batch(tea.RequestBackgroundColor, tea.Tick(wait, func(time.Time) tea.Msg { return bgTimeout{} }))
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if m.s.typing {
			m.s.input(msg.String(), msg.Text) // keys type into the search
			break
		}
		k, ok := keyNames[msg.String()]
		if !ok {
			m.s.helping = false // the key list closes on any key, as it says
			break               // other keys do nothing, not even unpin the cursor
		}
		cmds = append(cmds, m.start(m.s.key(k))...)
		if p := m.s.reveal; p != "" {
			m.s.reveal = ""
			cmds = append(cmds, func() tea.Msg { exec.Command("open", "-R", p).Run(); return nil })
		}
	case tea.PasteMsg:
		if m.s.typing { // pasted anywhere else, text does nothing
			m.s.input("", msg.Content)
		}
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			cmds = append(cmds, m.start(m.s.click(msg.X, msg.Y))...)
		}
	case tea.MouseWheelMsg:
		if m.s.ask == nil && !m.s.helping {
			switch msg.Button {
			case tea.MouseWheelUp:
				m.s.key("up")
			case tea.MouseWheelDown:
				m.s.key("down")
			}
		}
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case foundMsg:
		m.s.addAll(m.found.take())
	case scanDoneMsg:
		m.s.addAll(m.found.take()) // all found before the scan ended; none must miss its final size
		m.s.finish(msg.cands, msg.kept)

		if m.e.afterScan != nil {
			m.e.afterScan()
		}
	case result:
		if msg.cache {
			m.s.cleaned(msg.path, msg.freed, msg.err)
		} else {
			m.s.done(msg.path, msg.err)
		}
		m.s.free = msg.free
	case cacheMsg:
		m.s.addCache(msg.c)
	case cachesDoneMsg:
		m.s.finding = false
	case signalMsg:
		m.s.quit()
	case tea.BackgroundColorMsg:
		m.dark, m.answered = msg.IsDark(), true
	case bgTimeout:
		m.answered = true
	case spinner.TickMsg:
		// The spinner runs while something is going on; each tick also
		// redraws the scan's folder count.
		m.spinning = false
		if m.s.scanning || m.s.finding || m.s.deletions > 0 {
			var cmd tea.Cmd
			m.spin, cmd = m.spin.Update(msg)
			cmds, m.spinning = append(cmds, cmd), true
		}
	}
	if !m.spinning && (m.s.scanning || m.s.finding || m.s.deletions > 0) {
		cmds, m.spinning = append(cmds, m.spin.Tick), true
	}
	if !m.s.scanning && !m.s.finding && len(m.s.items) == 0 && !m.s.quitting {
		m.s.quit() // nothing to clean: close and say so
	}
	m.s.checked = m.progress.Dirs()
	if m.s.quitting {
		m.progress.Stop() // nobody is waiting for the rest of the scan
	}
	if m.s.finished() && m.answered {
		return m, tea.Quit
	}
	return m, tea.Batch(cmds...)
}

// start starts deleting del: each package cache is cleared by its tool,
// and the folders go to the Trash together, so the re-check before the
// move asks git once per repository for all of them. Never the other way
// round.
func (m *model) start(del []sweep.Candidate) (cmds []tea.Cmd) {
	if len(del) == 0 {
		return nil
	}
	caches := map[string]sweep.Cache{}
	for _, it := range m.s.items {
		if it.cache != nil {
			caches[it.cand.Path] = *it.cache
		}
	}
	var folders []sweep.Candidate
	for _, c := range del {
		if cc, ok := caches[c.Path]; ok {
			cmds = append(cmds, func() tea.Msg { return m.clean(cc) })
		} else {
			folders = append(folders, c)
		}
	}
	if len(folders) > 0 {
		cmds = append(cmds, func() tea.Msg {
			m.remove(folders, func(r result) { m.send(r) })
			return nil
		})
	}
	return cmds
}

func (m *model) View() tea.View {
	v := tea.NewView(strings.Join(m.s.view(look{m.dark, m.spin.View()}, m.w, m.h), "\n"))
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

// runScreen scans in the background and runs the screen until the user
// quits and the deletions they started have finished.
func runScreen(e env, s *screen, r *os.Root, t sweep.Targets, root, trash string) error {
	if e.flushInput != nil {
		e.flushInput() // keys typed before the screen opened must not delete anything
	}
	w, h := e.size()
	sem := make(chan struct{}, max(e.workers, 1)) // deletions at once
	s.free, s.disk, s.dir = diskFree(root), diskSize(root), printable(root)
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, root); err == nil && filepath.IsLocal(rel) {
			s.dir = "~/" + printable(rel)
		}
	}
	var batches sync.Mutex // one batch of folders at a time, each up to e.workers at once
	m := &model{s: s, e: e, w: w, h: h, dark: true, progress: &sweep.Progress{}, found: &foundQueue{}, spin: spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(lipgloss.NewStyle().Foreground(accent))), remove: func(cs []sweep.Candidate, each func(result)) {
		sem <- struct{}{}
		defer func() { <-sem }()
		batches.Lock()
		defer batches.Unlock()
		sweep.RemoveEach(r, t, cs, e.workers, trash, func(i int, err error) {
			if errors.Is(err, sweep.ErrChanged) {
				rel, _ := filepath.Rel(root, cs[i].Path)
				err = fmt.Errorf("kept %s: %w", printable(rel), err)
			}
			each(result{path: cs[i].Path, err: err, free: diskFree(root)})
		})
	}, clean: func(c sweep.Cache) result {
		sem <- struct{}{}
		defer func() { <-sem }()
		freed, err := e.clean(c)
		return result{path: c.Dir, err: err, free: diskFree(root), cache: true, freed: freed}
	}}
	s.finding = e.caches != nil
	// Bubble Tea's own handler quits at once on SIGTERM; sweep's quit waits
	// for running deletions. (Ctrl-C arrives as a key: input is raw.)
	// Bubble Tea stops reading quietly at end of input (a hung-up terminal
	// whose SIGHUP never came); make it a quit, which waits for deletions.
	var p *tea.Program
	m.send = func(msg tea.Msg) { p.Send(msg) }
	quit := func() { p.Send(signalMsg{}) }
	var in io.Reader = quitOnEOF{e.stdin, quit}
	if f, ok := e.stdin.(*os.File); ok {
		in = quitOnEOFFile{f, quit} // still a file, so Bubble Tea sets raw mode
	}
	p = tea.NewProgram(m, tea.WithInput(in), tea.WithOutput(e.stdout), tea.WithWindowSize(w, h), tea.WithoutSignalHandler())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP)
	defer func() {
		signal.Stop(sigs)
		close(sigs) // ends the goroutine below; nothing sends after Stop
	}()
	go func() {
		for range sigs {
			p.Send(signalMsg{})
		}
	}()

	// The scan runs in the background; each folder shows up when measured.
	// Send returns at once after the screen has closed.
	var finder sweep.Finder // one per scan, so each folder's files are read once
	m.progress.OnFound = func(c sweep.Candidate) {
		rel, _ := filepath.Rel(root, c.Path)
		if m.found.push(found{c, printable(rel), projectOf(&finder, root, c.Path)}) {
			p.Send(foundMsg{})
		}
	}
	go func() {
		cands, kept := sweep.Scan(root, t, e.workers, m.progress)
		p.Send(scanDoneMsg{cands, len(kept)})
	}()
	if e.caches != nil {
		go func() {
			e.caches(m.progress, func(c sweep.Cache) { p.Send(cacheMsg{c}) })
			p.Send(cachesDoneMsg{})
		}()
	}
	_, err := p.Run()
	if e.flushInput != nil {
		e.flushInput() // a terminal reply that came in late, so it's not typed at the prompt
	}
	// Run can end with an error while deletions run; let them finish. Taking
	// every slot also stops queued ones from starting.
	for range cap(sem) {
		sem <- struct{}{}
	}
	return err
}

// projectOf is the project the folder at path belongs to, or nil.
func projectOf(f *sweep.Finder, root, path string) *project {
	pr, ok := f.Find(root, filepath.Dir(path))
	if !ok {
		return nil
	}
	name, _ := filepath.Rel(root, pr.Dir)
	if name == "." {
		name = filepath.Base(root)
	}
	return &project{pr, printable(name)}
}

// diskFree is the space left for files on dir's disk, or 0 if it can't
// tell; a full disk is 1 byte, which shows as 0.0 KB. On APFS, space held by local Time Machine snapshots comes back later.
func diskFree(dir string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return max(int64(st.Bavail)*int64(st.Bsize), 1)
}

// diskSize is the size of dir's disk, or 0 if it can't tell.
func diskSize(dir string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return int64(st.Blocks) * int64(st.Bsize)
}

// quitOnEOF calls quit when reading fails, EOF included. It waits first:
// Bubble Tea reads ahead and may still be passing on keys from the last read
// (holding a lone esc for its 50ms timeout), and those come before the quit.
type quitOnEOF struct {
	io.Reader
	quit func()
}

func (q quitOnEOF) Read(b []byte) (int, error) {
	n, err := q.Reader.Read(b)
	if err != nil {
		time.AfterFunc(200*time.Millisecond, q.quit) // ponytail: a delay, not a handshake; Bubble Tea has no hook for "input done"
	}
	return n, err
}

type quitOnEOFFile struct {
	*os.File
	quit func()
}

func (q quitOnEOFFile) Read(b []byte) (int, error) {
	return quitOnEOF{q.File, q.quit}.Read(b)
}

// age says how long ago t was, short enough for an 8-wide column.
func age(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	switch d := now.Sub(t); {
	case d < 24*time.Hour:
		return "today"
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", d/(24*time.Hour))
	case d < 365*24*time.Hour:
		return fmt.Sprintf("%dmo ago", d/(30*24*time.Hour))
	default:
		return fmt.Sprintf("%dy ago", d/(365*24*time.Hour))
	}
}

// clip cuts s to n columns.
func clip(s string, n int) string { return ansi.Truncate(s, max(n, 0), "") }

// fit cuts s from the left to n columns, keeping its end ("…/app/node_modules").
func fit(s string, n int) string {
	if w := ansi.StringWidth(s); w > n {
		return "…" + ansi.TruncateLeft(s, w-n+1, "")
	}
	return s
}

// rowSize is what a row's folders take up, not counting ones already moved.
func (s *screen) rowSize(r row) int64 {
	var n int64
	for _, it := range s.items[r.i : r.i+r.n] {
		if it.state != deleted {
			n += it.cand.Size
		}
	}
	return n
}

// panels draws the dashboard's top row, w columns wide: the disk gauge and
// totals on the left, the space by kind of folder on the right.
func (s *screen) panels(l look, w int) []string {
	const height = 6 // lines inside each panel: gauge, gap, free, can free, selected, in Trash
	var avail, sel int64
	var nsel int
	byKind := map[string]int64{}
	for _, it := range s.items {
		if it.state == deleted {
			continue
		}
		avail += it.cand.Size
		kind := kindOf(it.cand.Path)
		if it.cache != nil {
			kind = "pkg caches"
		}
		byKind[kind] += it.cand.Size
		if it.selected && s.inTab(it) { // what d acts on
			nsel++
			sel += it.cand.Size
		}
	}
	lw := w * 45 / 100
	rw := w - lw
	stat := func(name, val string) string { return faint.Render(fmt.Sprintf("%-10s", name)) + val }

	var disk []string
	if s.disk > 0 && s.free > 0 {
		used := max(s.disk-s.free, 0)
		label := " " + human(used) + " / " + human(s.disk)
		disk = append(disk, meter(used, s.disk, lw-4-ansi.StringWidth(label), lipgloss.NewStyle().Foreground(accent), faint)+faint.Render(label), "")
	}
	if s.free > 0 {
		disk = append(disk, stat("free", human(s.free)))
	}
	found := strong.Render(human(avail))
	if s.scanning || s.finding {
		found += " " + l.spin + faint.Render(fmt.Sprintf(" %d checked", s.checked))
	}
	disk = append(disk, stat("can free", found))
	if nsel > 0 {
		disk = append(disk, stat("selected", warn.Render(human(sel))+faint.Render(" · "+folders(nsel))))
	}
	if s.freed > 0 {
		disk = append(disk, stat("in Trash", good.Render(human(s.freed))))
	}
	if s.cleared > 0 {
		disk = append(disk, stat("cleared", good.Render(human(s.cleared))))
	}
	if len(disk) > height && disk[1] == "" {
		disk = slices.Delete(disk, 1, 2) // the gap under the gauge gives way
	}

	kinds := make([]string, 0, len(byKind))
	for k := range byKind {
		kinds = append(kinds, k)
	}
	slices.SortFunc(kinds, func(a, b string) int { return cmp.Or(cmp.Compare(byKind[b], byKind[a]), cmp.Compare(a, b)) })
	var kindLines []string
	for _, k := range kinds[:min(len(kinds), height)] {
		kindLines = append(kindLines, fmt.Sprintf("%-13s", k)+
			meter(byKind[k], byKind[kinds[0]], rw-4-13-9, sizeLook(byKind[k]), faint)+
			sizeLook(byKind[k]).Render(fmt.Sprintf("%9s", human(byKind[k]))))
	}
	if len(kinds) == 0 {
		kindLines = []string{faint.Render("nothing found yet")}
	}

	left, right := panel("disk", disk, lw, height), panel("by kind", kindLines, rw, height)
	for i := range left {
		left[i] += right[i]
	}
	return left
}

// kindOf groups a folder by what it holds, as the README lists them. Names
// added in targets.conf are "other".
func kindOf(path string) string {
	base := filepath.Base(path)
	switch base {
	case "node_modules":
		return "dependencies"
	case ".pytest_cache", ".mypy_cache", ".ruff_cache":
		return "python"
	case "dist", "build", "out", "target":
		return "build output"
	case ".next", ".svelte-kit", ".turbo", ".nuxt", ".output", ".astro", ".vite", ".parcel-cache",
		".angular", ".docusaurus", ".nx", ".vinxi", "storybook-static":
		return "framework"
	}
	if base == "output" && filepath.Base(filepath.Dir(path)) == ".vercel" {
		return "framework"
	}
	return "other"
}

// panel is a bordered box w columns wide with height lines of body.
func panel(title string, body []string, w, height int) []string {
	out := []string{frameTop(lipgloss.NewStyle().Foreground(accent).Bold(true).Render(title), "", "", w)}
	for i := range height {
		var line string
		if i < len(body) {
			line = body[i]
		}
		out = append(out, edge.Render("│")+" "+pad(line, w-4)+" "+edge.Render("│"))
	}
	return append(out, edge.Render("└"+strings.Repeat("─", max(w-2, 0))+"┘"))
}

// frameTop is a box's top border, w columns wide, with its title (and a
// faint note after it) on the left and right on the right, like btop.
func frameTop(title, note, right string, w int) string {
	left := edge.Render("┌─ ") + title + " "
	if note != "" {
		left += edge.Render("─ ") + note + " "
	}
	end := edge.Render("┐")
	if right != "" {
		end = " " + right + edge.Render(" ─┐")
	}
	fill := w - ansi.StringWidth(left) - ansi.StringWidth(end)
	if fill < 1 { // too narrow for everything: drop the right side, then cut the title
		end, fill = edge.Render("┐"), w-ansi.StringWidth(left)-1
		left = clip(left, w-1-max(fill, 0))
	}
	return left + edge.Render(strings.Repeat("─", max(fill, 0))) + end
}

// frameBottom is a box's bottom border, w columns wide, with status (if
// any) set in it on the left.
func frameBottom(status string, w int) string {
	left := edge.Render("└")
	if status != "" {
		left = clip(left+edge.Render("─ ")+status+" ", w-2)
	}
	return left + edge.Render(strings.Repeat("─", max(w-1-ansi.StringWidth(left), 0))+"┘")
}

// meter is a bar n columns wide, filled in proportion to part of whole,
// drawn in braille like btop's graphs: solid ⣶ in front, a dotted ⣀ track
// behind. Each cell is two dot columns, so the end can stop mid-cell (⣆).
// The bar skips the cell's top row of dots: a gap between bars on next lines.
func meter(part, whole int64, n int, on, off lipgloss.Style) string {
	if n <= 0 {
		return ""
	}
	half := 0 // filled dot columns, two per cell
	if whole > 0 && part > 0 {
		half = min(max(int(float64(part)/float64(whole)*float64(2*n)+0.5), 1), 2*n)
	}
	bar := strings.Repeat("⣶", half/2)
	if half%2 == 1 {
		bar += "⣆" // left column solid, the track's dot on the right
	}
	return on.Render(bar) + off.Render(strings.Repeat("⣀", n-(half+1)/2))
}

// pad cuts or fills s to exactly n columns.
func pad(s string, n int) string {
	s = clip(s, n)
	return s + strings.Repeat(" ", max(n-ansi.StringWidth(s), 0))
}
