package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gookit/color"
	"github.com/katbyte/emby-bif-builder/lib/emby"
	"github.com/katbyte/emby-bif-builder/lib/inventory"
	"github.com/katbyte/emby-bif-builder/lib/plan"
	"github.com/katbyte/emby-bif-builder/lib/verify"
)

// libraryCounts is one library's line of the table.
type libraryCounts struct {
	films, shows, episodes, extras int
	with, without                  int
	jellyfin, copyable, upgradable int
	gone                           int
	// jellyfinFound is the videos Jellyfin has thumbnails of that are found, to set against those with a BIF, and jellyfinNarrow those of them
	// whose thumbnails are narrower than --size and the video both, so could be made again wider. narrow is the same of the videos' BIFs.
	jellyfinFound, jellyfinNarrow int
	narrow                        int
}

// libraryLine is a library's name and its line of the table.
type libraryLine struct {
	name string
	libraryCounts
}

// tallies is what the counts a scan ends with are made from, which serve's page shows too.
type tallies struct {
	// libraries is each library with videos in it, in Emby's order, and total all of them together.
	libraries []libraryLine
	total     libraryCounts

	widths, names, makers map[string]int
	bifs, unknown         int
	wronglyNamed          int
	wrong                 map[verify.Kind]int
	singleShort           int
	single, several       int
	jfWidths              map[int]int
	jfVideos, remakes     int
	// sets is how many of Jellyfin's sets of thumbnails were checked, bad those found incomplete, and held how many videos kept their BIF or had
	// none made as theirs were, when serve checked them.
	sets, held int
	bad        []badSet
	// read is when the folders counted were read, for serve to put back the BIFs cut since.
	read time.Time
}

// countUp counts the videos and their BIFs, library by library, and Jellyfin's thumbnails of them. lengths is how long Emby has each video as, by
// ID, which says whether a BIF is short or long; without it a BIF is only checked for whether it can be read. widths is how wide Emby has each
// video as, which says whether Jellyfin's thumbnails of it could be wider; without it they are not counted.
func countUp(f *FlagData, s *sources, inv *inventory.Inventory, lengths map[int64]time.Duration, widths map[int64]int) *tallies {
	byLib := map[string]*libraryCounts{}
	for _, l := range inv.Libraries {
		byLib[l.Name] = &libraryCounts{}
	}
	for _, sh := range inv.Shows {
		byLib[sh.Library].shows++
	}

	c := &tallies{widths: map[string]int{}, names: map[string]int{}, makers: map[string]int{}, wrong: map[verify.Kind]int{}, jfWidths: map[int]int{}}
	for _, v := range inv.Videos {
		lib := byLib[v.Library]
		switch v.Kind {
		case emby.Film:
			lib.films++
		case emby.Episode:
			lib.episodes++
		default:
			lib.extras++
		}
		if !f.inScope(v) {
			continue
		}

		switch {
		case v.Err != nil || !v.Found:
			lib.gone++
		case len(v.BIFs) > 0:
			lib.with++
		default:
			lib.without++
		}

		// as wide as they can be is --size, or the video when that is narrower, a pixel less for an odd width
		want := f.Size
		if w := widths[v.ID]; w > 0 && w < want {
			want = w
		}
		widest := 0
		for _, b := range v.BIFs {
			widest = max(widest, b.Info.Width)
		}
		if widths != nil && v.Err == nil && v.Found && widest > 0 && widest < want-1 {
			lib.narrow++
		}

		c.bifs += len(v.BIFs)
		if len(v.BIFs) > 1 {
			c.several++
		}
		if len(v.BIFs) > 0 && lengths[v.ID] <= 0 {
			c.unknown += len(v.BIFs)
		}
		for _, b := range v.BIFs {
			c.names[nameOf(b)]++
			p, isWrong := verify.Check(b, lengths[v.ID])
			if isWrong {
				c.wrong[p.Kind]++
			}
			if b.Err != nil {
				continue
			}

			c.widths[strconv.Itoa(b.Info.Width)]++
			c.makers[plan.Maker(b.Info.Note)]++
			if misnamed(b) {
				c.wronglyNamed++
			}
			if b.Info.Frames == 1 {
				c.single++
				if p.Kind == verify.Short {
					c.singleShort++
				}
			}
		}

		if v.Jellyfin == nil {
			continue
		}
		jf, _ := v.Jellyfin.Widest()
		c.jfVideos++
		c.jfWidths[jf.Width]++
		lib.jellyfin++
		if v.Err == nil && v.Found {
			lib.jellyfinFound++
			if widths != nil && jf.Width < want-1 {
				lib.jellyfinNarrow++
			}
		}

		// what copy would do, with leave to upgrade, so both counts come from the one rule
		switch plan.Copy(v, plan.CopyOptions{Upgrade: true, Changed: s.changed}).Action {
		case plan.Make:
			lib.copyable++
		case plan.Upgrade:
			lib.upgradable++
		case plan.Remake:
			c.remakes++
		case plan.Leave:
		}
	}

	for _, l := range inv.Libraries {
		// a library of music or photos has none of what is counted
		lib := byLib[l.Name]
		if lib == nil || lib.films+lib.shows+lib.episodes+lib.extras == 0 {
			continue
		}
		c.libraries = append(c.libraries, libraryLine{name: l.Name, libraryCounts: *lib})
		t := &c.total
		t.films, t.shows, t.episodes, t.extras = t.films+lib.films, t.shows+lib.shows, t.episodes+lib.episodes, t.extras+lib.extras
		t.with, t.without, t.gone = t.with+lib.with, t.without+lib.without, t.gone+lib.gone
		t.jellyfin, t.copyable, t.upgradable = t.jellyfin+lib.jellyfin, t.copyable+lib.copyable, t.upgradable+lib.upgradable
		t.jellyfinFound, t.jellyfinNarrow, t.narrow = t.jellyfinFound+lib.jellyfinFound, t.jellyfinNarrow+lib.jellyfinNarrow, t.narrow+lib.narrow
	}

	return c
}

