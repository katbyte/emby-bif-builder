package cli

import (
	"bufio"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/emby"
	"github.com/katbyte/emby-bif-builder/lib/jellyfin"
	"github.com/katbyte/emby-bif-builder/lib/plan"
	"github.com/katbyte/emby-bif-builder/lib/verify"
	"github.com/katbyte/go-kt/clog"
	"github.com/katbyte/go-kt/version"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// The defaults for serve: BIFs upgraded once a day, Jellyfin's log looked at every hour, the page on port 9097, and its counts kept in a file.
const (
	defaultEvery  = "day"
	defaultListen = ":9097"
	defaultState  = "~/.emby-bif-builder-serve.json"
	retryAfter    = 24 * time.Hour
	retryMost     = 7 * 24 * time.Hour
	keptRounds    = 50
	keptFailures  = 10000
	keptBadSets   = 500
	keptDays      = 365
	keptHourly    = 183 * 24 * time.Hour
	shownChanges  = 40
	shownFailures = 20
	shownBadSets  = 20
)

// checkEvery is how often the videos to make are read again, and a round of making them put on the page: a variable, so a test can shorten it.
var checkEvery = time.Hour

// What a loop is doing between rounds, and the kinds of video a round fails on, as the page says them.
const (
	waiting         = "waiting"
	failedTrickplay = "trickplay"
	failedBIF       = "BIF"
)

// serveEnvNames binds each of serve's own settings to its environment variable, as envNames does the settings every command shares.
var serveEnvNames = map[string]string{
	"every":       "EMBY_BIF_BUILDER_EVERY",
	"failed-only": "EMBY_BIF_BUILDER_FAILED_ONLY",
	"cut-bifs":    "EMBY_BIF_BUILDER_CUT_BIFS",
	"listen":      "EMBY_BIF_BUILDER_LISTEN",
	"state":       "EMBY_BIF_BUILDER_STATE",
}

func serveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Keep at it: make the thumbnails Jellyfin fails on, upgrade Emby's BIFs on a schedule, and show how it stands on a web page",
		Long: `Runs until stopped, as a container would.

It makes Jellyfin's thumbnails all the time, as trickplay does: those Jellyfin's log says it
failed on first, then the rest Jellyfin has yet to make, unless --failed-only is given. The
list is read again every hour, and no worker waits on another. An ffmpeg that writes no
thumbnail for 10 minutes is stopped, and a video ebb failed on waits a day, then two, four and
at most a week; /failed.tsv on the page lists them all. Each video's BIF is cut from its
thumbnails as soon as they are made, unless --cut-bifs=false. Alongside, once a
day or as --every says, it runs copy --upgrade, so Emby's BIFs are Jellyfin's 640-wide
thumbnails. First it checks every set of Jellyfin's thumbnails for missing sheets, or
thumbnails well short of the video or past it, and cuts no BIF from those in place of one a
video has.

A web page on --listen shows what each is doing, with a button for each that opens what it
prints and can start one that is waiting, each video being made, what Emby and Jellyfin are
making themselves, each library's videos, BIFs and trickplays, the backlog by day and about
when it will be done, the videos that failed, the incomplete trickplays, each round and the
latest changes. The counts and rounds are kept in --state, so a restart shows them again and
keeps to the schedule.`,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true

			for name, env := range serveEnvNames {
				if err := viper.BindPFlag(name, cmd.Flags().Lookup(name)); err != nil {
					return fmt.Errorf("error binding '%s' flag: %w", name, err)
				}
				if err := viper.BindEnv(name, env); err != nil {
					return fmt.Errorf("error binding '%s' to env '%s' : %w", name, env, err)
				}
			}
			every, err := parseEvery(viper.GetString("every"))
			if err != nil {
				return fmt.Errorf("--every (%s): %w", serveEnvNames["every"], err)
			}

			return runServe(cmd, GetFlags(), serving{every: every, failedOnly: viper.GetBool("failed-only"), cutBIFs: viper.GetBool("cut-bifs"), listen: viper.GetString("listen"), state: home(viper.GetString("state"))})
		},
	}

	cmd.Flags().String("every", defaultEvery, "how often to upgrade Emby's BIFs from Jellyfin's thumbnails: day, week, a number of days or weeks (3d, 2w), or hours (12h)")
	cmd.Flags().Bool("failed-only", false, "make only the thumbnails Jellyfin's log says it failed on, not the rest Jellyfin has yet to make")
	cmd.Flags().Bool("cut-bifs", true, "cut each video's BIF as soon as ebb makes its trickplay; false leaves it to a BIF round once Jellyfin finds the trickplay")
	cmd.Flags().String("listen", defaultListen, "where to serve the page")
	cmd.Flags().String("state", defaultState, "the file the page's counts and rounds are kept in")

	return cmd
}

// parseEvery reads how often BIFs are upgraded: day, week, 3d, 2w, or a length of time Go reads, of an hour or more.
func parseEvery(s string) (time.Duration, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	day := 24 * time.Hour

	var d time.Duration
	switch {
	case s == "day" || s == "daily":
		d = day
	case s == "week" || s == "weekly":
		d = 7 * day
	case strings.HasSuffix(s, "d") || strings.HasSuffix(s, "w"):
		n, err := strconv.Atoi(s[:len(s)-1])
		if err != nil {
			return 0, fmt.Errorf("%q is not day, week, a number of days or weeks, or a length of time", s)
		}
		d = time.Duration(n) * day
		if strings.HasSuffix(s, "w") {
			d *= 7
		}
	default:
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, fmt.Errorf("%q is not day, week, a number of days or weeks, or a length of time", s)
		}
	}
	if d < time.Hour {
		return 0, fmt.Errorf("%q is less than an hour", s)
	}

	return d, nil
}

// everyWords is how often BIFs are upgraded, as the page says it: "day", "week", "3 days", "12 hours".
func everyWords(d time.Duration) string {
	day := 24 * time.Hour
	n, unit := int(d/time.Hour), "hour"
	switch {
	case d%(7*day) == 0:
		n, unit = int(d/(7*day)), "week"
	case d%day == 0:
		n, unit = int(d/day), "day"
	}
	if n == 1 {
		return unit
	}

	return fmt.Sprintf("%d %ss", n, unit)
}

// serving is how serve is set to run.
type serving struct {
	every      time.Duration
	failedOnly bool
	// cutBIFs cuts each video's BIF once its trickplay is made, rather than leave it to a BIF round after Jellyfin finds the trickplay.
	cutBIFs bool
	listen  string
	state   string
}

// server keeps at it, and serves the page saying how it stands.
type server struct {
	f   *FlagData
	set serving
	// making is how far the round making thumbnails has got, and copying the round upgrading BIFs: the two go side by side.
	making, copying *live

	mu    sync.Mutex
	state pageState
	// next is when the next round of each kind is due.
	nextCopy, nextCheck time.Time

	// activity is what Jellyfin's log said it was doing, read when the page was last drawn, at most once a minute, and embyActivity what Emby's
	// said, read by embyLog.
	activityMu   sync.Mutex
	activity     jellyfin.Activity
	embyActivity emby.Activity
	embyLog      *emby.Log
	activityRead time.Time

	// unfound is the sets ebb made of videos Jellyfin had none of, by item ID, that Jellyfin has yet to find, as read from the record up to
	// recordRead. fresh is how many such sets have been made since serve began, films and episodes among them in freshFilms, and freshAt and
	// freshFilmsAt what they were when the waiting videos were last counted, under mu.
	unfound               map[string]bool
	recordRead            int64
	fresh, freshFilms     atomic.Int64
	freshAt, freshFilmsAt int64
	// made is when ebb last made a set of each video's thumbnails, by item ID, kept while Jellyfin has yet to find it or for a week, to tell when
	// Jellyfin makes one again itself. Only refill reads and changes it.
	made map[string]time.Time

	// cutting is held while a trickplay's BIF is cut, and taken whole by the BIF round while it reads the folders. While a BIF round is under
	// way, rounding, cuts is the BIFs cut, put back on its counts once those are read, under mu.
	cutting  sync.RWMutex
	rounding bool
	cuts     []bifCut
}

// servers is what Emby's and Jellyfin's logs say each is doing of its own, read again when the last read is a minute old. A log that cannot be
// read says nothing: the page goes on without it.
func (sv *server) servers(now time.Time) (embyNow emby.Activity, jellyfinNow jellyfin.Activity) {
	sv.activityMu.Lock()
	defer sv.activityMu.Unlock()

	if now.Sub(sv.activityRead) < time.Minute {
		return sv.embyActivity, sv.activity
	}
	sv.activityRead = now

	if sv.f.JellyfinDB != "" {
		a, err := jellyfin.Lately(jellyfin.LogFolder(home(sv.f.JellyfinDB)), now)
		if err != nil {
			clog.Log.Debugf("reading Jellyfin's log: %v", err)
		}
		sv.activity = a
	}
	if sv.f.EmbyDB != "" {
		if sv.embyLog == nil {
			sv.embyLog = emby.NewLog(emby.LogFolder(home(sv.f.EmbyDB)))
		}
		a, err := sv.embyLog.Lately(now)
		if err != nil {
			clog.Log.Debugf("reading Emby's log: %v", err)
		}
		sv.embyActivity = a
	}

	return sv.embyActivity, sv.activity
}

