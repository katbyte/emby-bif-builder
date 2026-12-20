package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/servertest"
	"github.com/katbyte/go-kt/cout"
)

func TestHowOftenBIFsAreUpgraded(t *testing.T) {
	for d, want := range map[time.Duration]string{24 * time.Hour: "day", 7 * 24 * time.Hour: "week", 3 * 24 * time.Hour: "3 days", 14 * 24 * time.Hour: "2 weeks", 12 * time.Hour: "12 hours", time.Hour: "hour"} {
		if got := everyWords(d); got != want {
			t.Errorf("everyWords(%v) = %q, want %q", d, got, want)
		}
	}

	day := 24 * time.Hour
	for in, want := range map[string]time.Duration{"day": day, "Daily": day, "week": 7 * day, "3d": 3 * day, "2w": 14 * day, "12h": 12 * time.Hour, "weekly": 7 * day} {
		if got, err := parseEvery(in); err != nil || got != want {
			t.Errorf("parseEvery(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "fortnight", "30m", "0d", "xw"} {
		if got, err := parseEvery(in); err == nil {
			t.Errorf("parseEvery(%q) = %v, want an error", in, got)
		}
	}
}

// TestServeUpgradesAndShowsThePage runs a round upgrading Emby's BIFs, as serve does on its schedule, then reads the page and the state it keeps.
func TestServeUpgradesAndShowsThePage(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	// the film's thumbnails are as wide as the film, so cannot be wider; the episodes' are narrower than both them and --size
	l.Size(l.film, 54, 40)
	set(t, l.Servers)
	if _, err := Make(); err != nil {
		t.Fatal(err)
	}
	cout.Out, cout.Err = io.Discard, io.Discard //nolint:reassign // alone puts them back

	state := filepath.Join(t.TempDir(), "state.json")
	sv := newServer(GetFlags(), serving{every: 7 * 24 * time.Hour, state: state})
	sv.copyRound(t.Context(), io.Discard)

	if len(sv.state.Rounds) != 1 {
		t.Fatalf("there are %d rounds, want the one", len(sv.state.Rounds))
	}
	if r := sv.state.Rounds[0]; r.What != roundBIFs || r.Made != 2 || r.Replaced != 2 || r.Removed != 3 || r.Failed != 0 || r.Err != "" {
		t.Errorf("the round is %+v, want 2 made, 2 upgraded and 3 removed", r)
	}
	if sv.state.LastCopy.IsZero() || !sv.nextCopy.Equal(sv.state.LastCopy.Add(sv.set.every)) {
		t.Errorf("BIFs were last upgraded %v, next %v: want the next a week on", sv.state.LastCopy, sv.nextCopy)
	}

	// the counts are taken once the BIFs are in, so nothing is left to copy or upgrade
	c := sv.state.Counts
	if c == nil {
		t.Fatal("nothing was counted")
	}
	if tot := c.Total; tot.Episodes != 6 || tot.Films != 1 || tot.ToCopy != 0 || tot.ToUpgrade != 0 || tot.With != 5 {
		t.Errorf("the total is %+v, want 6 episodes, a film, 5 with a BIF and none to copy or upgrade", tot)
	}
	// of the six found, the one built from its video alone has no thumbnails; the one not found is not counted
	if tot := c.Total; tot.Found() != 6 || tot.JellyfinFound != 5 || tot.NoThumbnails() != 1 || tot.JellyfinNarrow != 4 || tot.JellyfinWide() != 1 {
		t.Errorf("%d found, %d with Jellyfin's thumbnails (%d narrower) and %d without, want 6, 5 (4) and 1", tot.Found(), tot.JellyfinFound, tot.JellyfinNarrow, tot.NoThumbnails())
	}

	// a restart reads the counts and rounds back, and keeps to the schedule
	again := newServer(sv.f, sv.set)
	if err := again.load(); err != nil {
		t.Fatal(err)
	}
	if !again.state.LastCopy.Equal(sv.state.LastCopy) || len(again.state.Rounds) != 1 || again.state.Counts == nil || again.state.Counts.Total != c.Total {
		t.Errorf("the state read back is %+v", again.state)
	}

	page := httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	body := page.Body.String()
	if page.Code != http.StatusOK {
		t.Fatalf("the page gave %d: %s", page.Code, body)
	}
	for _, want := range []string{"<td>TV</td>", "<td>Movies</td>", "Emby&#39;s BIFs", "Show - 01x02 - Narrow-64-10.bif", "every week"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not hold %q", want)
		}
	}

	health := httptest.NewRecorder()
	sv.routes().ServeHTTP(health, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusOK || health.Body.String() != "ok\n" {
		t.Errorf("the health check gave %d %q", health.Code, health.Body.String())
	}
}

// TestServeWithNothingCounted draws the page before anything is done, as it is when serve first starts.
func TestServeWithNothingCounted(t *testing.T) {
	sv := newServer(&FlagData{Record: filepath.Join(t.TempDir(), "none.tsv")}, serving{every: 24 * time.Hour})

	page := httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if body := page.Body.String(); page.Code != http.StatusOK || !strings.Contains(body, "Not counted yet") || !strings.Contains(body, "Thumbnails: starting") || !strings.Contains(body, "BIFs: starting") {
		t.Errorf("the page gave %d:\n%s", page.Code, body)
	}
}

// TestServeDoesBothAtOnce starts both loops with BIFs due, and the thumbnails start without waiting for the BIFs to be done.
func TestServeDoesBothAtOnce(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	set(t, l.Servers)
	if _, err := Make(); err != nil {
		t.Fatal(err)
	}
	cout.Out, cout.Err = io.Discard, io.Discard //nolint:reassign // alone puts them back

	sv := newServer(GetFlags(), serving{every: 7 * 24 * time.Hour, state: filepath.Join(t.TempDir(), "state.json")})
	ctx, cancel := context.WithCancel(t.Context())
	var loops sync.WaitGroup
	loops.Go(func() { sv.sheetsLoop(ctx, io.Discard) })
	loops.Go(func() { sv.copyLoop(ctx, io.Discard) })

	// the page is drawn as the two go, as it would be while they run
	both := func() bool {
		sv.routes().ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		sv.mu.Lock()
		copied := slices.ContainsFunc(sv.state.Rounds, func(r pageRound) bool { return r.What == roundBIFs })
		sv.mu.Unlock()

		return copied && sv.making.now("", time.Time{}).What != "" && sv.copying.now("", time.Time{}).Waiting()
	}
	for deadline := time.Now().Add(time.Minute); !both() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	loops.Wait()

	if !both() {
		t.Errorf("the two loops did not both run: thumbnails %q, BIFs %q, rounds %+v", sv.making.now("", time.Time{}).What, sv.copying.now("", time.Time{}).What, sv.state.Rounds)
	}
	if next := sv.copying.now("", sv.nextCopy).Next; next.Before(time.Now().Add(6 * 24 * time.Hour)) {
		t.Errorf("the next BIFs are due %v, want a week on", next)
	}
}

// While the first round runs, or once it is cut short, the next is a week after it began, not a week after a round that never was.
func TestTheNextBIFsBeforeAnyHaveBeen(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	set(t, l.Servers)
	cout.Out, cout.Err = io.Discard, io.Discard //nolint:reassign // alone puts them back

	sv := newServer(GetFlags(), serving{every: 7 * 24 * time.Hour, state: filepath.Join(t.TempDir(), "state.json")})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sv.copyRound(ctx, io.Discard)

	if !sv.state.LastCopy.IsZero() || len(sv.state.Rounds) != 1 || !sv.state.Rounds[0].Stopped {
		t.Errorf("a round cut short counted as done, at %v, or not said to be stopped: %+v", sv.state.LastCopy, sv.state.Rounds)
	}
	page := httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if !strings.Contains(page.Body.String(), "stopped part way") {
		t.Error("the page does not say the round stopped part way")
	}
	if next := sv.copying.now("", sv.nextCopy).Next; next.Before(time.Now().Add(6 * 24 * time.Hour)) {
		t.Errorf("the next BIFs are due %v, want a week on", next)
	}
}

// A video that fails again keeps one line, with how often and why the last time, and drops off once made; the latest are kept, so many.
func TestTheFailuresListed(t *testing.T) {
	sv := newServer(&FlagData{}, serving{})

	sv.making.fail("/mnt/video/tv/A.mkv", errors.New("the card failed"))
	sv.making.fail("/mnt/video/tv/B.mkv", errors.New("cut short"))
	sv.making.fail("/mnt/video/tv/A.mkv", errors.New("the card failed again"))
	sv.copying.fail("/mnt/video/tv/A.mkv", errors.New("no room"))

	f := sv.state.Failures
	if len(f) != 3 || f[0].What != failedBIF || f[1].Video != "/mnt/video/tv/A.mkv" || f[1].Times != 2 || f[1].Err != "the card failed again" || f[1].First.After(f[1].Last) || f[2].Name() != "B.mkv" {
		t.Errorf("the failures are %+v", f)
	}

	sv.making.made("/mnt/video/tv/A.mkv")
	if f := sv.state.Failures; len(f) != 2 || f[0].What != failedBIF || f[1].Name() != "B.mkv" {
		t.Errorf("once made, the failures are %+v, want A's BIF and B's thumbnails", f)
	}

	for i := range keptFailures + 50 {
		sv.making.fail(fmt.Sprintf("/mnt/video/tv/%d.mkv", i), errors.New(strings.Repeat("x", 1000)))
	}
	if f := sv.state.Failures; len(f) != keptFailures || f[0].Name() != fmt.Sprintf("%d.mkv", keptFailures+49) || len(f[0].Err) > 410 {
		t.Errorf("%d failures kept, the first %q with %d of why, want %d, the latest, and the why cut short", len(f), f[0].Name(), len(f[0].Err), keptFailures)
	}
}

// The backlog is counted once a day, the last count kept, and says when it will be done: by how fast it falls once kept long enough, by ebb's own
// pace until then.
func TestTheBacklogsPace(t *testing.T) {
	now := time.Date(2026, 12, 19, 18, 0, 0, 0, time.Local)

	var h []pagePoint
	h = daily(h, now.Add(-time.Hour), 500)
	h = daily(h, now, 400)
	if len(h) != 1 || h[0].Waiting != 400 || h[0].Day != "2026-12-19" {
		t.Errorf("the day's counts are %+v, want its last", h)
	}
	for i := range keptDays + 5 {
		h = daily(h, now.AddDate(0, 0, i+1), 400)
	}
	if len(h) != keptDays || h[len(h)-1].Day != now.AddDate(0, 0, keptDays+5).Format(time.DateOnly) {
		t.Errorf("%d days kept, the last %s, want a year to the latest", len(h), h[len(h)-1].Day)
	}

	// ebb made 300 in an hour and a half; a round of the failures alone, one stopped part way and one of two days ago are not counted
	s := pageState{Waiting: 2400, Rounds: []pageRound{
		{What: roundThumbnails, Began: now.Add(-time.Hour), Ended: now, Made: 200},
		{What: roundThumbnails, Began: now.Add(-70 * time.Minute), Ended: now.Add(-65 * time.Minute), Made: 2, Stopped: true},
		{What: roundFailures, Began: now.Add(-2 * time.Hour), Ended: now.Add(-time.Hour), Made: 1},
		{What: roundThumbnails, Began: now.Add(-3 * time.Hour), Ended: now.Add(-150 * time.Minute), Made: 100},
		{What: roundThumbnails, Began: now.Add(-48 * time.Hour), Ended: now.Add(-47 * time.Hour), Made: 9000},
	}}
	if p := pace(s, now); p.PerHour != 200 || p.Fall != 0 || !p.Done.Equal(now.Add(12*time.Hour)) {
		t.Errorf("the pace is %+v, want 200 an hour and done in 12 hours", p)
	}

	// over the last week the count fell 300 a day, whatever it did before
	s.History = []pagePoint{{"2026-12-01", 100}}
	for i := range 8 {
		s.History = append(s.History, pagePoint{Day: now.AddDate(0, 0, i-7).Format(time.DateOnly), Waiting: 4500 - 300*i})
	}
	if p := pace(s, now); p.Fall != 300 || p.Days != 7 || !p.Done.Equal(now.Add(8*24*time.Hour)) {
		t.Errorf("the pace is %+v, want 300 a day over 7 days, done in 8", p)
	}

	if c := chart(s.History[:1]); c != nil {
		t.Errorf("a day alone was drawn: %+v", c)
	}
	c := chart(s.History)
	if c == nil || c.Bottom != 0 || c.Top != 5000 || c.First != "1 Dec" || c.Last != "19 Dec" || len(c.Points) != 9 || !strings.HasPrefix(c.Line, "M8.0,149.1 L") || c.DotY != "82.9" {
		t.Errorf("the chart is %+v", c)
	}
	for _, s := range []struct{ least, most, bottom, top int }{{239_438, 252_000, 230_000, 260_000}, {0, 5000, 0, 5000}, {2400, 4500, 2000, 5000}, {400, 400, 400, 401}} {
		if bottom, top := scale(s.least, s.most); bottom != s.bottom || top != s.top {
			t.Errorf("scale(%d, %d) = %d to %d, want %d to %d", s.least, s.most, bottom, top, s.bottom, s.top)
		}
	}
}

// TestThePageShowsTheBacklogAndFailures draws the page with a backlog kept a few days and a video failing.
func TestThePageShowsTheBacklogAndFailures(t *testing.T) {
	sv := newServer(&FlagData{Record: filepath.Join(t.TempDir(), "none.tsv")}, serving{every: 7 * 24 * time.Hour})
	now := time.Now()
	sv.state.Waiting = 9000
	sv.state.Rounds = []pageRound{{What: roundThumbnails, Began: now.Add(-time.Hour), Ended: now, Made: 160}}
	sv.state.History = []pagePoint{{now.AddDate(0, 0, -2).Format(time.DateOnly), 9600}, {now.AddDate(0, 0, -1).Format(time.DateOnly), 9300}, {now.Format(time.DateOnly), 9000}}
	sv.making.fail("/mnt/video/tv/Show - 01x01 - Broken.mkv", errors.New("ffmpeg <stopped>"))
	sv.making.start(waiting)

	page := httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	body := page.Body.String()
	for _, want := range []string{"Thumbnails: waiting", "BIFs: starting", "makes about <span class=\"ok\">160</span> an hour", "as the count falls", "<h2>Backlog</h2>", "fell about 300 a day over the last 2 days", "9,000 waiting</title>", "Show - 01x01 - Broken.mkv", "ffmpeg &lt;stopped&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not hold %q", want)
		}
	}
}