// writeStats writes the counts a scan ends with: the table of each library, then the BIFs, then Jellyfin's thumbnails.
func writeStats(w io.Writer, f *FlagData, s *sources, inv *inventory.Inventory, found findings) {
	c := countUp(f, s, inv, found.lengths, nil)

	head := []string{"library", "films", "shows", "episodes", "extras", "with a BIF", "without", "not found", "Jellyfin has", "to copy", "to upgrade"}
	for i, h := range head {
		head[i] = paint(mark, h)
	}
	rows := make([][]string, 0, len(c.libraries)+2)
	rows = append(rows, head)
	for _, l := range c.libraries {
		rows = append(rows, row(l.name, &l.libraryCounts))
	}
	rows = append(rows, row(paint(mark, "total"), &c.total))
	for _, line := range table(rows) {
		color.Fprintln(w, line)
	}

	scope := "films and episodes"
	if f.Extras {
		scope = "films, episodes and extras"
	}
	color.Fprintln(w, paint(quiet, "\nThe BIF and Jellyfin columns count "+scope+". To copy is what copy would make a BIF for; to upgrade, what copy --upgrade would replace."))
	if c.remakes > 0 {
		color.Fprintf(w, "Jellyfin has also made its thumbnails again for %s that ebb cut BIFs of, which copy cuts again.\n", counted(c.remakes, "video", "videos", todo))
	}

	// a width is good once it is as wide as ebb makes them, and one to upgrade when it is narrower
	byWidth := func(w string) string {
		if n, err := strconv.Atoi(w); err == nil && n >= f.Size {
			return good
		}

		return todo
	}
	color.Fprintf(w, "\n%s %s\n", paint(mark, "BIFs beside the "+scope+":"), number(c.bifs))
	color.Fprintf(w, "  by width:  %s\n", tallyOf(c.widths, 6, "widths", byWidth))
	color.Fprintf(w, "  by name:   %s\n", tallyOf(c.names, 6, "names", nil))
	color.Fprintf(w, "  misnamed:  %s whose name does not say the width and seconds apart inside; %s\n", amount(c.wronglyNamed, todo), paint(quiet, "ebb rename renames them"))
	color.Fprintf(w, "  made by:   %s\n", tallyOf(c.makers, 0, "", nil))
	said := []string{fmt.Sprintf("%s broken, %s short, %s long", amount(c.wrong[verify.Broken], bad), amount(c.wrong[verify.Short], bad), amount(c.wrong[verify.Long], bad))}
	for _, fix := range []string{"copy --upgrade", "build --upgrade"} {
		if found.fixes[fix] > 0 {
			said = append(said, fix+" replaces "+amount(found.fixes[fix], good))
		}
	}
	color.Fprintf(w, "  wrong:     %s\n", strings.Join(said, "; "))
	color.Fprintf(w, "             %s hold a single picture, %s of them short for their video\n", amount(c.single, ""), amount(c.singleShort, bad))
	if c.unknown > 0 {
		color.Fprintf(w, "             %s\n", paint(quiet, "Emby has no length for the videos of "+plural(c.unknown, "BIF", "BIFs")+", so those were only checked for whether they can be read"))
	}
	if n := c.wrong[verify.Unopened]; n > 0 {
		color.Fprintf(w, "  unopened:  %s, as a Mac cannot open a name on a share whose accents are kept as separate characters; %s\n", amount(n, todo), paint(quiet, "run ebb where the files are to read them"))
	}
	color.Fprintf(w, "  several:   %s with more than one\n", counted(c.several, "video", "videos", todo))

	var strayBytes int64
	for _, st := range inv.Strays {
		strayBytes += st.Bytes
	}
	color.Fprintf(w, "  strays:    %s, %s, beside no video of their name or half written; %s\n", amount(len(inv.Strays), todo), size(strayBytes), paint(quiet, "ebb clean removes them"))

	if s.jellyfin == nil {
		color.Fprintf(w, "\n%s\n", paint(todo, fmt.Sprintf("Jellyfin is left out: --jf-db-path (%s) is not set.", envNames["jf-db-path"])))

		return
	}

	jw := map[string]int{}
	for width, n := range c.jfWidths {
		jw[strconv.Itoa(width)] = n
	}
	color.Fprintf(w, "\n%s %s %s\n", paint(mark, "Jellyfin has thumbnails of"), number(c.jfVideos), paint(mark, "of these videos"))
	color.Fprintf(w, "  by width:  %s\n", tallyOf(jw, 6, "widths", byWidth))
	color.Fprintf(w, "  and of %s videos in these libraries' folders that Emby does not have\n", amount(len(inv.JellyfinOnly), todo))
}

