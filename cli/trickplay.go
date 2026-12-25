package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/ffmpeg"
	"github.com/katbyte/emby-bif-builder/lib/jellyfin"
	"github.com/katbyte/emby-bif-builder/lib/paths"
	"github.com/katbyte/emby-bif-builder/lib/place"
	"github.com/katbyte/emby-bif-builder/lib/trickplay"
	"github.com/katbyte/emby-bif-builder/lib/verify"
	"github.com/katbyte/go-kt/cout"
	"github.com/katbyte/go-kt/parallel"
	"github.com/spf13/cobra"
)

func trickplayCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trickplay",
		Short: "Make Jellyfin's thumbnails for the videos it has not got to yet, the way Jellyfin makes them",
		Long: `Makes Jellyfin's thumbnails of each video it has none of yet, as Jellyfin would: the same
frames, at the same size, on the same sheets, in its trickplay folder. Jellyfin makes them a
video at a time; ebb makes --build-workers at once (one for each processor), and on another
machine if need be.

Jellyfin adds them to its database itself when it next looks at each video, in its trickplay
task or a library scan. ebb never writes to the database, only the sheets.

The videos Jellyfin's log says it failed on go first; --failed-only makes only those. A video
whose thumbnails are narrower than Jellyfin is now set to make gets wider ones beside them.

How they are made is read from Jellyfin's own settings, system.xml in the config folder beside
its database's data folder: how far apart, how wide, how many on a sheet, how well kept.
--hwaccel cuda decodes and scales on an NVIDIA card the videos Jellyfin would put there.

Videos that are HDR, interlaced or turned are left to Jellyfin, which handles them in ways
ebb does not copy. It needs ffmpeg, and libjpeg-turbo's djpeg and cjpeg to read and write the
pictures as Jellyfin does.

--dry-run says what would be done and does nothing; --limit stops after so many.`,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true

			dry, _ := cmd.Flags().GetBool("dry-run")
			limit, _ := cmd.Flags().GetInt("limit")
			failedOnly, _ := cmd.Flags().GetBool("failed-only")

			return runTrickplay(cmd, GetFlags(), sheetsRun{dry: dry, limit: limit, failedOnly: failedOnly})
		},
	}

	cmd.Flags().BoolP("dry-run", "n", false, "say what would be done, and do nothing")
	cmd.Flags().Int("limit", 0, "do at most this many videos: every one when 0")
	cmd.Flags().Bool("failed-only", false, "make only those Jellyfin's log says it failed on, which otherwise go first")

	return cmd
}

// runTrickplay makes Jellyfin's thumbnails for the videos it has none of.
func runTrickplay(cmd *cobra.Command, f *FlagData, r sheetsRun) error {
	ctx, stop := signals(cmd)
	defer stop()

	t, err := makeSheets(ctx, f, cmd.ErrOrStderr(), r)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stopped: %w", err)
	}
	if t.failed > 0 {
		return fmt.Errorf("%s failed", plural(t.failed, "video", "videos"))
	}

	return nil
}

// sheetsRun is which of the videos Jellyfin has no thumbnails of a run makes them for.
type sheetsRun struct {
	// dry says what would be made and makes nothing; limit stops after so many, when above 0.
	dry   bool
	limit int
	// failedOnly makes those alone that Jellyfin's log says it failed on, which otherwise go first.
	failedOnly bool
}

// stallAfter is how long ffmpeg may go without writing a thumbnail before it is stopped and the video counted as failed. Even a hard video on a
// busy machine writes one every minute or so.
const stallAfter = 10 * time.Minute

// makeSheets makes Jellyfin's thumbnails for the videos it has none of, as r says, those Jellyfin's log says it failed on first, and says the totals.
func makeSheets(ctx context.Context, f *FlagData, out io.Writer, r sheetsRun) (*sheetsTally, error) {
	m, done, err := newMaker(ctx, f, r.dry)
	if err != nil {
		return nil, err
	}
	defer done()

	found, err := m.videos(ctx, out, r.failedOnly)
	if err != nil {
		return nil, err
	}

	t := newSheetsTally()
	m.run(ctx, t, &list{videos: found.videos, failed: found.failed}, f.BuildWorkers, r.limit, r.dry)
	t.waiting = found.waiting
	t.say(r.dry, m.rec)

	return t, nil
}

