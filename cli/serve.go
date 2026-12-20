package cli

import (
	"bufio"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/plan"
	"github.com/katbyte/emby-bif-builder/lib/verify"
	"github.com/katbyte/go-kt/clog"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// The defaults for serve: BIFs upgraded once a day, Jellyfin's log looked at every hour, the page on port 9097, and its counts kept in a file.
const (
	defaultEvery  = "day"
	defaultListen = ":9097"
	defaultState  = "~/.emby-bif-builder-serve.json"
	checkEvery    = time.Hour
	keptRounds    = 50
	shownChanges  = 40
)

// serveEnvNames binds each of serve's own settings to its environment variable, as envNames does the settings every command shares.
var serveEnvNames = map[string]string{
	"every":       "EMBY_BIF_BUILDER_EVERY",
	"failed-only": "EMBY_BIF_BUILDER_FAILED_ONLY",
	"listen":      "EMBY_BIF_BUILDER_LISTEN",
	"state":       "EMBY_BIF_BUILDER_STATE",
}

func serveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Keep at it: make the thumbnails Jellyfin fails on, upgrade Emby's BIFs on a schedule, and show how it stands on a web page",
		Long: `Runs until stopped, as a container would.

Every hour it reads Jellyfin's log and makes the thumbnails of each video Jellyfin failed on,
as trickplay does, then goes on through the rest Jellyfin has yet to make until the hour is
up, unless --failed-only is given. Once a day, or as --every says, it first runs copy --upgrade,
so Emby's BIFs are Jellyfin's 640-wide thumbnails.

A web page on --listen shows what it is doing, each library's videos, BIFs and thumbnails,
each round and the latest changes. The counts and rounds are kept in --state, so a restart
shows them again and keeps to the schedule.`,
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

			return runServe(cmd, GetFlags(), serving{every: every, failedOnly: viper.GetBool("failed-only"), listen: viper.GetString("listen"), state: home(viper.GetString("state"))})
		},
	}

	cmd.Flags().String("every", defaultEvery, "how often to upgrade Emby's BIFs from Jellyfin's thumbnails: day, week, a number of days or weeks (3d, 2w), or hours (12h)")
	cmd.Flags().Bool("failed-only", false, "make only the thumbnails Jellyfin's log says it failed on, not the rest Jellyfin has yet to make")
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
	listen     string
	state      string
}

// server keeps at it, and serves the page saying how it stands.
type server struct {
	f    *FlagData
	set  serving
	live *live

	mu    sync.Mutex
	state pageState
	// next is when the next round of each kind is due.
	nextCopy, nextCheck time.Time
}

// live is how far the run under way has got, for the page to show while it goes. A nil one counts nothing.
type live struct {
	mu                   sync.Mutex
	what                 string
	since                time.Time
	ended, total, failed int
}

// start says a new run has begun.
func (l *live) start(what string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.what, l.since, l.ended, l.total, l.failed = what, time.Now(), 0, 0, 0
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

// pageState is what the page shows, and the state file keeps.
type pageState struct {
	// LastCopy is when Emby's BIFs were last upgraded, and Counts what there was as that began.
	LastCopy time.Time   `json:"last_copy"`
	Counts   *pageCounts `json:"counts,omitempty"`
	// Waiting is how many videos Jellyfin has no thumbnails of, as the last round making them found.
	Waiting int `json:"waiting"`
	// Rounds is the latest rounds, newest first.
	Rounds []pageRound `json:"rounds"`
}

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
}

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
	// JellyfinFound is the videos found that Jellyfin has thumbnails of, and JellyfinNarrow those of them that could be made again wider.
	JellyfinFound  int `json:"jellyfin_found"`
	JellyfinNarrow int `json:"jellyfin_narrow"`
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
	// Mended is how many of the sets made Jellyfin's log says it failed on, and Wider how many are wider than Jellyfin's of the same video.
	Mended int    `json:"mended"`
	Wider  int    `json:"wider"`
	Err    string `json:"err,omitempty"`
}

// The kinds of round, as the page names them.
const (
	roundThumbnails = "Jellyfin's thumbnails"
	roundFailures   = "Jellyfin's failures"
	roundBIFs       = "Emby's BIFs"
)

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

	sv := &server{f: f, set: set, live: &live{}}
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

	// once stopped, the run under way is let finish putting away what it was writing
	looped := make(chan struct{})
	go func() {
		sv.loop(ctx, out)
		close(looped)
	}()

	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
		err = fmt.Errorf("--listen (%s): %w", serveEnvNames["listen"], err)
		cancel()
	}
	<-looped

	return err
}

// loop does each round as it is due until ctx ends: BIFs upgraded on the schedule, then Jellyfin's thumbnails until the next hour.
func (sv *server) loop(ctx context.Context, out io.Writer) {
	for ctx.Err() == nil {
		if !time.Now().Before(sv.nextCopy) {
			sv.copyRound(ctx, out)
		}

		until := time.Now().Add(checkEvery)
		if sv.nextCopy.Before(until) {
			until = sv.nextCopy
		}
		sv.mu.Lock()
		sv.nextCheck = until
		sv.mu.Unlock()

		sv.sheetsRound(ctx, out, until)

		sv.live.start("waiting")
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(until)):
		}
	}
}