// row is one library's line of the table, each count in the colour of what it means.
func row(name string, c *libraryCounts) []string {
	return []string{name, amount(c.films, ""), amount(c.shows, ""), amount(c.episodes, ""), amount(c.extras, ""), amount(c.with, good), amount(c.without, todo), amount(c.gone, bad), amount(c.jellyfin, ""), amount(c.copyable, todo), amount(c.upgradable, todo)}
}

// nameOf is how a BIF is named, as the counts group them: -320-10, or bare.
func nameOf(b inventory.BIF) string {
	if b.Style == inventory.Bare {
		return "bare"
	}

	return "-" + b.Named
}

// tallyOf is counts as "320: 21,903, 640: 3", the most first. When most is above 0 only that many are named, and the rest are counted together as
// so many other of what: "26 other widths: 201". colourOf, when given, is the colour each is named in.
func tallyOf(counts map[string]int, most int, what string, colourOf func(string) string) string {
	if len(counts) == 0 {
		return "none"
	}

	keys := slices.Collect(maps.Keys(counts))
	slices.SortFunc(keys, func(a, b string) int {
		if counts[a] != counts[b] {
			return counts[b] - counts[a]
		}

		return strings.Compare(a, b)
	})

	parts := make([]string, 0, len(keys))
	rest := 0
	for i, k := range keys {
		if most > 0 && i >= most {
			rest += counts[k]

			continue
		}
		key := k
		if colourOf != nil {
			key = paint(colourOf(k), k)
		}
		parts = append(parts, key+": "+number(counts[k]))
	}
	if left := len(keys) - len(parts); left > 0 {
		parts = append(parts, fmt.Sprintf("%d other %s: %s", left, what, number(rest)))
	}

	return strings.Join(parts, ", ")
}