// maker makes Jellyfin's thumbnails.
type maker struct {
	db     *jellyfin.DB
	dbPath string
	paths  paths.Map
	root   string
	set    trickplay.Settings
	ffmpeg ffmpeg.Options
	jpeg   trickplay.JPEG
	rec    *place.Record
	// bifs, when set, cuts each video's BIF once its thumbnails are made.
	bifs *asMade
}

// newMaker is a maker ready to make Jellyfin's thumbnails: its settings read, ffmpeg and the JPEG tools checked, its database and the record open.
// done closes them.
func newMaker(ctx context.Context, f *FlagData, dry bool) (m maker, done func(), err error) {
	if err := f.check(); err != nil {
		return m, nil, err
	}
	if err := need(map[string]string{jellyfinDBSetting: f.JellyfinDB, trickplaySetting: f.Trickplay}); err != nil {
		return m, nil, err
	}

	// Jellyfin keeps its database in data/ and its settings in config/, side by side
	db := home(f.JellyfinDB)
	settings := filepath.Join(filepath.Dir(filepath.Dir(db)), "config", "system.xml")
	set, err := trickplay.ReadSettings(settings)
	if err != nil {
		return m, nil, fmt.Errorf("reading Jellyfin's settings: %w", err)
	}
	if set.KeyFrames {
		return m, nil, fmt.Errorf("ebb does not copy taking key frames alone, as %s sets Jellyfin to", settings)
	}

	jpg := trickplay.JPEG{Djpeg: "djpeg", Cjpeg: "cjpeg"}
	if !dry {
		if err := ffmpeg.Check(ctx, f.FFmpeg); err != nil {
			return m, nil, fmt.Errorf("--ffmpeg (%s): %w", envNames["ffmpeg"], err)
		}
		if err := jpg.Check(ctx); err != nil {
			return m, nil, err
		}
	}

	where, err := f.paths()
	if err != nil {
		return m, nil, err
	}
	jf, err := jellyfin.Open(ctx, db)
	if err != nil {
		return m, nil, fmt.Errorf("--jf-db-path (%s): %w", envNames[jellyfinDBSetting], err)
	}
	rec, err := f.record(dry)
	if err != nil {
		_ = jf.Close()

		return m, nil, err
	}

	m = maker{db: jf, dbPath: db, paths: where, root: home(f.Trickplay), set: set, jpeg: jpg, rec: rec, ffmpeg: ffmpeg.Options{Program: f.FFmpeg, HWAccel: f.HWAccel, Interval: set.Interval, Quality: set.Qscale, Threads: set.Threads, Stall: stallAfter}}

	return m, func() { _ = rec.Close(); _ = jf.Close() }, nil
}

// sheetList is the videos to make thumbnails of, and what was read to find them: how many Jellyfin has none of, those its log says it failed on by
// ID, and how many videos it has thumbnails of at each width, the widest of each video's.
type sheetList struct {
	videos  []jellyfin.Video
	waiting int
	failed  map[string]bool
	widths  map[int]int
}

// videos is the videos to make thumbnails of: those Jellyfin has none of and those whose thumbnails are narrower than it is now set to make, in the
// order of their paths, those Jellyfin's log says it failed on first, or alone when failedOnly.
func (m maker) videos(ctx context.Context, out io.Writer, failedOnly bool) (sheetList, error) {
	say(out, paint(quiet, "reading the videos Jellyfin has no thumbnails of"))
	began := time.Now()
	videos, err := m.db.Waiting(ctx)
	if err != nil {
		return sheetList{}, fmt.Errorf("reading Jellyfin's videos: %w", err)
	}
	say(out, paint(quiet, "Jellyfin has "), paint(mark, number(len(videos))), paint(quiet, " videos with no thumbnails yet, in "+verify.Length(time.Since(began))))
	found := sheetList{waiting: len(videos)}

	// those whose thumbnails are narrower than Jellyfin is now set to make them go alongside, in the order of their paths
	began = time.Now()
	narrow, widths, err := narrower(ctx, m.db, m.set)
	if err != nil {
		return sheetList{}, err
	}
	say(out, paint(quiet, "and "), paint(mark, number(len(narrow))), paint(quiet, fmt.Sprintf(" with thumbnails narrower than %d, in %s", slices.Max(m.set.Widths), verify.Length(time.Since(began)))))
	videos = append(videos, narrow...)
	slices.SortStableFunc(videos, func(a, b jellyfin.Video) int { return strings.Compare(a.Path, b.Path) })

	found.videos, found.failed = failedFirst(out, m.dbPath, videos, failedOnly)
	found.widths = widths

	return found, nil
}

