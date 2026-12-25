package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/bif"
	"github.com/katbyte/emby-bif-builder/lib/emby"
	"github.com/katbyte/emby-bif-builder/lib/inventory"
	"github.com/katbyte/emby-bif-builder/lib/jellyfin"
	"github.com/katbyte/emby-bif-builder/lib/place"
	"github.com/katbyte/emby-bif-builder/lib/plan"
	"github.com/katbyte/emby-bif-builder/lib/trickplay"
	"github.com/katbyte/emby-bif-builder/lib/verify"
	"github.com/spf13/cobra"
)

// jpegQuality is how well each thumbnail is kept when it is cut from its sheet: as well as Jellyfin keeps its sheets.
const jpegQuality = 90

func copyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "copy",
		Aliases: []string{"copy-from-jf"},
		Short:   "Make BIFs from Jellyfin's thumbnails, with no video decoded",
		Long: `Makes a BIF beside each video Jellyfin has made thumbnails of and that has none, cut from
Jellyfin's sheets of them: no video is read or decoded. The pictures are as wide as
Jellyfin's, 640 for most videos, and as far apart, every 10 seconds.

A video that already has a BIF is left as it is, unless --upgrade is given: then a BIF
narrower than Jellyfin's thumbnails, one that cannot be read, or one holding less than half
as many pictures, is replaced, and the BIFs it replaces are removed. A BIF ebb cut before is
cut again when Jellyfin has made its thumbnails again since.

Each BIF is written beside its video under a hidden name and renamed into place once whole,
so Emby never reads half of one. Every BIF written, replaced or removed is added to the record
(--record). --dry-run says what would be done and does nothing; --limit stops after so many.`,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true

			upgrade, _ := cmd.Flags().GetBool("upgrade")
			dry, _ := cmd.Flags().GetBool("dry-run")
			limit, _ := cmd.Flags().GetInt("limit")

			return runCopy(cmd, GetFlags(), copyRun{upgrade: upgrade, dry: dry, limit: limit})
		},
	}

	runFlags(cmd, "replace BIFs narrower than Jellyfin's thumbnails, or that cannot be read or hold too few pictures, and remove the ones replaced")

	return cmd
}

// runFlags adds the flags a command that writes BIFs has: --upgrade, saying what it replaces, --dry-run and --limit.
func runFlags(cmd *cobra.Command, upgrade string) {
	cmd.Flags().Bool("upgrade", false, upgrade)
	cmd.Flags().BoolP("dry-run", "n", false, "say what would be done, and do nothing")
	cmd.Flags().Int("limit", 0, "do at most this many videos: every one when 0")
}

// runCopy makes BIFs from Jellyfin's thumbnails.
func runCopy(cmd *cobra.Command, f *FlagData, r copyRun) error {
	ctx, stop := signals(cmd)
	defer stop()

	t, _, err := copyBIFs(ctx, f, cmd.ErrOrStderr(), r)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stopped: %w", err)
	}

	return t.err()
}

// copyRun is how copy is to run: whether to upgrade, a dry run, at most how many, whether to count what there is once done, as scan does, and
// whether to check every set of Jellyfin's thumbnails first, as serve does. counted, when set, is given the counts as soon as the videos are read,
// again once Jellyfin's sets are checked, and before any BIF is upgraded, so serve's page need not wait for them. hold, when set, is held while the
// videos are read, so serve cuts no BIF as its trickplays are made while they are, and counts each once.
type copyRun struct {
	upgrade, dry bool
	limit        int
	count, sets  bool
	counted      func(*tallies)
	hold         sync.Locker
}