// newServer is a server set to run, with nothing done yet.
func newServer(f *FlagData, set serving) *server {
	sv := &server{f: f, set: set, unfound: map[string]bool{}, made: map[string]time.Time{}}
	sv.making = &live{sv: sv, kind: failedTrickplay, log: &output{}, wake: make(chan struct{}, 1)}
	sv.copying = &live{sv: sv, kind: failedBIF, log: &output{}, wake: make(chan struct{}, 1)}

	return sv
}

// live is how far the run under way in one of the two loops has got, for the page to show while it goes. A nil one counts nothing.
type live struct {
	mu                   sync.Mutex
	what                 string
	since                time.Time
	ended, total, failed int
	// work is the videos being made now, and samples how much was done at moments in the last hour, for the pace.
	work    []*underWay
	samples []sample

	// sv is told of each video the run fails on or makes, as kind, so the page lists those still failing.
	sv   *server
	kind string
	// log is what the loop's runs have printed lately, for the page's window on the task, and wake starts its next round now, from the page.
	log  *output
	wake chan struct{}
}

// now is what the loop is doing, as the page says it, with when its next round is due, how many it gets through an hour and how long the rest will
// take at that pace.
func (l *live) now(name string, next time.Time) pageNow {
	l.mu.Lock()
	defer l.mu.Unlock()

	n := pageNow{Name: name, What: l.what, Since: l.since, Next: next, Ended: l.ended, Total: l.total, Failed: l.failed}
	n.PerHour, n.Left = l.pace(time.Now())

	return n
}

// sample is how much of a run was done at a moment.
type sample struct {
	at   time.Time
	done float64
}

// pace is how many of the run's videos are done an hour, over the last hour or the run so far when it is younger, and how long the rest will take
// at that pace. Each video being made counts for the part of it done, so the pace moves as they go, not only as each ends. It is held, l.mu.
func (l *live) pace(now time.Time) (perHour float64, left time.Duration) {
	done := float64(l.ended)
	for _, u := range l.work {
		if u.of > 0 {
			done += min(float64(u.pictures.Load())/float64(u.of), 0.99)
		}
	}

	if len(l.samples) == 0 || now.Sub(l.samples[len(l.samples)-1].at) >= 30*time.Second {
		l.samples = append(l.samples, sample{now, done})
	}
	for len(l.samples) > 1 && now.Sub(l.samples[0].at) > time.Hour {
		l.samples = l.samples[1:]
	}

	// the page may have gone unread a while, so the last hour's pace is taken only when the samples span enough of it
	from := sample{at: l.since}
	if first := l.samples[0]; now.Sub(l.since) > time.Hour && now.Sub(first.at) >= 10*time.Minute {
		from = first
	}
	took := now.Sub(from.at)
	if took < 10*time.Second || done <= from.done || l.since.IsZero() {
		return 0, 0
	}

	perHour = (done - from.done) / took.Hours()
	if rest := float64(l.total) - done; rest > 0 {
		left = time.Duration(rest / perHour * float64(time.Hour))
	}

	return perHour, left
}

// fail notes a video the run failed on, for the page to list.
func (l *live) fail(video string, err error) {
	if l == nil || l.sv == nil {
		return
	}
	l.sv.noteFailure(l.kind, video, err)
}

// made notes a video the run made, so it is no longer listed as failing.
func (l *live) made(video string) {
	if l == nil || l.sv == nil {
		return
	}
	l.sv.noteMade(l.kind, video)
}

// fresh notes a set made of a video Jellyfin had none of, a film or episode or not, which Jellyfin's database counts only once Jellyfin finds it.
func (l *live) fresh(film bool) {
	if l == nil || l.sv == nil {
		return
	}
	l.sv.fresh.Add(1)
	if film {
		l.sv.freshFilms.Add(1)
	}
}

// start says a new run has begun.
func (l *live) start(what string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.what, l.since, l.ended, l.total, l.failed, l.samples = what, time.Now(), 0, 0, 0, nil
	// a round is under way, so a click to start one that came as it began is spent
	if what != waiting {
		select {
		case <-l.wake:
		default:
		}
	}
}

// runNow starts the loop's next round now, when it is waiting for it, and says whether it did: one at work already is left to it.
func (l *live) runNow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.what != waiting {
		return false
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}

	return true
}

// count says how many of the run's videos are done, of how many, and how many of them failed.
func (l *live) count(ended, total, failed int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.ended, l.total, l.failed = ended, total, failed
}

// underWay is a video being made: which, since when, and how many of about how many thumbnails ffmpeg has written.
type underWay struct {
	video    string
	since    time.Time
	of       int
	pictures atomic.Int64
}

// set says how many thumbnails ffmpeg has written. A nil one counts nothing.
func (u *underWay) set(pictures int) {
	if u != nil {
		u.pictures.Store(int64(pictures))
	}
}

// begin notes a video being made, of about so many thumbnails, for the page to show until end.
func (l *live) begin(video string, of int) *underWay {
	if l == nil {
		return nil
	}
	u := &underWay{video: video, since: time.Now(), of: of}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.work = append(l.work, u)

	return u
}

// end notes a video is no longer being made.
func (l *live) end(u *underWay) {
	if l == nil || u == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.work = slices.DeleteFunc(l.work, func(w *underWay) bool { return w == u })
}

// underWay is the videos being made now, as the page shows them, the longest going first.
func (l *live) underWay() []pageWork {
	l.mu.Lock()
	defer l.mu.Unlock()

	work := make([]pageWork, 0, len(l.work))
	for _, u := range l.work {
		work = append(work, pageWork{Video: u.video, Since: u.since, Pictures: int(u.pictures.Load()), Of: u.of})
	}
	slices.SortFunc(work, func(a, b pageWork) int { return a.Since.Compare(b.Since) })

	return work
}

// pageWork is a video being made, as the page lists it.
type pageWork struct {
	Video        string
	Since        time.Time
	Pictures, Of int
}

// Name is the video's file name.
func (w pageWork) Name() string { return filepath.Base(w.Video) }

// Percent is how far ffmpeg has got through the video, as a whole number of percent.
func (w pageWork) Percent() int {
	if w.Of <= 0 {
		return 0
	}

	return min(100, w.Pictures*100/w.Of)
}

// pageState is what the page shows, and the state file keeps.
type pageState struct {
	// LastCopy is when Emby's BIFs were last upgraded, and Counts what there was as that began. Jellyfin is Jellyfin's thumbnails as its
	// database has them, read every hour.
	LastCopy time.Time     `json:"last_copy"`
	Counts   *pageCounts   `json:"counts,omitempty"`
	Jellyfin *pageJellyfin `json:"jellyfin,omitempty"`
	// Waiting is how many videos Jellyfin has no thumbnails of, as the last round making them found, less Unfound, those ebb has made that Jellyfin
	// has yet to find; History is the last such count of each day, and Hourly every count of the last six months. Films is how many films and
	// episodes Jellyfin's database has none of, and UnfoundFilms ebb's of those.
	Waiting      int         `json:"waiting"`
	Unfound      int         `json:"unfound"`
	Films        int         `json:"films"`
	UnfoundFilms int         `json:"unfound_films"`
	History      []pagePoint `json:"history"`
	Hourly       []pageHour  `json:"hourly,omitempty"`
	// Rounds is the latest rounds, and Failures the videos they failed on, one each, newest first.
	Rounds   []pageRound   `json:"rounds"`
	Failures []pageFailure `json:"failures"`
	// Remade is the latest of ebb's sets that Jellyfin's log says it then began making again itself, newest first, RemadeCount how many there have
	// been, and RemadeSince when ebb began looking. Each is ebb's work, or a BIF's write, prompting Jellyfin to do it over.
	Remade      []pageRemade `json:"remade,omitempty"`
	RemadeCount int          `json:"remade_count,omitempty"`
	RemadeSince time.Time    `json:"remade_since"`
}

// pageRemade is a set ebb made that Jellyfin began making again itself: whose, its item ID, when ebb made it and when Jellyfin began.
type pageRemade struct {
	Video    string    `json:"video"`
	ID       string    `json:"id"`
	Ebb      time.Time `json:"ebb"`
	Jellyfin time.Time `json:"jellyfin"`
}

// Name is the video's file name.
func (r pageRemade) Name() string { return filepath.Base(r.Video) }

// pageJellyfin is how many videos Jellyfin has thumbnails of, trailers and extras included, by the widest of each video's, and when that was read.
type pageJellyfin struct {
	Videos int         `json:"videos"`
	Widths []pageCount `json:"widths"`
	When   time.Time   `json:"when"`
}

// pagePoint is how many videos Jellyfin had no thumbnails of at the end of a day.
type pagePoint struct {
	Day     string `json:"day"`
	Waiting int    `json:"waiting"`
}

// pageHour is how many videos Jellyfin had no thumbnails of at one of the hourly reads.
type pageHour struct {
	At      time.Time `json:"at"`
	Waiting int       `json:"waiting"`
}