// source is the videos a run takes one at a time: a list, or serve's queue, which waits for more once all are taken.
type source interface {
	// next is the next video, and false once there are none, or ctx has ended.
	next(ctx context.Context) (jellyfin.Video, bool)
	// done says a video taken is finished with, and whether it failed.
	done(v jellyfin.Video, failed bool)
	// size is how many videos there are, for the count of how far a run has got.
	size() int
	// jellyfinFailed is whether Jellyfin's log says it failed on the video with this ID.
	jellyfinFailed(id string) bool
}

// list is a source of the videos given, each once, with those Jellyfin's log says it failed on by ID.
type list struct {
	mu     sync.Mutex
	videos []jellyfin.Video
	at     int
	failed map[string]bool
}

func (l *list) next(context.Context) (jellyfin.Video, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.at >= len(l.videos) {
		return jellyfin.Video{}, false
	}
	l.at++

	return l.videos[l.at-1], true
}

func (*list) done(jellyfin.Video, bool) {}

func (l *list) size() int { return len(l.videos) }

func (l *list) jellyfinFailed(id string) bool { return l.failed[id] }

// narrower is the videos whose widest thumbnails are narrower than the widest Jellyfin is now set to make, and how many videos have thumbnails at
// each width, the widest of each. Videos narrower still are among them, and are left once their picture is read.
func narrower(ctx context.Context, jf *jellyfin.DB, set trickplay.Settings) (narrow []jellyfin.Video, widths map[int]int, err error) {
	all, err := jf.Thumbnails(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("reading Jellyfin's thumbnails: %w", err)
	}

	widest := slices.Max(set.Widths)
	widths = map[int]int{}
	for _, v := range all {
		i, ok := v.Widest()
		if !ok {
			continue
		}
		widths[i.Width]++
		if i.Width < 2*(widest/2) {
			narrow = append(narrow, v)
		}
	}

	return narrow, widths, nil
}

// failedFirst puts the videos Jellyfin's log says it failed on first, or alone when only those are wanted, and says how many there are. Those are
// the videos it would otherwise leave until the next time its task reaches them, to fail again. A log that cannot be read leaves the videos as they
// are, and is said.
func failedFirst(out io.Writer, db string, all []jellyfin.Video, only bool) (videos []jellyfin.Video, failed map[string]bool) {
	dir := jellyfin.LogFolder(db)
	when, err := jellyfin.Failed(dir)
	if err != nil {
		say(out, paint(todo, "Jellyfin's log cannot be read, so the videos it failed on are not known: "+err.Error()))
		if only {
			return nil, nil
		}

		return all, nil
	}

	failed = map[string]bool{}
	for id := range when {
		failed[id] = true
	}
	first := slices.DeleteFunc(slices.Clone(all), func(v jellyfin.Video) bool { return !failed[v.ID] })
	say(out, paint(quiet, "Jellyfin's log says it failed on "), paint(mark, number(len(first))), paint(quiet, " of them, in "+dir))
	if only {
		return first, failed
	}

	return append(first, slices.DeleteFunc(all, func(v jellyfin.Video) bool { return failed[v.ID] })...), failed
}

