package cli

import (
	"context"
	"errors"
	"fmt"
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
video at a time; ebb makes --build-workers at once (1), and on another machine if need be.

Jellyfin adds them to its database itself when it next looks at each video, in its trickplay
task or a library scan. ebb never writes to the database, only the sheets.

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

			return runTrickplay(cmd, GetFlags(), dry, limit)
		},
	}

	cmd.Flags().BoolP("dry-run", "n", false, "say what would be done, and do nothing")
	cmd.Flags().Int("limit", 0, "do at most this many videos: every one when 0")

	return cmd
}

// runTrickplay makes Jellyfin's thumbnails for the videos it has none of.
func runTrickplay(cmd *cobra.Command, f *FlagData, dry bool, limit int) error {
	if err := f.check(); err != nil {
		return err
	}
	if err := need(map[string]string{"jf-db-path": f.JellyfinDB, "jf-trickplay-path": f.Trickplay}); err != nil {
		return err
	}

	// Jellyfin keeps its database in data/ and its settings in config/, side by side
	db := home(f.JellyfinDB)
	settings := filepath.Join(filepath.Dir(filepath.Dir(db)), "config", "system.xml")
	set, err := trickplay.ReadSettings(settings)
	if err != nil {
		return fmt.Errorf("reading Jellyfin's settings: %w", err)
	}
	if set.KeyFrames {
		return fmt.Errorf("ebb does not copy taking key frames alone, as %s sets Jellyfin to", settings)
	}

	ctx, stop := signals(cmd)
	defer stop()

	jpg := trickplay.JPEG{Djpeg: "djpeg", Cjpeg: "cjpeg"}
	if !dry {
		if err := ffmpeg.Check(ctx, f.FFmpeg); err != nil {
			return fmt.Errorf("--ffmpeg (%s): %w", envNames["ffmpeg"], err)
		}
		if err := jpg.Check(ctx); err != nil {
			return err
		}
	}

	m, err := f.paths()
	if err != nil {
		return err
	}
	jf, err := jellyfin.Open(ctx, db)
	if err != nil {
		return fmt.Errorf("--jf-db-path (%s): %w", envNames["jf-db-path"], err)
	}
	defer func() { _ = jf.Close() }()

	out := cmd.ErrOrStderr()
	say(out, paint(quiet, "reading the videos Jellyfin has no thumbnails of"))
	began := time.Now()
	videos, err := jf.Waiting(ctx)
	if err != nil {
		return fmt.Errorf("reading Jellyfin's videos: %w", err)
	}
	say(out, paint(quiet, "Jellyfin has "), paint(mark, number(len(videos))), paint(quiet, " videos with no thumbnails yet, in "+verify.Length(time.Since(began))))

	rec, err := f.record(dry)
	if err != nil {
		return err
	}
	defer func() { _ = rec.Close() }()

	mk := maker{db: jf, paths: m, root: home(f.Trickplay), set: set, jpeg: jpg, rec: rec, ffmpeg: ffmpeg.Options{Program: f.FFmpeg, HWAccel: f.HWAccel, Interval: set.Interval, Quality: set.Qscale, Threads: set.Threads}}
	t := mk.run(ctx, videos, f.BuildWorkers, limit, dry)
	t.say(dry, rec)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stopped: %w", err)
	}
	if t.failed > 0 {
		return fmt.Errorf("%s failed", plural(t.failed, "video", "videos"))
	}

	return nil
}