// copyRound upgrades Emby's BIFs from Jellyfin's thumbnails, as copy --upgrade does, and counts what there is once done.
func (sv *server) copyRound(ctx context.Context, out io.Writer) {
	r := pageRound{What: roundBIFs, Began: time.Now()}
	sv.live.start("upgrading Emby's BIFs from Jellyfin's thumbnails")

	t, counts, err := copyBIFs(withLive(ctx, sv.live), sv.f, out, copyRun{upgrade: true, count: true})
	if t != nil {
		r.Made, r.Replaced, r.Removed, r.Failed = t.done[plan.Make], t.done[plan.Upgrade]+t.done[plan.Remake], t.removed, t.failed
	}

	sv.mu.Lock()
	if counts != nil {
		sv.state.Counts = sv.pageCounts(counts)
	}
	if err == nil && ctx.Err() == nil {
		sv.state.LastCopy = r.Began
	}
	sv.nextCopy = sv.state.LastCopy.Add(sv.set.every)
	// a round that could not start is tried again at the next hour, not the next day
	if err != nil && ctx.Err() == nil {
		sv.nextCopy = time.Now().Add(checkEvery)
	}
	sv.mu.Unlock()

	sv.ended(out, r, err)
}

// sheetsRound makes Jellyfin's thumbnails, those it failed on first, until the time is up: those alone with --failed-only.
func (sv *server) sheetsRound(ctx context.Context, out io.Writer, until time.Time) {
	r := pageRound{What: roundThumbnails, Began: time.Now()}
	if sv.set.failedOnly {
		r.What = roundFailures
	}
	sv.live.start("making " + r.What)

	t, err := makeSheets(withLive(ctx, sv.live), sv.f, out, sheetsRun{failedOnly: sv.set.failedOnly, until: until})
	if t != nil {
		r.Made, r.Failed, r.Mended, r.Wider = t.made, t.failed, t.mended, t.wider
		sv.mu.Lock()
		if !sv.set.failedOnly {
			sv.state.Waiting = t.waiting
		}
		sv.mu.Unlock()
	}

	// a round that found nothing to do is not worth a line of its own
	if err == nil && r.Made+r.Failed == 0 {
		return
	}
	sv.ended(out, r, err)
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

	if err := sv.save(); err != nil {
		clog.Log.Errorf("keeping the page's counts in %s: %v", sv.set.state, err)
	}
}

// pageCounts is the counts the page shows, from those scan makes.
func (sv *server) pageCounts(c *tallies) *pageCounts {
	line := func(name string, l libraryCounts) pageLibrary {
		return pageLibrary{Name: name, Films: l.films, Shows: l.shows, Episodes: l.episodes, Extras: l.extras, With: l.with, Without: l.without, Gone: l.gone, Jellyfin: l.jellyfin, ToCopy: l.copyable, ToUpgrade: l.upgradable, JellyfinFound: l.jellyfinFound, JellyfinNarrow: l.jellyfinNarrow}
	}
	byWidth := func(widths map[string]int) []pageCount {
		out := make([]pageCount, 0, len(widths))
		for w, n := range widths {
			width, _ := strconv.Atoi(w)
			out = append(out, pageCount{Name: w, N: n, Good: width >= sv.f.Size})
		}
		// the most first, and the same order on each visit when two are as many
		slices.SortFunc(out, func(a, b pageCount) int { return cmp.Or(b.N-a.N, cmp.Compare(a.Name, b.Name)) })

		return out
	}

	p := &pageCounts{Total: line("total", c.total), BIFs: c.bifs, Widths: byWidth(c.widths), JellyfinVideos: c.jfVideos, Size: sv.f.Size}
	for _, l := range c.libraries {
		p.Libraries = append(p.Libraries, line(l.name, l.libraryCounts))
	}
	jw := map[string]int{}
	for w, n := range c.jfWidths {
		jw[strconv.Itoa(w)] = n
	}
	p.JellyfinWidths = byWidth(jw)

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

	return json.Unmarshal(data, &sv.state)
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
	"took": func(a, b time.Time) string { return verify.Length(b.Sub(a)) },
	"ago":  func(t time.Time) string { return verify.Length(time.Since(t)) },
}).Parse(pageHTML))

// routes is the page, and a line saying it is up for a container's health check.
func (sv *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", sv.page)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })

	return mux
}

// pageData is what the page is written from.
type pageData struct {
	Version  string
	Now      string
	Since    time.Time
	Ended    int
	Total    int
	Failed   int
	Waiting  bool
	Every    string
	Failures bool
	NextCopy time.Time
	Next     time.Time
	State    pageState
	Changes  []change
}

// change is a line of the record: when, what was done, to which file, and why.
type change struct {
	When            time.Time
	What, Name, Why string
}

// page writes the page as things stand.
func (sv *server) page(w http.ResponseWriter, _ *http.Request) {
	d := pageData{Version: versionString(), Every: everyWords(sv.set.every), Failures: sv.set.failedOnly}

	sv.live.mu.Lock()
	d.Now, d.Since, d.Ended, d.Total, d.Failed = sv.live.what, sv.live.since, sv.live.ended, sv.live.total, sv.live.failed
	sv.live.mu.Unlock()
	d.Waiting = d.Now == "waiting"

	sv.mu.Lock()
	d.State, d.NextCopy, d.Next = sv.state, sv.nextCopy, sv.nextCheck
	sv.mu.Unlock()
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