// Why a video is left as it is, as the totals count them. Those Jellyfin makes its own way are left to it; the rest are left until they can be.
const (
	leftWaiting    = "have sheets Jellyfin has yet to find"
	leftWide       = "have thumbnails as wide as the video"
	leftNotHere    = "are not found here"
	leftDisc       = "are discs, which Jellyfin makes none of"
	leftBackdrop   = "are in a backdrops folder, as theme videos are, which Jellyfin makes none of"
	leftShort      = "are shorter than one thumbnail apart, which Jellyfin makes none of"
	leftNoPicture  = "have no picture Jellyfin read"
	leftHDR        = "are HDR"
	leftInterlaced = "are interlaced"
	leftTurned     = "are turned"
)

// leftToJellyfin is the reasons Jellyfin makes a video's thumbnails in a way ebb does not copy.
var leftToJellyfin = []string{leftHDR, leftInterlaced, leftTurned}

// Why a set of thumbnails was made, as the record says: the video's path comes after the first or second and before the last, and serve's page
// reads it back out.
const (
	noThumbnailsOf = "Jellyfin had no thumbnails of "
	narrowerOf     = "Jellyfin had only narrower thumbnails of "
	takenAgain     = ", taken on the processor where the card failed"
)

// sheetsTally is what a run making Jellyfin's thumbnails did.
type sheetsTally struct {
	mu     sync.Mutex
	made   int
	failed int
	left   map[string]int
	// mended is how many of those made Jellyfin's log says it failed on, wider how many it had narrower thumbnails of, bifs how many BIFs were cut
	// from them, and waiting how many videos Jellyfin has no thumbnails of.
	mended, wider, bifs int
	waiting             int
}

// newSheetsTally is a tally with nothing done yet.
func newSheetsTally() *sheetsTally { return &sheetsTally{left: map[string]int{}} }

// sheetsTotals is what a run has made and failed on so far, how many of those made were mended or wider, and how many BIFs were cut from them.
type sheetsTotals struct{ made, failed, mended, wider, bifs int }

// totals is what the run has done so far, for serve to count each hour's share of a run that goes on.
func (t *sheetsTally) totals() sheetsTotals {
	t.mu.Lock()
	defer t.mu.Unlock()

	return sheetsTotals{t.made, t.failed, t.mended, t.wider, t.bifs}
}

// sheetJob is a video to make thumbnails of: where it is found here, how long it runs, and its picture as Jellyfin read it.
type sheetJob struct {
	video   jellyfin.Video
	local   string
	runTime time.Duration
	stream  ffmpeg.Stream
	// widths is the widths Jellyfin is set to make that it has no thumbnails at yet, as wide as the video allows.
	widths []int
	// progress is told how many thumbnails ffmpeg has written, for the page.
	progress func(pictures int)
}