// copyBIFs makes BIFs from Jellyfin's thumbnails and says the totals, returning what it did and, when asked, the counts of what there is once done.
func copyBIFs(ctx context.Context, f *FlagData, out io.Writer, r copyRun) (*tally, *tallies, error) {
	if err := f.check(); err != nil {
		return nil, nil, err
	}
	naming, err := f.naming()
	if err != nil {
		return nil, nil, err
	}

	s, err := f.open(ctx, true)
	if err != nil {
		return nil, nil, err
	}
	defer s.close()

	// what is read is counted as of when the read ended
	take := func(ctx context.Context) (*inventory.Inventory, time.Time, error) {
		if r.hold != nil {
			r.hold.Lock()
			defer r.hold.Unlock()
		}
		inv, readErr := f.take(ctx, s, out)

		return inv, time.Now(), readErr
	}

	liveOf(ctx).start("reading the libraries")
	inv, read, err := take(ctx)
	if err != nil {
		return nil, nil, err
	}

	if err := s.checkSheets(ctx, f, inv, out); err != nil {
		return nil, nil, fmt.Errorf("stopped: %w", err)
	}

	// the counts as read go to the page at once: the check of Jellyfin's sets and the upgrades take a while longer
	if r.counted != nil {
		var c *tallies
		if c, err = s.counts(ctx, f, inv, 0, nil, 0); err != nil {
			return nil, nil, err
		}
		c.read = read
		r.counted(c)
	}

	var (
		sets int
		bad  map[string]badSet
	)
	if r.sets {
		liveOf(ctx).start("checking Jellyfin's thumbnails")
		if sets, bad, err = s.checkSets(ctx, f, out); err != nil {
			return nil, nil, fmt.Errorf("checking Jellyfin's thumbnails: %w", err)
		}
	}
	var steps []plan.Step
	for _, v := range inv.Videos {
		if f.inScope(v) && v.Jellyfin != nil {
			step := plan.Copy(v, plan.CopyOptions{Naming: naming, Upgrade: r.upgrade, Changed: s.changed})

			// no BIF is cut from incomplete thumbnails in place of one the video has, nor from sheets that are not there
			if b, ok := bad[step.From.Folder(s.trickplay)]; ok && (step.Action == plan.Upgrade || step.Action == plan.Remake || step.Action == plan.Make && b.problem.Kind == verify.Broken) {
				step.Action, step.Reason, step.Why = plan.Leave, plan.Incomplete, "Jellyfin's thumbnails are incomplete: "+b.problem.Why
			}
			steps = append(steps, step)
		}
	}
	printerOf(ctx).Verbosef("%s\n", paint(quiet, number(len(steps))+" of the videos have Jellyfin thumbnails"))

	if r.counted != nil {
		held := 0
		for _, st := range steps {
			if st.Reason == plan.Incomplete {
				held++
			}
		}
		var c *tallies
		if c, err = s.counts(ctx, f, inv, sets, bad, held); err != nil {
			return nil, nil, err
		}
		c.read = read
		r.counted(c)
	}
	liveOf(ctx).start("upgrading")

	rec, err := f.record(r.dry)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rec.Close() }()

	t := carryOut(ctx, steps, f.Workers, r.limit, r.dry, job{write: s.cut, from: s.cutFrom}, rec)
	t.say(printerOf(ctx), r.dry, rec)
	if !r.count || ctx.Err() != nil {
		return t, nil, nil
	}

	// the folders are read again when BIFs went in or out, so the counts are of what is there now
	changed := t.removed
	for _, n := range t.done {
		changed += n
	}
	liveOf(ctx).start("counting what there is now")
	if !r.dry && changed > 0 {
		if inv, read, err = take(withSteps(ctx, "counting again, ")); err != nil {
			return t, nil, err
		}
	}

	c, err := s.counts(ctx, f, inv, sets, bad, t.left[plan.Incomplete])
	if c != nil {
		c.read = read
	}

	return t, c, err
}

// counts is what there is, as serve's page shows it: the counts scan ends with, the sets of Jellyfin's thumbnails checked and those found
// incomplete, and how many videos were held back for them.
func (s *sources) counts(ctx context.Context, f *FlagData, inv *inventory.Inventory, sets int, bad map[string]badSet, held int) (*tallies, error) {
	// how wide each video is says whether its BIF and Jellyfin's thumbnails of it could be wider
	var ids []int64
	for _, v := range inv.Videos {
		if (v.Jellyfin != nil || len(v.BIFs) > 0) && v.Found && f.inScope(v) {
			ids = append(ids, v.ID)
		}
	}
	widths, err := s.emby.Widths(ctx, ids)
	if err != nil {
		return nil, err
	}

	c := countUp(f, s, inv, nil, widths)
	c.sets, c.bad, c.held = sets, inOrder(bad), held

	return c, nil
}

// cutFrom is the set of Jellyfin's thumbnails a step's BIF is cut from, as the line that starts it says.
func (s *sources) cutFrom(step plan.Step) string {
	return fmt.Sprintf("Jellyfin's %s on %s %s", plural(step.From.Count, "thumbnail", "thumbnails"), plural(step.From.Sheets(), "sheet", "sheets"), paint(quiet, "in "+step.From.Folder(s.trickplay)))
}

// cut makes a step's BIF from Jellyfin's thumbnails, with a note in its first picture saying which set it was cut from and when that was made. When is
// looked at again here, not taken from the check at the start, as Jellyfin may have written the sheets again since.
func (s *sources) cut(ctx context.Context, step plan.Step) (data []byte, target string, err error) {
	changed, err := trickplay.Changed(s.trickplay, step.From)
	if err != nil {
		return nil, "", fmt.Errorf("looking at the thumbnails: %w", err)
	}

	frames, err := trickplay.Cut(ctx, s.trickplay, step.From, jpegQuality)
	if err != nil {
		return nil, "", err
	}
	frames[0] = bif.WithNote(frames[0], plan.CopyNote(step.From, changed))

	var b bytes.Buffer
	if err := bif.Write(&b, step.From.Interval, frames); err != nil {
		return nil, "", err
	}

	return b.Bytes(), step.Target, nil
}