// pageFailure is a video a round failed on, how often and when it first and last did, and why the last time.
type pageFailure struct {
	What  string    `json:"what"`
	Video string    `json:"video"`
	Err   string    `json:"err"`
	Times int       `json:"times"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// Name is the video's file name.
func (f pageFailure) Name() string { return filepath.Base(f.Video) }

// Retry is when a video ebb failed to make a trickplay of is tried again: a day after it last failed, then two, then four, and at most a week, so
// one that never works costs little.
func (f pageFailure) Retry() time.Time {
	return f.Last.Add(min(retryAfter<<min(max(f.Times-1, 0), 3), retryMost))
}

// Next is when it is tried again, as the page says it. A BIF is tried again at the next round upgrading them.
func (f pageFailure) Next() string {
	switch retry := f.Retry(); {
	case f.What != failedTrickplay:
		return "next BIF round"
	case !retry.After(time.Now()):
		return "due"
	default:
		return shortWhen(retry)
	}
}

// pageNow is what one of the two loops is doing, as the page's Now card says it.
type pageNow struct {
	Name, What           string
	Since, Next          time.Time
	Ended, Total, Failed int
	// PerHour is how many it gets through an hour lately, and Left about how long the rest will take at that pace: 0 until there is a pace.
	PerHour float64
	Left    time.Duration
}

// Waiting is whether the loop is waiting for its next round.
func (n pageNow) Waiting() bool { return n.What == waiting }

// pageCounts is each library's videos and BIFs, the BIFs by width, and Jellyfin's thumbnails by width.
type pageCounts struct {
	Libraries      []pageLibrary `json:"libraries"`
	Total          pageLibrary   `json:"total"`
	BIFs           int           `json:"bifs"`
	Widths         []pageCount   `json:"widths"`
	JellyfinVideos int           `json:"jellyfin_videos"`
	JellyfinWidths []pageCount   `json:"jellyfin_widths"`
	// Size is how wide the pictures are wanted, --size: thumbnails narrower than it and the video both could be made again wider.
	Size int `json:"size"`
	// Films is how many films and episodes Jellyfin's database had none of as these were counted, from which the page moves the thumbnails on as
	// they are made. Counts kept by an older ebb lack it.
	Films int `json:"films"`
	// Sets is how many of Jellyfin's sets of thumbnails were checked. Broken, Short and Long are how many were missing sheets, fell well short of
	// their video or ran well past it, and Bad is the first of them. Held is how many videos kept their BIF, or had none made, as theirs were.
	Sets   int       `json:"sets"`
	Held   int       `json:"held"`
	Broken int       `json:"broken"`
	Short  int       `json:"short"`
	Long   int       `json:"long"`
	Bad    []pageSet `json:"bad"`
}

// Incomplete is how many of Jellyfin's sets of thumbnails were found wrong.
func (c pageCounts) Incomplete() int { return c.Broken + c.Short + c.Long }

// bifCut is a BIF cut as its trickplay was made, as the page's counts take it: when, in which library, what the BIF round would have done before,
// the widths of the BIFs it had, 0 for one that could not be read, how wide the new one is, and how wide one could be.
type bifCut struct {
	At      time.Time
	Library string
	Was     plan.Action
	Had     []int
	Width   int
	Wide    int
}

// withCut is the counts moved on by a BIF cut as its trickplay was made. The page reads the counts it was handed without the lock, so they are
// copied rather than changed.
func (c pageCounts) withCut(cut bifCut) *pageCounts {
	widest := 0
	for _, w := range cut.Had {
		widest = max(widest, w)
	}
	narrow := func(w int) int {
		if w > 0 && w < cut.Wide-1 {
			return 1
		}

		return 0
	}

	line := func(l *pageLibrary) {
		if len(cut.Had) == 0 {
			l.With, l.Without = l.With+1, max(0, l.Without-1)
		}
		l.Narrow = max(0, l.Narrow+narrow(cut.Width)-narrow(widest))
		switch cut.Was {
		case plan.Make:
			l.ToCopy = max(0, l.ToCopy-1)
		case plan.Upgrade:
			l.ToUpgrade = max(0, l.ToUpgrade-1)
		case plan.Leave, plan.Remake:
		}
	}

	moved := c
	moved.Libraries = slices.Clone(c.Libraries)
	for i := range moved.Libraries {
		if moved.Libraries[i].Name == cut.Library {
			line(&moved.Libraries[i])
		}
	}
	line(&moved.Total)

	moved.BIFs += 1 - len(cut.Had)
	moved.Widths = slices.Clone(c.Widths)
	for _, w := range cut.Had {
		if w > 0 {
			moved.Widths = movedWidth(moved.Widths, w, -1, w >= c.Size)
		}
	}
	moved.Widths = movedWidth(moved.Widths, cut.Width, 1, cut.Width >= c.Size)

	return &moved
}

// movedWidth is the counts of BIFs by width with by more of this one, counted among the rarer widths when they hold it. A width none are left at
// goes, and the most common still come first.
func movedWidth(widths []pageCount, width, by int, good bool) []pageCount {
	name := strconv.Itoa(width)
	switch i, rest := slices.IndexFunc(widths, func(c pageCount) bool { return c.Others == 0 && c.Name == name }), slices.IndexFunc(widths, func(c pageCount) bool { return c.Others > 0 }); {
	case i >= 0:
		widths[i].N += by
	case rest >= 0:
		widths[rest].N += by
		widths[rest].Good = widths[rest].Good && good
	case by > 0:
		widths = append(widths, pageCount{Name: name, N: by, Good: good})
	}

	widths = slices.DeleteFunc(widths, func(c pageCount) bool { return c.Others == 0 && c.N <= 0 })
	slices.SortStableFunc(widths, func(a, b pageCount) int {
		if (a.Others > 0) != (b.Others > 0) {
			return cmp.Compare(a.Others, b.Others)
		}

		return cmp.Or(b.N-a.N, cmp.Compare(a.Name, b.Name))
	})

	return widths
}

// pageSet is a set of Jellyfin's thumbnails found wrong: whose, how wide, what is wrong and why.
type pageSet struct {
	Video string `json:"video"`
	Width int    `json:"width"`
	Kind  string `json:"kind"`
	Why   string `json:"why"`
}

// Name is the video's file name.
func (s pageSet) Name() string { return filepath.Base(s.Video) }

// pageLibrary is a library's line of the table, as scan counts it.
type pageLibrary struct {
	Name      string `json:"name"`
	Films     int    `json:"films"`
	Shows     int    `json:"shows"`
	Episodes  int    `json:"episodes"`
	Extras    int    `json:"extras"`
	With      int    `json:"with"`
	Without   int    `json:"without"`
	Gone      int    `json:"gone"`
	Jellyfin  int    `json:"jellyfin"`
	ToCopy    int    `json:"to_copy"`
	ToUpgrade int    `json:"to_upgrade"`
	// Narrow is the videos whose BIF could be cut again wider, when NarrowCounted: counts kept by an older ebb lack it until the next round.
	// JellyfinFound is the videos found that Jellyfin has thumbnails of, and JellyfinNarrow those of them that could be made again wider.
	Narrow         int  `json:"narrow"`
	NarrowCounted  bool `json:"narrow_counted"`
	JellyfinFound  int  `json:"jellyfin_found"`
	JellyfinNarrow int  `json:"jellyfin_narrow"`
}

// JellyfinWide is the videos found whose thumbnails are as wide as they can be.
func (l pageLibrary) JellyfinWide() int { return l.JellyfinFound - l.JellyfinNarrow }

// Found is the videos found, each of which should have a BIF and Jellyfin's thumbnails.
func (l pageLibrary) Found() int { return l.With + l.Without }

// NoThumbnails is the videos found that Jellyfin has no thumbnails of yet.
func (l pageLibrary) NoThumbnails() int { return l.Found() - l.JellyfinFound }

// pageCount is how many there are of one width, and whether that is as wide as ebb makes them.
type pageCount struct {
	Name string `json:"name"`
	N    int    `json:"n"`
	Good bool   `json:"good"`

	// Others is how many widths are folded into this one, when it stands for all the rarer ones.
	Others int `json:"others,omitempty"`
}

// pageRound is one round: making Jellyfin's thumbnails, or upgrading Emby's BIFs.
type pageRound struct {
	What  string    `json:"what"`
	Began time.Time `json:"began"`
	Ended time.Time `json:"ended"`
	// Made is the sets of thumbnails or BIFs made, Replaced the BIFs upgraded or cut again, Removed the old BIFs those replaced.
	Made     int `json:"made"`
	Replaced int `json:"replaced"`
	Removed  int `json:"removed"`
	Failed   int `json:"failed"`
	// Mended is how many of the sets made Jellyfin's log says it failed on, and Wider how many are wider than Jellyfin's of the same video. BIFs is
	// how many BIFs were cut from the sets as they were made.
	Mended int    `json:"mended"`
	Wider  int    `json:"wider"`
	BIFs   int    `json:"bifs,omitempty"`
	Err    string `json:"err,omitempty"`
	// Stopped is a round cut short, as when ebb is restarted, which says nothing of how fast ebb makes them.
	Stopped bool `json:"stopped,omitempty"`
}

// The kinds of round, as the page names them.
const (
	roundTrickplays = "Jellyfin's trickplays"
	roundFailures   = "Jellyfin's failures"
	roundBIFs       = "Emby's BIFs"
)

// oldNames is what an older ebb called the rounds and failures it kept, and what they are called now.
var oldNames = map[string]string{"Jellyfin's thumbnails": roundTrickplays, "thumbnails": failedTrickplay}

// runServe keeps at it until stopped, serving the page as it goes.
func runServe(cmd *cobra.Command, f *FlagData, set serving) error {
	if err := f.check(); err != nil {
		return err
	}
	if err := need(map[string]string{embyDBSetting: f.EmbyDB, jellyfinDBSetting: f.JellyfinDB, trickplaySetting: f.Trickplay}); err != nil {
		return err
	}

	signalled, stop := signals(cmd)
	defer stop()
	ctx, cancel := context.WithCancel(signalled)
	defer cancel()

	sv := newServer(f, set)
	if err := sv.load(); err != nil {
		return fmt.Errorf("--state (%s): %w", serveEnvNames["state"], err)
	}
	sv.nextCopy = sv.state.LastCopy.Add(set.every)

	page := &http.Server{Addr: set.listen, Handler: sv.routes(), ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- page.ListenAndServe() }()
	defer func() {
		shut, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = page.Shutdown(shut)
	}()

	out := cmd.ErrOrStderr()
	say(out, paint(quiet, "the page is on "), paint(mark, set.listen))

	// the two loops go side by side; once stopped, the rounds under way are let finish putting away what they were writing
	// each loop's lines go to the page's window on it too
	var loops sync.WaitGroup
	loops.Go(func() { sv.sheetsLoop(ctx, taskWriter{out: out, log: sv.making.log}) })
	loops.Go(func() { sv.copyLoop(ctx, taskWriter{out: out, log: sv.copying.log}) })

	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
		err = fmt.Errorf("--listen (%s): %w", serveEnvNames["listen"], err)
		cancel()
	}
	loops.Wait()

	return err
}

// sheetsLoop makes Jellyfin's thumbnails until ctx ends. When it cannot start, as when Jellyfin's database cannot be read, it says so and tries
// again an hour on.
func (sv *server) sheetsLoop(ctx context.Context, out io.Writer) {
	for ctx.Err() == nil {
		began := time.Now()
		err := sv.makeAll(ctx, out)
		if ctx.Err() != nil {
			return
		}
		sv.ended(out, pageRound{What: sv.sheetsName(), Began: began}, err)

		until := time.Now().Add(checkEvery)
		sv.mu.Lock()
		sv.nextCheck = until
		sv.mu.Unlock()
		sv.making.start(waiting)
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(until)):
		case <-sv.making.wake:
			say(out, paint(quiet, "started from the page"))
		}
	}
}

// makeAll keeps every build worker making thumbnails, those Jellyfin failed on first, until ctx ends: no worker waits on another. The videos are
// read again every hour, and each hour's work is a round on the page. It returns only when it cannot start.
func (sv *server) makeAll(ctx context.Context, out io.Writer) error {
	m, done, err := newMaker(ctx, sv.f, false)
	if err != nil {
		return err
	}
	defer done()

	if sv.set.cutBIFs {
		a, closeEmby, err := newAsMade(ctx, sv.f, m.rec, &sv.cutting, sv.bifAsMade)
		if err != nil {
			return err
		}
		defer closeEmby()
		m.bifs = a
	}

	q := newQueue()
	if err := sv.refill(ctx, out, m, q); err != nil {
		return err
	}

	what := "making"
	if sv.set.failedOnly {
		what = "making those Jellyfin failed on"
	}
	sv.making.start(what)
	t := newSheetsTally()
	var working sync.WaitGroup
	working.Go(func() { m.run(withLive(ctx, sv.making), t, q, sv.f.BuildWorkers, 0, false) })

	var last sheetsTotals
	for ctx.Err() == nil {
		r := pageRound{What: sv.sheetsName(), Began: time.Now()}
		until := r.Began.Add(checkEvery)
		sv.mu.Lock()
		sv.nextCheck = until
		sv.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(until)):
		}

		now := t.totals()
		r.Made, r.Failed, r.Mended, r.Wider, r.BIFs, r.Stopped = now.made-last.made, now.failed-last.failed, now.mended-last.mended, now.wider-last.wider, now.bifs-last.bifs, ctx.Err() != nil
		last = now
		// an hour that made nothing is not worth a line of its own
		if r.Made+r.Failed > 0 {
			sv.ended(out, r, nil)
		}
		if ctx.Err() != nil {
			break
		}

		if err := sv.refill(ctx, out, m, q); err != nil && ctx.Err() == nil {
			sv.ended(out, pageRound{What: sv.sheetsName(), Began: time.Now()}, fmt.Errorf("reading the videos again, so going on with those read before: %w", err))
		}
	}
	working.Wait()

	return nil
}

// refill reads the videos to make again and hands them to the queue, leaving out those ebb failed on in the last day, which are tried again once a
// day has passed rather than first every hour. It notes how many Jellyfin has none of, for the page's count and its history.
func (sv *server) refill(ctx context.Context, out io.Writer, m maker, q *queue) error {
	found, err := m.videos(ctx, out, sv.set.failedOnly)
	if err != nil {
		return err
	}

	// what Jellyfin has goes on the page at once, without waiting for the BIFs to be counted
	jw := map[string]int{}
	have := 0
	for width, n := range found.widths {
		jw[strconv.Itoa(width)] = n
		have += n
	}

	// the sets ebb has made are left out of those waiting, though Jellyfin counts them only once it finds them
	var unfound, unfoundFilms, films int
	fresh, freshFilms := sv.fresh.Load(), sv.freshFilms.Load()
	if !sv.set.failedOnly {
		unfound, unfoundFilms, films = sv.notFound(found.videos)
	}

	sv.mu.Lock()
	recent := lately(sv.state.Failures, time.Now())
	sv.state.Jellyfin = &pageJellyfin{Videos: have, Widths: sv.widths(jw), When: time.Now()}
	if !sv.set.failedOnly {
		sv.state.Waiting, sv.state.Unfound, sv.state.Films, sv.state.UnfoundFilms = found.waiting-unfound, unfound, films, unfoundFilms
		sv.state.Counts = fromNow(sv.state.Counts, films)
		now := time.Now()
		sv.state.History = daily(sv.state.History, now, sv.state.Waiting)
		sv.state.Hourly = hourly(sv.state.Hourly, now, sv.state.Waiting)
		sv.freshAt, sv.freshFilmsAt = fresh, freshFilms
	}
	sv.mu.Unlock()
	sv.lookForRemade(time.Now())
	sv.keep()

	q.fill(slices.DeleteFunc(found.videos, func(v jellyfin.Video) bool { return recent[v.Path] }), found.failed)

	return nil
}

// notFound counts the sets ebb made of videos still waiting, which Jellyfin has yet to find: in all and of films and episodes, with how many films
// and episodes are waiting. Those no longer waiting were found, and are forgotten. Only refill calls it, one at a time.
func (sv *server) notFound(videos []jellyfin.Video) (unfound, unfoundFilms, films int) {
	sv.readRecord()

	// each waiting video by ID, and whether it is a film or episode
	waiting := map[string]bool{}
	for _, v := range videos {
		if len(v.Thumbnails) > 0 {
			continue
		}
		film := v.Type == "Movie" || v.Type == "Episode"
		waiting[strings.ToLower(v.ID)] = film
		if film {
			films++
		}
	}

	for id := range sv.unfound {
		film, ok := waiting[id]
		if !ok {
			delete(sv.unfound, id)

			continue
		}
		unfound++
		if film {
			unfoundFilms++
		}
	}

	return unfound, unfoundFilms, films
}

// readRecord reads the record on from where it was last read, noting each set ebb made of a video Jellyfin had none of by its video's ID, which
// names the set's folder. A line still being written is read the next time.
func (sv *server) readRecord() {
	if sv.f.Record == "" {
		return
	}
	f, err := os.Open(home(sv.f.Record))
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	// a smaller record is a new one in its place
	if info, err := f.Stat(); err != nil || info.Size() < sv.recordRead {
		sv.recordRead = 0
	}
	if _, err := f.Seek(sv.recordRead, io.SeekStart); err != nil {
		return
	}

	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		sv.recordRead += int64(len(line))

		parts := strings.SplitN(strings.TrimSuffix(line, "\n"), "\t", 4)
		if len(parts) < 4 || parts[1] != "made" {
			continue
		}
		id := strings.ToLower(filepath.Base(filepath.Dir(parts[2])))
		if strings.HasPrefix(parts[3], noThumbnailsOf) {
			sv.unfound[id] = true
		}
		if at, err := time.Parse(time.RFC3339, parts[0]); err == nil {
			sv.made[id] = at
		}
	}
}

// remadeAfter is how long a set Jellyfin has found is watched for Jellyfin making it again, and keptRemade how many of those the page keeps.
const (
	remadeAfter = 7 * 24 * time.Hour
	keptRemade  = 100
)

// lookForRemade notes the sets ebb made that Jellyfin's log says it began making again afterwards, each once, then forgets those Jellyfin has
// found that ebb made over a week ago. A log that cannot be read is passed over until the next hour. Only refill calls it, after notFound.
func (sv *server) lookForRemade(now time.Time) {
	sv.readRecord()

	sv.mu.Lock()
	if sv.state.RemadeSince.IsZero() {
		sv.state.RemadeSince = now
	}
	sv.mu.Unlock()

	begun, err := jellyfin.Begun(jellyfin.LogFolder(home(sv.f.JellyfinDB)))
	if err != nil {
		clog.Log.Debugf("reading Jellyfin's log for the sets it made again: %v", err)

		return
	}

	var found []pageRemade
	for id, start := range begun {
		if made, ok := sv.made[strings.ToLower(id)]; ok && made.Before(start.At) {
			found = append(found, pageRemade{Video: start.Path, ID: id, Ebb: made, Jellyfin: start.At})
		}
	}
	slices.SortFunc(found, func(a, b pageRemade) int { return b.Jellyfin.Compare(a.Jellyfin) })

	sv.mu.Lock()
	for _, r := range found {
		if slices.ContainsFunc(sv.state.Remade, func(o pageRemade) bool { return o.ID == r.ID && o.Jellyfin.Equal(r.Jellyfin) }) {
			continue
		}
		sv.state.RemadeCount++
		sv.state.Remade = append(sv.state.Remade, r)
	}
	slices.SortFunc(sv.state.Remade, func(a, b pageRemade) int { return b.Jellyfin.Compare(a.Jellyfin) })
	sv.state.Remade = sv.state.Remade[:min(len(sv.state.Remade), keptRemade)]
	sv.mu.Unlock()

	maps.DeleteFunc(sv.made, func(id string, at time.Time) bool { return !sv.unfound[id] && now.Sub(at) > remadeAfter })
}

// RemadeDay is how many of ebb's sets Jellyfin began making again in the last day.
func (s pageState) RemadeDay() int {
	n := 0
	for _, r := range s.Remade {
		if time.Since(r.Jellyfin) <= 24*time.Hour {
			n++
		}
	}

	return n
}

// lately is the videos ebb failed to make a trickplay of that are not yet due another try, by path.
func lately(failures []pageFailure, now time.Time) map[string]bool {
	recent := map[string]bool{}
	for _, f := range failures {
		if f.What == failedTrickplay && now.Before(f.Retry()) {
			recent[f.Video] = true
		}
	}

	return recent
}

// queue is the videos serve makes thumbnails of, which the workers take one at a time. It is filled again every hour: a video being made is not
// taken twice, nor one made or left already, and once all are taken the workers wait for the next filling.
type queue struct {
	mu     sync.Mutex
	videos []jellyfin.Video
	at     int
	// failed is those Jellyfin's log says it failed on, busy those being made and finished those made or left, each by ID.
	failed, busy, finished map[string]bool
	// fresh is closed when the queue is filled again.
	fresh chan struct{}
}

// newQueue is an empty queue.
func newQueue() *queue {
	return &queue{busy: map[string]bool{}, finished: map[string]bool{}, fresh: make(chan struct{})}
}

// fill puts these videos in the queue in place of those not yet taken, and wakes the workers waiting for more.
func (q *queue) fill(videos []jellyfin.Video, failed map[string]bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.videos, q.at, q.failed = videos, 0, failed
	close(q.fresh)
	q.fresh = make(chan struct{})
}

func (q *queue) next(ctx context.Context) (jellyfin.Video, bool) {
	for {
		q.mu.Lock()
		for q.at < len(q.videos) {
			v := q.videos[q.at]
			q.at++
			if q.busy[v.ID] || q.finished[v.ID] {
				continue
			}
			q.busy[v.ID] = true
			q.mu.Unlock()

			return v, true
		}
		fresh := q.fresh
		q.mu.Unlock()

		select {
		case <-ctx.Done():
			return jellyfin.Video{}, false
		case <-fresh:
		}
	}
}

func (q *queue) done(v jellyfin.Video, failed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	delete(q.busy, v.ID)
	if !failed {
		q.finished[v.ID] = true
	}
}

func (q *queue) size() int {
	q.mu.Lock()
	defer q.mu.Unlock()

	return len(q.videos)
}

func (q *queue) jellyfinFailed(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	return q.failed[id]
}

// copyLoop upgrades Emby's BIFs each time they are due, until ctx ends.
func (sv *server) copyLoop(ctx context.Context, out io.Writer) {
	for ctx.Err() == nil {
		sv.mu.Lock()
		next := sv.nextCopy
		sv.mu.Unlock()

		sv.copying.start(waiting)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		case <-sv.copying.wake:
			say(out, paint(quiet, "started from the page"))
		}

		sv.copyRound(ctx, out)
	}
}

// copyRound upgrades Emby's BIFs from Jellyfin's thumbnails, as copy --upgrade does, and counts what there is once done.
func (sv *server) copyRound(ctx context.Context, out io.Writer) {
	// the next is due a week after this one began, which the page says while this one runs: before the first ends there is no last to count from
	r := pageRound{What: roundBIFs, Began: time.Now()}
	sv.mu.Lock()
	sv.nextCopy = r.Began.Add(sv.set.every)
	sv.rounding, sv.cuts = true, nil
	sv.mu.Unlock()
	sv.copying.start("upgrading")

	// the counts as read are shown at once, and those once done replace them
	counted := func(c *tallies) {
		sv.mu.Lock()
		sv.countsRead(c)
		sv.mu.Unlock()
		sv.keep()
	}
	t, counts, err := copyBIFs(withLive(ctx, sv.copying), sv.f, out, copyRun{upgrade: true, count: true, sets: true, counted: counted, hold: &sv.cutting})
	r.Stopped = ctx.Err() != nil
	if t != nil {
		r.Made, r.Replaced, r.Removed, r.Failed = t.done[plan.Make], t.done[plan.Upgrade]+t.done[plan.Remake], t.removed, t.failed
	}

	sv.mu.Lock()
	if counts != nil {
		sv.countsRead(counts)
	}
	sv.rounding, sv.cuts = false, nil
	if err == nil && ctx.Err() == nil {
		sv.state.LastCopy = r.Began
	}
	// a round that could not start is tried again at the next hour, not the next day
	if err != nil && ctx.Err() == nil {
		sv.nextCopy = time.Now().Add(checkEvery)
	}
	sv.mu.Unlock()

	sv.ended(out, r, err)
}

// countsRead puts the counts the BIF round read on the page, with the BIFs cut since that read put back on them: those cut before it are in it.
// mu is held.
func (sv *server) countsRead(c *tallies) {
	counts := sv.pageCounts(c)
	counts.Films = sv.state.Films

	sv.cuts = slices.DeleteFunc(sv.cuts, func(cut bifCut) bool { return !cut.At.After(c.read) })
	for _, cut := range sv.cuts {
		counts = counts.withCut(cut)
	}
	sv.state.Counts = counts
}

// bifAsMade notes a BIF cut as its trickplay was made, or that failed, on the page: the counts move on, and a failure is listed until one is cut.
func (sv *server) bifAsMade(video string, cut *bifCut, err error) {
	if err != nil {
		sv.noteFailure(failedBIF, video, err)
	} else {
		sv.noteMade(failedBIF, video)
	}
	if cut == nil {
		return
	}

	sv.mu.Lock()
	if sv.state.Counts != nil {
		sv.state.Counts = sv.state.Counts.withCut(*cut)
	}
	if sv.rounding {
		sv.cuts = append(sv.cuts, *cut)
	}
	sv.mu.Unlock()
	sv.keep()
}

// sheetsName is what the page calls a round making thumbnails: of the failures alone with --failed-only.
func (sv *server) sheetsName() string {
	if sv.set.failedOnly {
		return roundFailures
	}

	return roundTrickplays
}

// daily is the daily counts with today's set to n: the last count of each day is kept, for a year.
func daily(history []pagePoint, now time.Time, n int) []pagePoint {
	day := now.Local().Format(time.DateOnly)
	if len(history) > 0 && history[len(history)-1].Day == day {
		history = slices.Clone(history)
		history[len(history)-1].Waiting = n

		return history
	}
	history = append(slices.Clip(history), pagePoint{Day: day, Waiting: n})

	return history[max(0, len(history)-keptDays):]
}

// hourly is the hourly counts with n added at now, for the last six months. A count within half an hour of the one before, as after a restart, takes
// its place.
func hourly(hours []pageHour, now time.Time, n int) []pageHour {
	if k := len(hours); k > 0 && now.Sub(hours[k-1].At) < 30*time.Minute {
		hours = slices.Clone(hours)
		hours[k-1] = pageHour{At: now, Waiting: n}

		return hours
	}

	hours = append(slices.Clip(hours), pageHour{At: now, Waiting: n})
	for len(hours) > 0 && now.Sub(hours[0].At) > keptHourly {
		hours = hours[1:]
	}

	return hours
}

// ended adds a round to those the page shows, says why it failed when it did, and keeps the state.
func (sv *server) ended(out io.Writer, r pageRound, err error) {
	r.Ended = time.Now()
	if err != nil && !errors.Is(err, context.Canceled) {
		r.Err = err.Error()
		say(out, paint(bad, r.What+" failed: "+r.Err))
	}

	sv.mu.Lock()
	sv.state.Rounds = append([]pageRound{r}, sv.state.Rounds...)
	sv.state.Rounds = sv.state.Rounds[:min(len(sv.state.Rounds), keptRounds)]
	sv.mu.Unlock()

	sv.keep()
}

// keep writes the state file, and says when it could not.
func (sv *server) keep() {
	if err := sv.save(); err != nil {
		clog.Log.Errorf("keeping the page's counts in %s: %v", sv.set.state, err)
	}
}

// noteFailure lists a video a round failed on, first among the failures, with how often it has failed and why this time.
func (sv *server) noteFailure(what, video string, err error) {
	// the video is named beside it already
	why := strings.ReplaceAll(err.Error(), video, "the video")
	if len(why) > 400 {
		why = strings.ToValidUTF8(why[:400], "") + "…"
	}

	sv.mu.Lock()
	defer sv.mu.Unlock()

	now := time.Now()
	f := pageFailure{What: what, Video: video, Err: why, Times: 1, First: now, Last: now}
	same := func(o pageFailure) bool { return o.What == what && o.Video == video }
	if i := slices.IndexFunc(sv.state.Failures, same); i >= 0 {
		f.First, f.Times = sv.state.Failures[i].First, sv.state.Failures[i].Times+1
	}
	others := slices.DeleteFunc(slices.Clone(sv.state.Failures), same)
	sv.state.Failures = append([]pageFailure{f}, others[:min(len(others), keptFailures-1)]...)
}

// noteMade drops a video a round made from the failures.
func (sv *server) noteMade(what, video string) {
	sv.mu.Lock()
	defer sv.mu.Unlock()

	same := func(o pageFailure) bool { return o.What == what && o.Video == video }
	if slices.ContainsFunc(sv.state.Failures, same) {
		sv.state.Failures = slices.DeleteFunc(slices.Clone(sv.state.Failures), same)
	}
}

// pageCounts is the counts the page shows, from those scan makes.
// shownWidths is how many widths the page names before it folds the rest into one.
const shownWidths = 4

// widths is how many there are of each width, the most first, each marked good when it is as wide as ebb makes them. Past the few most common,
// the rest are one count, as a library holds a hundred odd widths of a handful each.
func (sv *server) widths(widths map[string]int) []pageCount {
	out := make([]pageCount, 0, len(widths))
	for w, n := range widths {
		width, _ := strconv.Atoi(w)
		out = append(out, pageCount{Name: w, N: n, Good: width >= sv.f.Size})
	}
	// the same order on each visit when two are as many
	slices.SortFunc(out, func(a, b pageCount) int { return cmp.Or(b.N-a.N, cmp.Compare(a.Name, b.Name)) })

	if len(out) <= shownWidths+1 {
		return out
	}

	rest := pageCount{Good: true, Others: len(out) - shownWidths}
	for _, c := range out[shownWidths:] {
		rest.N += c.N
		rest.Good = rest.Good && c.Good
	}

	return append(out[:shownWidths], rest)
}

func (sv *server) pageCounts(c *tallies) *pageCounts {
	line := func(name string, l libraryCounts) pageLibrary {
		return pageLibrary{Name: name, Films: l.films, Shows: l.shows, Episodes: l.episodes, Extras: l.extras, With: l.with, Without: l.without, Gone: l.gone, Jellyfin: l.jellyfin, ToCopy: l.copyable, ToUpgrade: l.upgradable, Narrow: l.narrow, NarrowCounted: true, JellyfinFound: l.jellyfinFound, JellyfinNarrow: l.jellyfinNarrow}
	}
	p := &pageCounts{Total: line("total", c.total), BIFs: c.bifs, Widths: sv.widths(c.widths), JellyfinVideos: c.jfVideos, Size: sv.f.Size}
	for _, l := range c.libraries {
		p.Libraries = append(p.Libraries, line(l.name, l.libraryCounts))
	}
	jw := map[string]int{}
	for w, n := range c.jfWidths {
		jw[strconv.Itoa(w)] = n
	}
	p.JellyfinWidths = sv.widths(jw)

	p.Sets, p.Held = c.sets, c.held
	for _, b := range c.bad {
		switch b.problem.Kind {
		case verify.Broken, verify.Unopened:
			p.Broken++
		case verify.Short:
			p.Short++
		case verify.Long:
			p.Long++
		}
		if len(p.Bad) < keptBadSets {
			p.Bad = append(p.Bad, pageSet{Video: b.video.Path, Width: b.info.Width, Kind: b.problem.Kind.String(), Why: b.problem.Why})
		}
	}

	return p
}

// load reads the state file, when there is one.
func (sv *server) load() error {
	data, err := os.ReadFile(sv.set.state)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	if err := json.Unmarshal(data, &sv.state); err != nil {
		return err
	}
	for i, r := range sv.state.Rounds {
		sv.state.Rounds[i].What = cmp.Or(oldNames[r.What], r.What)
	}
	for i, f := range sv.state.Failures {
		sv.state.Failures[i].What = cmp.Or(oldNames[f.What], f.What)
	}

	return nil
}

// save writes the state file whole, under another name first so a stop never leaves half of one.
func (sv *server) save() error {
	sv.mu.Lock()
	data, err := json.MarshalIndent(sv.state, "", "  ")
	sv.mu.Unlock()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(sv.set.state), 0o750); err != nil {
		return err
	}
	tmp := sv.set.state + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}

	return os.Rename(tmp, sv.set.state)
}

// liveKey is where a run finds the live count serve keeps of it.
type liveKey struct{}

// withLive hands a run the live count to keep.
func withLive(ctx context.Context, l *live) context.Context {
	return context.WithValue(ctx, liveKey{}, l)
}

type stepsKey struct{}

// withSteps has the steps of reading the videos named as part of a larger one, "counting again, ", so the page does not show a second read as a
// first.
func withSteps(ctx context.Context, lead string) context.Context {
	return context.WithValue(ctx, stepsKey{}, lead)
}

// stepName is what the page calls a step of reading the videos.
func stepName(ctx context.Context, step string) string {
	if lead, ok := ctx.Value(stepsKey{}).(string); ok {
		return lead + step
	}

	return step
}

// liveOf is the live count a run is to keep, nil when nothing is watching.
func liveOf(ctx context.Context) *live {
	if l, ok := ctx.Value(liveKey{}).(*live); ok {
		return l
	}

	return nil
}

//go:embed page.html
var pageHTML string

// pageTemplate is the page, with what it needs to write numbers and times.
var pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{
	"number": number,
	"when": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}

		return t.Local().Format("Mon 2 Jan 15:04")
	},
	"date":  func(t time.Time) string { return t.Local().Format("Mon 2 Jan 2006") },
	"took":  func(a, b time.Time) string { return verify.Length(b.Sub(a)) },
	"ago":   func(t time.Time) string { return verify.Length(time.Since(t)) },
	"about": about,
	"short": shortWhen,
	"month": func(t time.Time) string { return t.Local().Format("Jan 2006") },
	"name":  filepath.Base,
	"lower": strings.ToLower,
}).Parse(pageHTML))

// shortWhen is a time within a week or so as the page gives it in a narrow column: "Sat 21:51", or "2 Jan 21:51" further off.
func shortWhen(t time.Time) string {
	if d := time.Since(t); d > 6*24*time.Hour || d < -6*24*time.Hour {
		return t.Local().Format("2 Jan 15:04")
	}

	return t.Local().Format("Mon 15:04")
}

// about is roughly how long something will take, as the page gives it: "40 minutes", "6 hours", "9 months".
func about(d time.Duration) string {
	const (
		day   = 24 * time.Hour
		month = 30 * day
		year  = 365 * day
	)
	in := func(unit time.Duration, one, many string) string { return plural(int((d+unit/2)/unit), one, many) }

	switch {
	case d < time.Minute:
		return "a minute"
	case d < time.Hour:
		return in(time.Minute, "minute", "minutes")
	case d < 2*day:
		return in(time.Hour, "hour", "hours")
	case d < 2*month:
		return in(day, "day", "days")
	case d < 2*year:
		return in(month, "month", "months")
	default:
		return in(year, "year", "years")
	}
}

// routes is the page, what each task is doing for its button, starting one now, every failure as a list, and a line saying it is up for a
// container's health check. A browser on another site's page cannot start one.
func (sv *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", sv.page)
	mux.HandleFunc("GET /tasks", sv.tasksNow)
	mux.HandleFunc("POST /run/{task}", sv.run)
	mux.HandleFunc("GET /failed.tsv", sv.failed)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })

	return http.NewCrossOriginProtection().Handler(mux)
}

// failed is every video ebb failed on and has yet to make, latest first, a line each with its whole path, for going through them.
func (sv *server) failed(w http.ResponseWriter, _ *http.Request) {
	sv.mu.Lock()
	failures := slices.Clone(sv.state.Failures)
	sv.mu.Unlock()

	const when = "2006-01-02 15:04"
	flat := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ")
	var b strings.Builder
	b.WriteString("what\ttimes\tfirst\tlatest\tnext try\tvideo\twhy\n")
	for _, f := range failures {
		fmt.Fprintf(&b, "%s\t%d\t%s\t%s\t%s\t%s\t%s\n", f.What, f.Times, f.First.Local().Format(when), f.Last.Local().Format(when), f.Next(), flat.Replace(f.Video), flat.Replace(f.Err))
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, b.String())
}

// task is the loop a button names, or nil for none.
func (sv *server) task(id string) *live {
	return map[string]*live{"trickplays": sv.making, "bifs": sv.copying}[id]
}

// run starts a task's next round now, from its window's button. One at work already is left to it.
func (sv *server) run(w http.ResponseWriter, r *http.Request) {
	l := sv.task(r.PathValue("task"))
	switch {
	case l == nil:
		http.NotFound(w, r)
	case !l.runNow():
		http.Error(w, "it is at work already", http.StatusConflict)
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}

// pageTask is one of serve's tasks as its button at the top of the page says it: what it is doing, and whether it is at work.
type pageTask struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Head  string `json:"head"`
	Busy  bool   `json:"busy"`
	// CanRun is whether it is waiting, so can be started now.
	CanRun bool `json:"canRun"`
}

// tasksOf is what each of serve's tasks is doing, as their buttons say it.
func tasksOf(trickplays, bifs pageNow, working int) []pageTask {
	task := func(id, name string, n pageNow, working int) pageTask {
		t := pageTask{ID: id, Busy: !n.Waiting() && n.What != "", CanRun: n.Waiting()}
		switch {
		case n.Waiting():
			t.Label, t.Head = name+" · waiting", name+": waiting, next "+shortWhen(n.Next)
		case working > 0:
			t.Label, t.Head = fmt.Sprintf("%s · making %d…", name, working), fmt.Sprintf("%s: making %d, for %s", name, working, verify.Length(time.Since(n.Since)))
		case n.Total > 0:
			t.Label, t.Head = fmt.Sprintf("%s · %s %d%%…", name, n.What, n.Ended*100/n.Total), fmt.Sprintf("%s: %s, %s of %s, for %s", name, n.What, number(n.Ended), number(n.Total), verify.Length(time.Since(n.Since)))
		default:
			t.Label, t.Head = name+" · "+cmp.Or(n.What, "starting")+"…", name+": "+cmp.Or(n.What, "starting")
		}

		return t
	}

	return []pageTask{task("trickplays", "trickplays", trickplays, working), task("bifs", "BIFs", bifs, 0)}
}

// tasksReply is what the page's buttons ask for every few seconds: what each task is doing, and with ?task= and ?from=, the lines that task has
// printed since the first from, in colour, and how many it has printed in all.
type tasksReply struct {
	Tasks []pageTask `json:"tasks"`
	Lines []string   `json:"lines,omitempty"`
	End   int        `json:"end"`
}

// tasksNow answers the page's buttons.
func (sv *server) tasksNow(w http.ResponseWriter, r *http.Request) {
	sv.mu.Lock()
	next, nextCopy := sv.nextCheck, sv.nextCopy
	sv.mu.Unlock()
	reply := tasksReply{Tasks: tasksOf(sv.making.now("Trickplays", next), sv.copying.now("BIFs", nextCopy), len(sv.making.underWay()))}

	if task := sv.task(r.URL.Query().Get("task")); task != nil {
		from, _ := strconv.Atoi(r.URL.Query().Get("from"))
		var lines []string
		lines, reply.End = task.log.since(from)
		for _, l := range lines {
			reply.Lines = append(reply.Lines, tagsToHTML(l))
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(reply); err != nil {
		clog.Log.Debugf("answering the page's buttons: %v", err)
	}
}

// tagPattern is the colour tags ebb's lines carry: a colour of its own, bold, a colour by number, or the end of one.
var tagPattern = regexp.MustCompile(`</>|<(green|yellow|red|gray|cyan|bold|fg=[0-9a-fA-F]{6}|fg=\d{1,3})>`)

// tagsToHTML is a line of ebb's output as HTML, its colour tags as spans and everything else as text.
func tagsToHTML(line string) string {
	var b strings.Builder
	open, at := 0, 0
	for _, m := range tagPattern.FindAllStringSubmatchIndex(line, -1) {
		b.WriteString(html.EscapeString(line[at:m[0]]))
		at = m[1]

		switch tag := line[m[0]:m[1]]; {
		case tag == "</>":
			if open > 0 {
				b.WriteString("</span>")
				open--
			}
		case strings.HasPrefix(tag, "<fg=") && len(tag) == 11:
			b.WriteString(`<span style="color:#` + tag[4:10] + `">`)
			open++
		case strings.HasPrefix(tag, "<fg="):
			b.WriteString("<span>")
			open++
		default:
			b.WriteString(`<span class="t-` + tag[1:len(tag)-1] + `">`)
			open++
		}
	}
	b.WriteString(html.EscapeString(line[at:]))
	b.WriteString(strings.Repeat("</span>", open))

	return b.String()
}

// releaseURL is where this ebb's release is on GitHub: its tag's page, or its commit's for a build between releases.
func releaseURL() string {
	const repo = "https://github.com/katbyte/emby-bif-builder"
	switch {
	case releaseTag.MatchString(version.Version):
		return repo + "/releases/tag/" + version.Version
	case version.GitCommit != "":
		return repo + "/commit/" + version.GitCommit
	default:
		return repo
	}
}

// releaseTag is how a release's version is spelled.
var releaseTag = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// pageData is what the page is written from.
type pageData struct {
	// Version is this ebb's, and Release where its release is on GitHub.
	Version    string
	Release    string
	Every      string
	FailedOnly bool
	// CutBIFs is whether each video's BIF is cut once ebb makes its trickplay.
	CutBIFs bool
	// Tasks is what each of serve's tasks is doing, as their buttons say it, and Kept how many of the lines each printed the page can show.
	Tasks []pageTask
	Kept  int
	// Thumbnails and BIFs are what each loop is doing, and Emby and Jellyfin what each is doing of its own.
	Thumbnails, BIFs pageNow
	Emby             emby.Activity
	Jellyfin         jellyfin.Activity
	State            pageState
	// Trickplays is the films and episodes with Jellyfin's thumbnails and without, as things stand.
	Trickplays pageTrickplays
	Pace       pagePace
	Chart      *pageChart
	// Failed is the latest failures, of Failing in all, and BadSets the first of Jellyfin's sets found wrong.
	Failed  []pageFailure
	Failing int
	BadSets []pageSet
	Changes []change
	// Working is the videos being made now, and Stall how long one may go without a thumbnail before it is stopped.
	Working []pageWork
	Stall   string
}

// pageTrickplays is how many films and episodes have Jellyfin's thumbnails, and how many have none.
type pageTrickplays struct {
	Have, Missing int
}

// trickplaysNow is the films and episodes with Jellyfin's thumbnails and without, as the last round upgrading BIFs counted them, moved on by how
// many fewer Jellyfin's database has none of since and by ebb's sets it has yet to find. Counts with no films and episodes waiting are not moved.
func trickplaysNow(c *pageCounts, s pageState) pageTrickplays {
	t := c.Total
	missing := t.NoThumbnails()
	if c.Films > 0 {
		missing = min(max(0, missing+s.Films-c.Films-s.UnfoundFilms), t.Found())
	}

	return pageTrickplays{Have: t.Found() - missing, Missing: missing}
}

// fromNow gives counts kept by an older ebb, which lack how many films and episodes were waiting as they were taken, that number as it is now, so
// the Library card's trickplays move on from here rather than stand still until the next round upgrading BIFs. Others are left as they are.
func fromNow(c *pageCounts, films int) *pageCounts {
	if c == nil || c.Films > 0 {
		return c
	}

	// the page reads the counts it was handed without the lock, so they are copied rather than changed
	moved := *c
	moved.Films = films

	return &moved
}

// pagePace is how fast the thumbnails are made, and about when Jellyfin will have them all.
type pagePace struct {
	// PerHour is how many ebb makes an hour lately, and Jellyfin how many Jellyfin made an hour over the last day, as its log says.
	PerHour, Jellyfin int
	// Fall is how many fewer videos were waiting each day over the last Days days. Done is when none will be at that pace, or at ebb's and
	// Jellyfin's together when the count has not been kept for two days or has not fallen.
	Fall, Days int
	Done       time.Time
}

// pace is how fast the thumbnails are made, from ebb's pace now, or its rounds of the last day when it has none yet, Jellyfin's over the last day,
// and the daily counts.
func pace(s pageState, now time.Time, ebb float64, jellyfinDay int) pagePace {
	p := pagePace{PerHour: int(ebb + 0.5), Jellyfin: (jellyfinDay + 12) / 24}
	if p.PerHour == 0 {
		var made int
		var took time.Duration
		for _, r := range s.Rounds {
			if r.What == roundTrickplays && !r.Stopped && now.Sub(r.Began) < 24*time.Hour {
				made, took = made+r.Made, took+r.Ended.Sub(r.Began)
			}
		}
		if took >= time.Minute {
			p.PerHour = int(float64(made) / took.Hours())
		}
	}

	// Jellyfin makes them too, and new videos come in, so how fast the count falls says best when it will be done
	if n := len(s.History); n > 2 {
		first, last := s.History[max(0, n-8)], s.History[n-1]
		a, errA := time.Parse(time.DateOnly, first.Day)
		b, errB := time.Parse(time.DateOnly, last.Day)
		if days := int(b.Sub(a).Hours()/24 + 0.5); errA == nil && errB == nil && days >= 2 && first.Waiting > last.Waiting {
			p.Days, p.Fall = days, (first.Waiting-last.Waiting)/days
		}
	}

	switch {
	case s.Waiting == 0:
	case p.Fall > 0:
		p.Done = now.Add(time.Duration(float64(s.Waiting) / float64(p.Fall) * float64(24*time.Hour)))
	case p.PerHour+p.Jellyfin > 0:
		p.Done = now.Add(time.Duration(float64(s.Waiting) / float64(p.PerHour+p.Jellyfin) * float64(time.Hour)))
	}

	return p
}

// pageChart is the counts drawn as a line from Bottom to Top, in a box chartWidth by chartHeight that the page stretches to fit.
type pageChart struct {
	Line        string
	DotX, DotY  string
	Bottom, Top int
	First, Last string
	Points      []chartPoint
}

// chartPoint is a day's count, and the strip of the chart that shows it when pointed at.
type chartPoint struct {
	X, W    string
	Day     string
	Waiting int
}

// The chart's box, and how far in from its edges the line keeps.
const (
	chartWidth  = 1000.0
	chartHeight = 160.0
	chartPad    = 8.0
)

// chart draws the counts against time between round numbers either side of them, so a fall of a few thousand in hundreds of thousands shows: every
// hourly count, and the last count of each day before them. Pointing at a day says its last count. None until there are two counts.
func chart(days []pagePoint, hours []pageHour) *pageChart {
	type point struct {
		at time.Time
		n  int
	}
	var points []point
	for _, d := range days {
		day, err := time.ParseInLocation(time.DateOnly, d.Day, time.Local)
		if err != nil {
			continue
		}
		// the days the hourly counts cover are drawn from them, and a day before stands at its middle
		if len(hours) > 0 && d.Day >= hours[0].At.Local().Format(time.DateOnly) {
			break
		}
		points = append(points, point{day.Add(12 * time.Hour), d.Waiting})
	}
	for _, h := range hours {
		points = append(points, point{h.At, h.Waiting})
	}
	if len(points) < 2 || !points[len(points)-1].at.After(points[0].at) {
		return nil
	}

	least, most := points[0].n, points[0].n
	for _, p := range points {
		least, most = min(least, p.n), max(most, p.n)
	}
	first, last := points[0].at, points[len(points)-1].at
	c := &pageChart{First: first.Local().Format("2 Jan"), Last: last.Local().Format("2 Jan")}
	c.Bottom, c.Top = scale(least, most)
	x := func(at time.Time) float64 {
		return chartPad + (chartWidth-2*chartPad)*float64(at.Sub(first))/float64(last.Sub(first))
	}
	y := func(n int) float64 {
		return chartPad + (chartHeight-2*chartPad)*(1-float64(n-c.Bottom)/float64(c.Top-c.Bottom))
	}

	var line strings.Builder
	for i, p := range points {
		fmt.Fprintf(&line, "%s%.1f,%.1f", map[bool]string{true: "M", false: " L"}[i == 0], x(p.at), y(p.n))
	}
	c.Line = line.String()
	c.DotX, c.DotY = fmt.Sprintf("%.1f", x(last)), fmt.Sprintf("%.1f", y(points[len(points)-1].n))

	// a strip for each day, cut to the chart's edges
	for _, d := range days {
		day, err := time.ParseInLocation(time.DateOnly, d.Day, time.Local)
		if err != nil {
			continue
		}
		from, to := max(0, x(day)), min(chartWidth, x(day.AddDate(0, 0, 1)))
		if to > from {
			c.Points = append(c.Points, chartPoint{X: fmt.Sprintf("%.1f", from), W: fmt.Sprintf("%.1f", to-from), Day: dayOf(d.Day), Waiting: d.Waiting})
		}
	}

	return c
}

// scale is the round numbers either side of the counts, to the power of ten below how far apart they are: 239,438 to 252,000 is 230,000 to 260,000.
func scale(least, most int) (bottom, top int) {
	p := 1
	for p*10 <= most-least {
		p *= 10
	}
	bottom, top = least/p*p, (most+p-1)/p*p
	if top == bottom {
		top += p
	}

	return bottom, top
}

// dayOf is a day kept as 2006-01-02, as the page says it.
func dayOf(day string) string {
	t, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return day
	}

	return t.Format("2 Jan")
}

// change is a line of the record: when, what was done, to which file, and why.
type change struct {
	When            time.Time
	What, Name, Why string
}

// page writes the page as things stand.
func (sv *server) page(w http.ResponseWriter, _ *http.Request) {
	d := pageData{Version: versionString(), Release: releaseURL(), Every: everyWords(sv.set.every), FailedOnly: sv.set.failedOnly, CutBIFs: sv.set.cutBIFs, Kept: keptLines}

	// what the rounds change is changed in a copy, so the state's lists can be read here once let go
	sv.mu.Lock()
	d.State = sv.state
	next, nextCopy := sv.nextCheck, sv.nextCopy
	freshAt, freshFilmsAt := sv.freshAt, sv.freshFilmsAt
	sv.mu.Unlock()
	d.Thumbnails, d.BIFs = sv.making.now("Trickplays", next), sv.copying.now("BIFs", nextCopy)
	d.Working, d.Stall = sv.making.underWay(), plural(int(stallAfter/time.Minute), "minute", "minutes")
	d.Tasks = tasksOf(d.Thumbnails, d.BIFs, len(d.Working))

	// the sets made since the waiting videos were last counted move the counts on at once
	if !sv.set.failedOnly {
		fresh, films := int(sv.fresh.Load()-freshAt), int(sv.freshFilms.Load()-freshFilmsAt)
		d.State.Waiting, d.State.Unfound, d.State.UnfoundFilms = max(0, d.State.Waiting-fresh), d.State.Unfound+fresh, d.State.UnfoundFilms+films
	}
	if c := d.State.Counts; c != nil {
		d.Trickplays = trickplaysNow(c, d.State)
	}

	d.Emby, d.Jellyfin = sv.servers(time.Now())
	d.Pace, d.Chart = pace(d.State, time.Now(), d.Thumbnails.PerHour, d.Jellyfin.Day), chart(d.State.History, d.State.Hourly)
	// Jellyfin makes them too, so the thumbnails are done when the count says, not at ebb's pace alone
	if !d.Pace.Done.IsZero() && d.Thumbnails.Left > 0 {
		d.Thumbnails.Left = time.Until(d.Pace.Done)
	}
	d.Failed, d.Failing = d.State.Failures[:min(len(d.State.Failures), shownFailures)], len(d.State.Failures)
	if c := d.State.Counts; c != nil {
		d.BadSets = c.Bad[:min(len(c.Bad), shownBadSets)]
	}
	d.Changes = latestChanges(home(sv.f.Record), shownChanges)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := pageTemplate.Execute(w, d); err != nil {
		clog.Log.Errorf("writing the page: %v", err)
	}
}

// latestChanges is the last lines of the record, newest first: only the end of the file is read, as it is only ever added to.
func latestChanges(path string, n int) []change {
	f, err := os.Open(path) //nolint:gosec // the record the settings name
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	const tail = 256 * 1024
	if info, err := f.Stat(); err == nil && info.Size() > tail {
		if _, err := f.Seek(-tail, io.SeekEnd); err != nil {
			return nil
		}
	}

	var lines []change
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), "\t", 4)
		if len(parts) < 4 {
			continue
		}
		at, err := time.Parse(time.RFC3339, parts[0])
		if err != nil {
			continue
		}
		c := change{When: at, What: parts[1], Name: filepath.Base(parts[2]), Why: parts[3]}

		// a set of Jellyfin's thumbnails is in a folder named for its size, so it is named for its video
		for prefix, said := range map[string]string{noThumbnailsOf: "Jellyfin's thumbnails, ", narrowerOf: "Jellyfin's thumbnails made wider, "} {
			if rest, ok := strings.CutPrefix(c.Why, prefix); ok {
				video, again := strings.CutSuffix(rest, takenAgain)
				c.Name, c.Why = filepath.Base(video), said+c.Name
				if again {
					c.Why += takenAgain
				}
			}
		}
		lines = append(lines, c)
	}
	slices.Reverse(lines)

	return lines[:min(len(lines), n)]
}