// run makes the thumbnails of each video the source gives into t, workers at a time and at most limit of them when limit is above 0. Each is said as
// it starts and again once done, as copy and build say theirs. A video that fails is said and counted, and the rest go on. A dry run says what
// would be made.
func (m maker) run(ctx context.Context, t *sheetsTally, src source, workers, limit int, dry bool) {
	p := printerOf(ctx)
	total := func() int {
		if limit > 0 {
			return min(src.size(), limit)
		}

		return src.size()
	}
	at := func(n int) string {
		all := total()
		of := number(all)

		return paint(progress(n, all), fmt.Sprintf("[%*s/%s]", len(of), number(n), of))
	}
	under := strings.Repeat(" ", len(number(total()))*2+3)
	width := 9
	if dry {
		width = 10
	}
	verb := func(colour, word string) string { return paint(colour, fmt.Sprintf("%-*s", width, word)) }
	detail := func(label, text string) string {
		return fmt.Sprintf("%s %s %s\n", under, paint(quiet, fmt.Sprintf("%-*s", width, label)), text)
	}

	var (
		started, ended int
		begun          = time.Now()
	)
	// the next video to look at, and false when there are none left or enough have been started
	take := func() (jellyfin.Video, bool) {
		t.mu.Lock()
		full := limit > 0 && started >= limit
		t.mu.Unlock()
		if full {
			return jellyfin.Video{}, false
		}

		return src.next(ctx)
	}
	// whether another may be started, counting it when it may
	start := func() bool {
		t.mu.Lock()
		defer t.mu.Unlock()

		if limit > 0 && started >= limit {
			return false
		}
		started++

		return true
	}

	// each makes one video's thumbnails, and says whether it failed, and whether to stop
	each := func(ctx context.Context, v jellyfin.Video) (failed, quit bool) {
		job, why, err := m.look(ctx, v)
		if err == nil && why != "" {
			t.mu.Lock()
			t.left[why]++
			p.Verbosef("%s %s: %s\n", verb(quiet, "left"), named(v.Path), paint(quiet, why))
			t.mu.Unlock()

			return false, false
		}
		if !start() {
			return false, true
		}
		from := detail("from", named(v.Path)+paint(quiet, fmt.Sprintf(", a thumbnail every %s with ffmpeg, %s", verify.Length(m.set.Interval), m.where(job.stream))))

		if err == nil && dry {
			t.mu.Lock()
			ended++
			t.made++
			w, h, _ := job.stream.Size(job.widths[0])
			about := plural(int(job.runTime/m.set.Interval)+1, "thumbnail", "thumbnails")
			p.Printf("%s %s %s: %s, %dx%d\n%s%s", at(ended), verb(todo, "would make"), paint("bold", filepath.Base(v.Path)), about, w, h, detail("in", paint(quiet, m.folder(job, job.widths[0]))), from)
			t.mu.Unlock()

			return false, false
		}

		var (
			made  []trickplay.Info
			held  int64
			again bool
			began = time.Now()
		)
		if err == nil {
			t.mu.Lock()
			p.Printf("%s %s %s\n", under, verb(todo, "making"), paint("bold", filepath.Base(v.Path)))
			t.mu.Unlock()

			u := liveOf(ctx).begin(v.Path, int(job.runTime/m.set.Interval)+1)
			job.progress = u.set
			made, held, again, err = m.make(ctx, job)
			liveOf(ctx).end(u)
		}

		// the BIF is cut from the thumbnails at once; one that fails is said, and the thumbnails stand
		var cut, cutErr string
		if err == nil && m.bifs != nil && len(made) > 0 {
			var e error
			if cut, e = m.bifs.bif(ctx, v, made); e != nil {
				cutErr = e.Error()
			}
		}

		t.mu.Lock()
		defer t.mu.Unlock()
		if err != nil && ctx.Err() != nil {
			return false, true
		}
		ended++
		if err != nil {
			t.failed++
			liveOf(ctx).count(ended, total(), t.failed)
			liveOf(ctx).fail(v.Path, err)
			p.Errorf("%s %s %s: %s\n%s", at(ended), verb(bad, "failed"), paint("bold", filepath.Base(v.Path)), paint(bad, err.Error()), from)

			return true, false
		}

		t.made++
		liveOf(ctx).count(ended, total(), t.failed)
		liveOf(ctx).made(v.Path)
		if len(v.Thumbnails) == 0 {
			liveOf(ctx).fresh(v.Type == "Movie" || v.Type == "Episode")
		}
		left := time.Duration(float64(time.Since(begun)) / float64(ended) * float64(max(0, total()-ended)))
		var said strings.Builder
		for _, i := range made {
			fmt.Fprintf(&said, "%s %s %s: %s on %s, %dx%d, %s, in %s%s\n", at(ended), verb(good, "made"), paint("bold", filepath.Base(v.Path)), plural(i.Count, "thumbnail", "thumbnails"), plural(i.Sheets(), "sheet", "sheets"), i.Width, i.Height, size(held), verify.Length(time.Since(began)), paint(quiet, remaining(ended, total(), left)))
			said.WriteString(detail("in", paint(quiet, i.Folder(m.root))))
		}
		if again {
			said.WriteString(detail("again", paint(mark, "the card failed, as it does for Jellyfin; taken on the processor")))
		}
		if cut != "" {
			t.bifs++
			said.WriteString(detail("BIF", paint(good, cut)))
		}
		if cutErr != "" {
			said.WriteString(detail("BIF", paint(bad, "failed: "+cutErr)))
		}
		if src.jellyfinFailed(v.ID) {
			t.mended++
			said.WriteString(detail("mended", paint(good, "Jellyfin's log says it failed on this one")))
		}
		if w, ok := v.Widest(); ok {
			t.wider++
			said.WriteString(detail("wider", paint(good, fmt.Sprintf("Jellyfin's thumbnails of it were %d wide", w.Width))))
		}
		p.Quietf("%s%s", said.String(), from)

		return false, false
	}

	// the page has the count from the start, not from when the first is done
	liveOf(ctx).count(0, total(), 0)
	_ = parallel.Each(ctx, workers, workers, func(ctx context.Context, _ int) error {
		for ctx.Err() == nil {
			v, ok := take()
			if !ok {
				return nil
			}

			failed, quit := each(ctx, v)
			src.done(v, failed)
			if quit {
				return ctx.Err()
			}
		}

		return ctx.Err()
	})
}