// TestServeFindsIncompleteThumbnails checks Jellyfin's sets as BIFs are upgraded: one missing its sheet is cut into no BIF in place of the one its
// video has, one well short of its video is still cut into a BIF for a video with none, and the page lists both.
func TestServeFindsIncompleteThumbnails(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	if err := os.Remove(filepath.Join(l.narrowThumbnails.Folder(l.Trickplay), "0.jpg")); err != nil {
		t.Fatal(err)
	}
	l.Picture(l.fresh, servertest.Picture{Codec: "h264", Width: 64, Height: 36, RunTime: time.Hour})
	set(t, l.Servers)
	if _, err := Make(); err != nil {
		t.Fatal(err)
	}
	cout.Out, cout.Err = io.Discard, io.Discard //nolint:reassign // alone puts them back

	sv := newServer(GetFlags(), serving{every: 7 * 24 * time.Hour, state: filepath.Join(t.TempDir(), "state.json")})
	sv.copyRound(t.Context(), io.Discard)

	c := sv.state.Counts
	if c == nil || c.Sets != 6 || c.Broken != 1 || c.Short != 1 || c.Long != 0 || c.Held != 1 || len(c.Bad) != 2 || c.Bad[0].Name() != "Show - 01x02 - Narrow.mkv" || c.Bad[1].Name() != "Show - 01x01 - Fresh.mkv" {
		t.Fatalf("the sets checked are %+v", c)
	}
	if _, err := os.Stat(l.bif(l.narrow, "Show - 01x02 - Narrow-320-10.bif")); err != nil {
		t.Errorf("the BIF beside the video whose thumbnails are missing a sheet was replaced: %v", err)
	}
	if _, err := os.Stat(l.bif(l.fresh, "Show - 01x01 - Fresh-64-10.bif")); err != nil {
		t.Errorf("no BIF was cut from the short thumbnails for the video with none: %v", err)
	}

	page := httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	body := page.Body.String()
	for _, want := range []string{"6 sets checked", "1 missing sheets", "1 short", "1</span> held back", "so 1 videos are held back", "<h2>Incomplete thumbnails</h2>", "its sheet is not there", "where Jellyfin has the video as 1h 00m long"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not hold %q", want)
		}
	}
}