// Why a video is left as it is, as the totals count them. Those Jellyfin makes its own way are left to it; the rest are left until they can be.
const (
	leftWaiting    = "have sheets Jellyfin has yet to find"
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

// maker makes Jellyfin's thumbnails.
type maker struct {
	db     *jellyfin.DB
	paths  paths.Map
	root   string
	set    trickplay.Settings
	ffmpeg ffmpeg.Options
	jpeg   trickplay.JPEG
	rec    *place.Record
}

// sheetsTally is what a run making Jellyfin's thumbnails did.
type sheetsTally struct {
	mu     sync.Mutex
	made   int
	failed int
	left   map[string]int
}

// sheetJob is a video to make thumbnails of: where it is found here, how long it runs, and its picture as Jellyfin read it.
type sheetJob struct {
	video   jellyfin.Video
	local   string
	runTime time.Duration
	stream  ffmpeg.Stream
}

// run makes the thumbnails of each video, workers at a time and at most limit of them when limit is above 0. Each is said as it starts and again
// once done, as copy and build say theirs. A video that fails is said and counted, and the rest go on. A dry run says what would be made.
func (m maker) run(ctx context.Context, videos []jellyfin.Video, workers, limit int, dry bool) *sheetsTally {
	t := &sheetsTally{left: map[string]int{}}

	total := len(videos)
	if limit > 0 {
		total = min(total, limit)
	}
	of := number(total)
	at := func(n int) string {
		return paint(progress(n, total), fmt.Sprintf("[%*s/%s]", len(of), number(n), of))
	}
	under := strings.Repeat(" ", len(of)*2+3)
	width := 9
	if dry {
		width = 10
	}
	verb := func(colour, word string) string { return paint(colour, fmt.Sprintf("%-*s", width, word)) }
	detail := func(label, text string) string {
		return fmt.Sprintf("%s %s %s\n", under, paint(quiet, fmt.Sprintf("%-*s", width, label)), text)
	}

	var (
		next, started, ended int
		begun                = time.Now()
	)
	// the next video to look at, and false when there are none left or enough have been started
	take := func() (jellyfin.Video, bool) {
		t.mu.Lock()
		defer t.mu.Unlock()

		if next >= len(videos) || (limit > 0 && started >= limit) {
			return jellyfin.Video{}, false
		}
		next++

		return videos[next-1], true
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

	_ = parallel.Each(ctx, workers, workers, func(ctx context.Context, _ int) error {
		for ctx.Err() == nil {
			v, ok := take()
			if !ok {
				return nil
			}

			job, why, err := m.look(ctx, v)
			if err == nil && why != "" {
				t.mu.Lock()
				t.left[why]++
				cout.Verbosef("%s %s: %s\n", verb(quiet, "left"), named(v.Path), paint(quiet, why))
				t.mu.Unlock()

				continue
			}
			if !start() {
				return nil
			}
			from := detail("from", named(v.Path)+paint(quiet, fmt.Sprintf(", a thumbnail every %s with ffmpeg, %s", verify.Length(m.set.Interval), m.where(job.stream))))

			if err == nil && dry {
				t.mu.Lock()
				ended++
				t.made++
				w, h, _ := job.stream.Size(m.set.Widths[0])
				about := plural(int(job.runTime/m.set.Interval)+1, "thumbnail", "thumbnails")
				cout.Printf("%s %s %s: %s, %dx%d\n%s%s", at(ended), verb(todo, "would make"), paint("bold", filepath.Base(v.Path)), about, w, h, detail("in", paint(quiet, m.folder(job, m.set.Widths[0]))), from)
				t.mu.Unlock()

				continue
			}

			var (
				made  []trickplay.Info
				held  int64
				began = time.Now()
			)
			if err == nil {
				t.mu.Lock()
				cout.Printf("%s %s %s\n", under, verb(todo, "making"), paint("bold", filepath.Base(v.Path)))
				t.mu.Unlock()

				made, held, err = m.make(ctx, job)
			}

			t.mu.Lock()
			ended++
			if err != nil {
				if ctx.Err() != nil {
					t.mu.Unlock()

					return ctx.Err()
				}
				t.failed++
				cout.Errorf("%s %s %s: %s\n%s", at(ended), verb(bad, "failed"), paint("bold", filepath.Base(v.Path)), paint(bad, err.Error()), from)
				t.mu.Unlock()

				continue
			}

			t.made++
			left := time.Duration(float64(time.Since(begun)) / float64(ended) * float64(total-ended))
			var said strings.Builder
			for _, i := range made {
				fmt.Fprintf(&said, "%s %s %s: %s on %s, %dx%d, %s, in %s%s\n", at(ended), verb(good, "made"), paint("bold", filepath.Base(v.Path)), plural(i.Count, "thumbnail", "thumbnails"), plural(i.Sheets(), "sheet", "sheets"), i.Width, i.Height, size(held), verify.Length(time.Since(began)), paint(quiet, remaining(ended, total, left)))
				said.WriteString(detail("in", paint(quiet, i.Folder(m.root))))
			}
			cout.Quietf("%s%s", said.String(), from)
			t.mu.Unlock()
		}

		return ctx.Err()
	})

	return t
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
	if _, err := os.Stat(filepath.Dir(trickplay.Info{ItemID: v.ID}.Folder(m.root))); err == nil {
		return job, leftWaiting, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return job, "", err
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

	return job, "", nil
}

// make takes a video's thumbnails for each width Jellyfin is set to, lays them on sheets and puts them where Jellyfin keeps them, adding each set
// to the record. It returns the sets made and how much they hold on disk.
func (m maker) make(ctx context.Context, job sheetJob) (made []trickplay.Info, held int64, err error) {
	for _, width := range m.set.Widths {
		o := m.ffmpeg
		o.Width = width
		frames, err := ffmpeg.JellyfinFrames(ctx, o, job.local, job.stream)
		if err != nil {
			return made, held, err
		}

		sheets, w, h, err := m.jpeg.Sheets(ctx, frames, m.set.Columns, m.set.Rows, m.set.Quality)
		if err != nil {
			return made, held, err
		}

		i := trickplay.Info{ItemID: job.video.ID, Width: job.stream.Widest(width), Height: h, Columns: m.set.Columns, Rows: m.set.Rows, Count: len(frames), Interval: m.set.Interval}
		// Jellyfin turns away thumbnails of another width than it names their folder for
		if w != i.Width {
			return made, held, fmt.Errorf("ffmpeg made the thumbnails %d wide, where Jellyfin takes them %d wide", w, i.Width)
		}
		if err := trickplay.Write(m.root, i, sheets); err != nil {
			return made, held, err
		}
		if err := m.rec.Add("made", i.Folder(m.root), "Jellyfin had no thumbnails of "+job.video.Path); err != nil {
			return made, held, err
		}

		made = append(made, i)
		for _, s := range sheets {
			held += int64(len(s))
		}
	}

	return made, held, nil
}

// say writes the totals: what was made, or would be, what failed, what was left and why, and where the record is.
func (t *sheetsTally) say(dry bool, rec *place.Record) {
	if dry {
		cout.Quietf("would make %s\n", amount(t.made, todo))
	} else {
		cout.Quietf("made %s, failed %s\n", amount(t.made, good), amount(t.failed, bad))
	}

	var jellyfins, others []string
	for _, why := range []string{leftWaiting, leftNotHere, leftDisc, leftBackdrop, leftShort, leftNoPicture, leftHDR, leftInterlaced, leftTurned} {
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