// where is where a video's picture is decoded, as the line saying what a video is made from puts it.
func (m maker) where(s ffmpeg.Stream) string {
	if m.ffmpeg.OnCard(s) {
		return "on cuda"
	}

	return "on the processor"
}

// folder is where a video's thumbnails of this width go.
func (m maker) folder(job sheetJob, width int) string {
	return trickplay.Info{ItemID: job.video.ID, Width: job.stream.Widest(width), Columns: m.set.Columns, Rows: m.set.Rows}.Folder(m.root)
}

// look finds a video here and what Jellyfin read of its picture, and says why it is left as it is when it is.
func (m maker) look(ctx context.Context, v jellyfin.Video) (job sheetJob, why string, err error) {
	job = sheetJob{video: v, local: m.paths.Local(v.Path)}

	// Jellyfin plays a video in a backdrops folder behind its page, and makes no thumbnails of it
	if strings.EqualFold(filepath.Base(filepath.Dir(v.Path)), "backdrops") {
		return job, leftBackdrop, nil
	}

	// sheets made by an earlier run, or by Jellyfin as this one began, wait for Jellyfin to find them
	if len(v.Thumbnails) == 0 {
		if _, err := os.Stat(filepath.Dir(trickplay.Info{ItemID: v.ID}.Folder(m.root))); err == nil {
			return job, leftWaiting, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return job, "", err
		}
	}

	info, err := os.Stat(job.local)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return job, leftNotHere, nil
	case err != nil:
		return job, "", err
	case info.IsDir() || strings.EqualFold(filepath.Ext(job.local), ".iso"):
		return job, leftDisc, nil
	}

	p, ok, err := m.db.Picture(ctx, v.ID)
	switch {
	case err != nil:
		return job, "", fmt.Errorf("reading what Jellyfin knows of its picture: %w", err)
	case !ok || p.Width <= 0 || p.Height <= 0:
		return job, leftNoPicture, nil
	case p.RunTime < m.set.Interval:
		return job, leftShort, nil
	case p.HDR:
		return job, leftHDR, nil
	case p.Interlaced:
		return job, leftInterlaced, nil
	case p.Rotation != 0:
		return job, leftTurned, nil
	}
	job.runTime = p.RunTime
	job.stream = ffmpeg.Stream{Index: p.Index, Codec: p.Codec, PixelFormat: p.PixelFormat, Width: p.Width, Height: p.Height, AspectRatio: p.AspectRatio, FrameRate: p.FrameRate}

	// a width Jellyfin has thumbnails at, or as wide, is done, and one whose sheets are already made waits for Jellyfin to find them
	waits := false
	for _, w := range m.set.Widths {
		width := job.stream.Widest(w)
		if slices.ContainsFunc(v.Thumbnails, func(i trickplay.Info) bool { return i.Width >= width }) {
			continue
		}
		if _, err := os.Stat(m.folder(job, w)); err == nil {
			waits = true

			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return job, "", err
		}
		job.widths = append(job.widths, w)
	}
	switch {
	case len(job.widths) > 0:
		return job, "", nil
	case waits:
		return job, leftWaiting, nil
	default:
		return job, leftWide, nil
	}
}