// asMade cuts a video's BIF from the thumbnails ebb has just made of it, as copy --upgrade would, so it waits neither for Jellyfin to find them
// nor for the next BIF round. held is shared with serve's BIF round, which takes it whole while it reads the folders.
type asMade struct {
	s      *sources
	f      *FlagData
	naming plan.Naming
	libs   []emby.Library
	rec    *place.Record
	held   *sync.RWMutex
	// told is told of each BIF cut, or that failed, for serve's page: cut is nil for one that did not go in.
	told func(video string, cut *bifCut, err error)
}

// newAsMade is an asMade with Emby's database open and the libraries in hand, adding what it writes to rec. done closes the database.
func newAsMade(ctx context.Context, f *FlagData, rec *place.Record, held *sync.RWMutex, told func(string, *bifCut, error)) (a *asMade, done func(), err error) {
	naming, err := f.naming()
	if err != nil {
		return nil, nil, err
	}
	where, err := f.paths()
	if err != nil {
		return nil, nil, err
	}
	db, err := emby.Open(ctx, home(f.EmbyDB))
	if err != nil {
		return nil, nil, fmt.Errorf("--emby-db-path (%s): %w", envNames[embyDBSetting], err)
	}

	libs, err := db.Libraries(ctx)
	if err == nil {
		libs, err = inventory.Keep(libs, f.libraries())
	}
	if err != nil {
		_ = db.Close()

		return nil, nil, err
	}

	s := &sources{emby: db, trickplay: home(f.Trickplay), paths: where}

	return &asMade{s: s, f: f, naming: naming, libs: libs, rec: rec, held: held, told: told}, func() { _ = db.Close() }, nil
}

// bif cuts the BIF of a video ebb has just made these sets of thumbnails of, when Emby has it in one of the libraries and the BIF beside it is not
// already as good. It says what it did, "" for nothing, and tells serve's page.
func (a *asMade) bif(ctx context.Context, v jellyfin.Video, made []trickplay.Info) (string, error) {
	said, cut, err := a.cut(ctx, v, made)

	// one cut short by a stop is not a failure
	told := err
	if ctx.Err() != nil {
		told = nil
	}
	if told != nil || cut != nil {
		a.told(v.Path, cut, told)
	}

	return said, err
}

// cut is bif, saying what was cut for the page's counts, nil when nothing was.
func (a *asMade) cut(ctx context.Context, v jellyfin.Video, made []trickplay.Info) (string, *bifCut, error) {
	item, found, err := a.s.emby.ByPath(ctx, a.libs, v.Path)
	if err != nil {
		return "", nil, fmt.Errorf("finding the video in Emby: %w", err)
	}
	iv := &inventory.Video{Item: item, Local: a.s.paths.Local(item.Path)}
	if !found || item.Library == "" || !a.f.inScope(iv) {
		return "", nil, nil
	}

	// the BIF round reads no folder while this one is read and written, so the BIF is in its counts or put back on them, never both
	a.held.RLock()
	defer a.held.RUnlock()

	_ = inventory.Folder(ctx, filepath.Dir(iv.Local), []*inventory.Video{iv})
	widths, err := a.s.emby.Widths(ctx, []int64{item.ID})
	if err != nil {
		return "", nil, err
	}

	// what the BIF round would have done before these were made, as the counts have it, and what is to be done now
	if len(v.Thumbnails) > 0 {
		iv.Jellyfin = &v
	}
	before := plan.Copy(iv, plan.CopyOptions{Naming: a.naming, Upgrade: true, Changed: a.s.changed})

	now := v
	now.Thumbnails = append(slices.Clone(made), v.Thumbnails...)
	slices.SortStableFunc(now.Thumbnails, func(x, y trickplay.Info) int { return y.Width - x.Width })
	iv.Jellyfin = &now
	step := plan.Copy(iv, plan.CopyOptions{Naming: a.naming, Upgrade: true, Changed: a.s.changed})
	if step.Action == plan.Leave {
		return "", nil, nil
	}

	data, target, err := a.s.cut(ctx, step)
	if err != nil {
		return "", nil, err
	}
	changes, err := place.Put(target, data, step.Action != plan.Make, step.Replace, a.rec, step.Why)
	if len(changes) == 0 {
		return "", nil, err
	}

	// the BIF went in, though removing one it replaces may then have failed
	cut := &bifCut{At: time.Now(), Library: item.Library, Width: step.From.Width, Was: before.Action, Wide: a.f.Size}
	if w := widths[item.ID]; w > 0 && w < cut.Wide {
		cut.Wide = w
	}
	for _, b := range iv.BIFs {
		w := 0
		if b.Err == nil {
			w = b.Info.Width
		}
		cut.Had = append(cut.Had, w)
	}

	return past(step.Action) + " " + filepath.Base(target), cut, err
}