// make takes a video's thumbnails for each width Jellyfin is set to, lays them on sheets and puts them where Jellyfin keeps them, adding each set
// to the record. It returns the sets made, how much they hold on disk, and whether the card failed and they were taken on the processor.
func (m maker) make(ctx context.Context, job sheetJob) (made []trickplay.Info, held int64, again bool, err error) {
	for _, width := range job.widths {
		o := m.ffmpeg
		o.Width, o.Progress = width, job.progress
		frames, err := ffmpeg.JellyfinFrames(ctx, o, job.local, job.stream)

		// the card stops where the picture changes size partway, as it does for Jellyfin, which then makes none; the processor takes it past
		if err != nil && ctx.Err() == nil && o.OnCard(job.stream) {
			o.HWAccel = ""
			var retry error
			if frames, retry = ffmpeg.JellyfinFrames(ctx, o, job.local, job.stream); retry == nil {
				err, again = nil, true
			} else {
				err = fmt.Errorf("%w; and again on the processor: %w", err, retry)
			}
		}
		if err != nil {
			return made, held, again, err
		}

		sheets, w, h, err := m.jpeg.Sheets(ctx, frames, m.set.Columns, m.set.Rows, m.set.Quality)
		if err != nil {
			return made, held, again, err
		}

		i := trickplay.Info{ItemID: job.video.ID, Width: job.stream.Widest(width), Height: h, Columns: m.set.Columns, Rows: m.set.Rows, Count: len(frames), Interval: m.set.Interval}
		// Jellyfin turns away thumbnails of another width than it names their folder for
		if w != i.Width {
			return made, held, again, fmt.Errorf("ffmpeg made the thumbnails %d wide, where Jellyfin takes them %d wide", w, i.Width)
		}
		if err := trickplay.Write(m.root, i, sheets); err != nil {
			return made, held, again, err
		}
		why := noThumbnailsOf + job.video.Path
		if len(job.video.Thumbnails) > 0 {
			why = narrowerOf + job.video.Path
		}
		if again {
			why += takenAgain
		}
		if err := m.rec.Add("made", i.Folder(m.root), why); err != nil {
			return made, held, again, err
		}

		made = append(made, i)
		for _, s := range sheets {
			held += int64(len(s))
		}
	}

	return made, held, again, nil
}

// say writes the totals: what was made, or would be, what failed, what was left and why, and where the record is.
func (t *sheetsTally) say(dry bool, rec *place.Record) {
	if dry {
		cout.Quietf("would make %s\n", amount(t.made, todo))
	} else {
		line := fmt.Sprintf("made %s, failed %s", amount(t.made, good), amount(t.failed, bad))
		if t.mended > 0 {
			line += fmt.Sprintf(", %s of those made Jellyfin had failed on", amount(t.mended, good))
		}
		if t.wider > 0 {
			line += fmt.Sprintf(", %s wider than Jellyfin's", amount(t.wider, good))
		}
		cout.Quietf("%s\n", line)
	}

	var jellyfins, others []string
	for _, why := range []string{leftWaiting, leftWide, leftNotHere, leftDisc, leftBackdrop, leftShort, leftNoPicture, leftHDR, leftInterlaced, leftTurned} {
		n := t.left[why]
		if n == 0 {
			continue
		}
		if slices.Contains(leftToJellyfin, why) {
			jellyfins = append(jellyfins, fmt.Sprintf("%s %s", amount(n, quiet), why))
		} else {
			others = append(others, fmt.Sprintf("%s %s", amount(n, todo), why))
		}
	}
	if len(others) > 0 {
		cout.Printf("left as they are: %s\n", strings.Join(others, ", "))
	}
	if len(jellyfins) > 0 {
		cout.Printf("left to Jellyfin: %s\n", strings.Join(jellyfins, ", "))
	}

	if !dry && t.made > 0 {
		line := "Jellyfin adds them to its database when its trickplay task or a scan next reaches each video"
		if rec != nil {
			line += "; every set made is recorded in " + rec.Path
		}
		cout.Quietf("%s\n", paint(quiet, line))
	}
}
