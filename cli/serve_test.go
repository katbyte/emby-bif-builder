package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/emby"
	"github.com/katbyte/emby-bif-builder/lib/jellyfin"
	"github.com/katbyte/emby-bif-builder/lib/plan"
	"github.com/katbyte/emby-bif-builder/lib/servertest"
	"github.com/katbyte/emby-bif-builder/lib/trickplay"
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
	// the episodes' BIFs are cut from their narrow thumbnails, so are as narrow, and wait on the thumbnails being made wider
	if n := c.Total.Narrow; n != 4 {
		t.Errorf("%d BIFs could be wider, want the 4 cut from narrow thumbnails", n)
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
	if body := page.Body.String(); page.Code != http.StatusOK || !strings.Contains(body, "Counting") || !strings.Contains(body, "Reading Jellyfin") || !strings.Contains(body, "Trickplays: starting") || !strings.Contains(body, "BIFs: starting") {
		t.Errorf("the page gave %d:\n%s", page.Code, body)
	}

	// what Jellyfin has shows as soon as it is read, and the cards still to be counted say how far the count has got
	sv.state.Jellyfin = &pageJellyfin{Videos: 47900, Widths: []pageCount{{"640", 38000, true, 0}, {"320", 9900, false, 0}}}
	sv.activity, sv.activityRead = jellyfin.Activity{Video: "/mnt/video/tv/Now.mkv", Since: time.Now().Add(-2 * time.Minute), Hour: 64, Day: 929, Ended: time.Now().Add(-time.Hour), How: "Cancelled", Took: 259 * time.Minute}, time.Now()
	sv.embyActivity = emby.Activity{Video: "/mnt/video/tv/Emby.mkv", Since: time.Now().Add(-time.Minute), Hour: 3, Day: 21, DayFailed: 2}
	sv.copying.start("reading the videos' folders")
	sv.copying.count(5099, 70584, 0)
	page = httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	body := page.Body.String()
	for _, want := range []string{"47,900 videos have them", "640 wide", "reading the videos&#39; folders: <span class=\"ok\">5,099</span> of 70,584", "<h2>Jellyfin making now</h2>", "<td class=\"name\">Now.mkv</td>", "<td><span class=\"ok\">64</span></td><td>929</td><td>cancelled ", "<h2>Emby making now</h2>", "<td class=\"name\">Emby.mkv</td>", "21, <span class=\"bad\">2 failed</span>", "BIFs · reading the videos&#39; folders 7%…"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not hold %q", want)
		}
	}
	if strings.Contains(body, "Not counted yet") || strings.Contains(body, "Reading Jellyfin") {
		t.Error("the page says nothing is counted")
	}
}

// TestServeDoesBothAtOnce starts both loops with BIFs due, and the trickplays start without waiting for the BIFs to be done. Then a click starts
// the BIFs again, a week early.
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
	if !both() {
		t.Errorf("the two loops did not both run: trickplays %q, BIFs %q, rounds %+v", sv.making.now("", time.Time{}).What, sv.copying.now("", time.Time{}).What, sv.state.Rounds)
	}

	rounds := func() int {
		sv.mu.Lock()
		defer sv.mu.Unlock()

		n := 0
		for _, r := range sv.state.Rounds {
			if r.What == roundBIFs {
				n++
			}
		}

		return n
	}
	run := httptest.NewRecorder()
	sv.routes().ServeHTTP(run, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/run/bifs", nil))
	for deadline := time.Now().Add(time.Minute); (rounds() < 2 || !sv.copying.now("", time.Time{}).Waiting()) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	loops.Wait()

	if run.Code != http.StatusAccepted || rounds() != 2 {
		t.Errorf("clicking run now got %d and %d BIF rounds, want %d and 2", run.Code, rounds(), http.StatusAccepted)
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
	sv.making.fail("/mnt/video/tv/B.mkv", errors.New("ffmpeg failed on /mnt/video/tv/B.mkv: cut short"))
	sv.making.fail("/mnt/video/tv/A.mkv", errors.New("the card failed again"))
	sv.copying.fail("/mnt/video/tv/A.mkv", errors.New("no room"))

	f := sv.state.Failures
	if len(f) != 3 || f[0].What != failedBIF || f[1].Video != "/mnt/video/tv/A.mkv" || f[1].Times != 2 || f[1].Err != "the card failed again" || f[1].First.After(f[1].Last) || f[2].Name() != "B.mkv" || f[2].Err != "ffmpeg failed on the video: cut short" {
		t.Errorf("the failures are %+v", f)
	}

	sv.making.made("/mnt/video/tv/A.mkv")
	if f := sv.state.Failures; len(f) != 2 || f[0].What != failedBIF || f[1].Name() != "B.mkv" {
		t.Errorf("once made, the failures are %+v, want A's BIF and B's thumbnails", f)
	}

	// every one is listed whole for going through, latest first
	list := httptest.NewRecorder()
	sv.routes().ServeHTTP(list, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/failed.tsv", nil))
	if lines := strings.Split(strings.TrimSpace(list.Body.String()), "\n"); len(lines) != 3 || !strings.HasPrefix(lines[0], "what\ttimes\t") || !strings.HasPrefix(lines[1], "BIF\t1\t") || !strings.Contains(lines[1], "\tnext BIF round\t/mnt/video/tv/A.mkv\tno room") || !strings.HasSuffix(lines[2], "\t/mnt/video/tv/B.mkv\tffmpeg failed on the video: cut short") {
		t.Errorf("the whole list is %q, want a heading, A's BIF and B's trickplay", lines)
	}

	sv.state.Failures = slices.Repeat([]pageFailure{{What: failedBIF, Video: "/mnt/video/tv/old.mkv"}}, keptFailures)
	for i := range 50 {
		sv.making.fail(fmt.Sprintf("/mnt/video/tv/%d.mkv", i), errors.New(strings.Repeat("x", 1000)))
	}
	if f := sv.state.Failures; len(f) != keptFailures || f[0].Name() != "49.mkv" || len(f[0].Err) > 410 {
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
		{What: roundTrickplays, Began: now.Add(-time.Hour), Ended: now, Made: 200},
		{What: roundTrickplays, Began: now.Add(-70 * time.Minute), Ended: now.Add(-65 * time.Minute), Made: 2, Stopped: true},
		{What: roundFailures, Began: now.Add(-2 * time.Hour), Ended: now.Add(-time.Hour), Made: 1},
		{What: roundTrickplays, Began: now.Add(-3 * time.Hour), Ended: now.Add(-150 * time.Minute), Made: 100},
		{What: roundTrickplays, Began: now.Add(-48 * time.Hour), Ended: now.Add(-47 * time.Hour), Made: 9000},
	}}
	if p := pace(s, now, 0, 0); p.PerHour != 200 || p.Fall != 0 || !p.Done.Equal(now.Add(12*time.Hour)) {
		t.Errorf("the pace is %+v, want 200 an hour and done in 12 hours", p)
	}

	// over the last week the count fell 300 a day, whatever it did before
	s.History = []pagePoint{{"2026-12-01", 100}}
	for i := range 8 {
		s.History = append(s.History, pagePoint{Day: now.AddDate(0, 0, i-7).Format(time.DateOnly), Waiting: 4500 - 300*i})
	}
	if p := pace(s, now, 0, 0); p.Fall != 300 || p.Days != 7 || !p.Done.Equal(now.Add(8*24*time.Hour)) {
		t.Errorf("the pace is %+v, want 300 a day over 7 days, done in 8", p)
	}

	if c := chart(s.History[:1], nil); c != nil {
		t.Errorf("a day alone was drawn: %+v", c)
	}
	c := chart(s.History, nil)
	if c == nil || c.Bottom != 0 || c.Top != 5000 || c.First != "1 Dec" || c.Last != "19 Dec" || len(c.Points) != 9 || !strings.HasPrefix(c.Line, "M8.0,149.1 L") || c.DotY != "82.9" {
		t.Errorf("the chart is %+v", c)
	}
	for _, s := range []struct{ least, most, bottom, top int }{{239_438, 252_000, 230_000, 260_000}, {0, 5000, 0, 5000}, {2400, 4500, 2000, 5000}, {400, 400, 400, 401}} {
		if bottom, top := scale(s.least, s.most); bottom != s.bottom || top != s.top {
			t.Errorf("scale(%d, %d) = %d to %d, want %d to %d", s.least, s.most, bottom, top, s.bottom, s.top)
		}
	}
}

// The backlog is counted each hour too, for six months, and the chart draws those after the days before them, each where it falls in time.
func TestTheBacklogEachHour(t *testing.T) {
	start := time.Date(2026, 12, 21, 10, 0, 0, 0, time.Local)

	var h []pageHour
	h = hourly(h, start, 900)
	h = hourly(h, start.Add(10*time.Minute), 890)
	if len(h) != 1 || h[0].Waiting != 890 || !h[0].At.Equal(start.Add(10*time.Minute)) {
		t.Errorf("a count soon after another is %+v, want it in the other's place", h)
	}
	kept := h
	h = hourly(h, start.Add(time.Hour), 880)
	if len(h) != 2 || len(kept) != 1 || kept[0].Waiting != 890 {
		t.Errorf("an hour on the counts are %+v, and those the page may be reading %+v", h, kept)
	}
	for i := range 190 * 24 {
		h = hourly(h, start.Add(time.Duration(i+2)*time.Hour), 800)
	}
	if oldest := h[0].At; h[len(h)-1].At.Sub(oldest) > keptHourly {
		t.Errorf("counts from %s kept, more than six months before the latest", oldest)
	}

	// two days counted once each, then today each hour from 10:00: the days before stand at their middles, and today's own count is left to the hours
	days := []pagePoint{{"2026-12-19", 1000}, {"2026-12-20", 950}, {"2026-12-21", 880}}
	hours := []pageHour{{start, 900}, {start.Add(time.Hour), 890}, {start.Add(2 * time.Hour), 880}}
	c := chart(days, hours)
	if c == nil || c.First != "19 Dec" || c.Last != "21 Dec" || strings.Count(c.Line, "L") != 4 || c.DotX != "992.0" {
		t.Fatalf("the chart is %+v, want 5 counts from 19 Dec to 21 Dec", c)
	}
	// 19 Dec 12:00 to 21 Dec 12:00 is 48 hours across 984: 21 Dec 10:00 is 46 hours in
	if !strings.Contains(c.Line, "L951.0,") {
		t.Errorf("the line is %q, want the first hour 46 hours in, at 951.0", c.Line)
	}
	if len(c.Points) != 3 || c.Points[0].X != "0.0" || c.Points[2].Day != "21 Dec" || c.Points[2].Waiting != 880 {
		t.Errorf("the strips are %+v, want one a day from the left edge, today's with its last count", c.Points)
	}
	if c := chart(nil, hours[:1]); c != nil {
		t.Errorf("one hour alone was drawn: %+v", c)
	}
}

// TestThePageShowsTheBacklogAndFailures draws the page with a backlog kept a few days and a video failing.
func TestThePageShowsTheBacklogAndFailures(t *testing.T) {
	sv := newServer(&FlagData{Record: filepath.Join(t.TempDir(), "none.tsv")}, serving{every: 7 * 24 * time.Hour})
	now := time.Now()
	sv.state.Waiting = 9000
	sv.state.Rounds = []pageRound{{What: roundTrickplays, Began: now.Add(-time.Hour), Ended: now, Made: 160}}
	sv.state.History = []pagePoint{{now.AddDate(0, 0, -2).Format(time.DateOnly), 9600}, {now.AddDate(0, 0, -1).Format(time.DateOnly), 9300}, {now.Format(time.DateOnly), 9000}}
	sv.making.fail("/mnt/video/tv/Show - 01x01 - Broken.mkv", errors.New("ffmpeg <stopped>"))
	sv.making.start(waiting)

	page := httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	body := page.Body.String()
	for _, want := range []string{"Trickplays: waiting", "BIFs: starting", "ebb <span class=\"ok\">160</span>", "all made</td><td>around", "<h2>Backlog</h2>", "fell about 300 a day over the last 2 days", "9,000 waiting</title>", "Show - 01x01 - Broken.mkv", "ffmpeg &lt;stopped&gt;"} {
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
	for _, want := range []string{"1 missing sheets", "1 short", "1</span> held back", "so 1 videos are held back", "<h2>Incomplete trickplays</h2>", "its sheet is not there", "where Jellyfin has the video as 1h 00m long"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not hold %q", want)
		}
	}
}

// The workers take each video once: one being made is not taken again when the queue is filled anew, nor one made, while one that failed may be.
// Once all are taken a worker waits for the next filling, or for ebb to stop.
func TestTheQueue(t *testing.T) {
	a, b, c := jellyfin.Video{ID: "a"}, jellyfin.Video{ID: "b"}, jellyfin.Video{ID: "c"}
	q := newQueue()
	q.fill([]jellyfin.Video{a, b}, map[string]bool{"b": true})
	if q.size() != 2 || !q.jellyfinFailed("b") || q.jellyfinFailed("a") {
		t.Errorf("the queue holds %d, Jellyfin failed on b %t and a %t", q.size(), q.jellyfinFailed("b"), q.jellyfinFailed("a"))
	}

	take := func(want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if v, ok := q.next(ctx); !ok || v.ID != want {
			t.Fatalf("took %q (%t), want %q", v.ID, ok, want)
		}
	}
	take("a")
	q.done(a, false)
	take("b")

	// filled again while b is being made: a is made and b is being made, so c is next
	q.fill([]jellyfin.Video{a, b, c}, nil)
	take("c")
	q.done(c, true)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if v, ok := q.next(ctx); ok {
		t.Errorf("took %q with none left, want to wait", v.ID)
	}

	// a worker waiting is woken by the next filling, and c, which failed, may be taken again
	go func() {
		time.Sleep(50 * time.Millisecond)
		q.fill([]jellyfin.Video{a, b, c}, nil)
	}()
	take("c")
}

// A video ebb failed on waits a day before it is tried again, so the same hard ones do not go first every hour and after every restart. One that
// fails again waits twice as long each time, and at most a week.
func TestFailuresWaitLonger(t *testing.T) {
	now := time.Now()
	failures := []pageFailure{
		{What: failedTrickplay, Video: "/v/recent.mkv", Times: 1, Last: now.Add(-time.Hour)},
		{What: failedTrickplay, Video: "/v/old.mkv", Times: 1, Last: now.Add(-25 * time.Hour)},
		{What: failedTrickplay, Video: "/v/twice.mkv", Times: 2, Last: now.Add(-25 * time.Hour)},
		{What: failedTrickplay, Video: "/v/twice-due.mkv", Times: 2, Last: now.Add(-49 * time.Hour)},
		{What: failedTrickplay, Video: "/v/often.mkv", Times: 40, Last: now.Add(-6 * 24 * time.Hour)},
		{What: failedTrickplay, Video: "/v/often-due.mkv", Times: 40, Last: now.Add(-8 * 24 * time.Hour)},
		{What: failedBIF, Video: "/v/bif.mkv", Times: 1, Last: now.Add(-time.Hour)},
	}
	want := map[string]bool{"/v/recent.mkv": true, "/v/twice.mkv": true, "/v/often.mkv": true}
	if got := lately(failures, now); !maps.Equal(got, want) {
		t.Errorf("waiting are %v, want %v", got, want)
	}

	for times, want := range map[int]time.Duration{0: 24 * time.Hour, 1: 24 * time.Hour, 2: 48 * time.Hour, 3: 96 * time.Hour, 4: 7 * 24 * time.Hour, 9: 7 * 24 * time.Hour} {
		if got := (pageFailure{Times: times, Last: now}).Retry().Sub(now); got != want {
			t.Errorf("failed %d times, it waits %v, want %v", times, got, want)
		}
	}
	if f := failures; f[0].Next() != shortWhen(now.Add(23*time.Hour)) || f[1].Next() != "due" || f[6].Next() != "next BIF round" {
		t.Errorf("the next tries are %q, %q and %q", f[0].Next(), f[1].Next(), f[6].Next())
	}
}

// The page lists the videos being made, with how far ffmpeg has got through each, and drops each once done.
func TestThePageShowsWhatIsBeingMade(t *testing.T) {
	sv := newServer(&FlagData{Record: filepath.Join(t.TempDir(), "none.tsv")}, serving{every: 24 * time.Hour})
	u := sv.making.begin("/mnt/video/tv/Show/Show - 01x01 - Long.mkv", 280)
	u.set(70)
	sv.making.end(sv.making.begin("/mnt/video/tv/Show/Show - 01x02 - Done.mkv", 10))

	page := httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	body := page.Body.String()
	for _, want := range []string{"<h2>Making now</h2>", "Show - 01x01 - Long.mkv", "70 of about 280", "width:25%", "no thumbnail for 10 minutes"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not hold %q", want)
		}
	}
	if strings.Contains(body, "Done.mkv") {
		t.Error("the page lists a video no longer being made")
	}
}

// The counts are given as soon as the videos are read, before any BIF is upgraded, so the page need not wait hours for them; those once done
// replace them.
func TestTheCountsComeFirst(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	l.Size(l.film, 54, 40)
	set(t, l.Servers)
	if _, err := Make(); err != nil {
		t.Fatal(err)
	}
	cout.Out, cout.Err = io.Discard, io.Discard //nolint:reassign // alone puts them back

	var given []*tallies
	watched := &live{}
	_, last, err := copyBIFs(withLive(t.Context(), watched), GetFlags(), io.Discard, copyRun{upgrade: true, count: true, sets: true, counted: func(c *tallies) { given = append(given, c) }})
	if err != nil {
		t.Fatal(err)
	}
	// the read once the BIFs are upgraded is named as a count again, not as the round starting over
	if watched.what != "counting again, reading the BIFs" {
		t.Errorf("the round ended on %q, want the BIFs read as counting again", watched.what)
	}
	// once as soon as the folders are read, and again once Jellyfin's sets are checked
	if len(given) != 2 || given[0].sets != 0 || given[1].sets == 0 {
		t.Fatalf("the counts were given %d times, want twice: as read, then with the sets checked", len(given))
	}
	for _, c := range given {
		if c.total.copyable != 2 || c.total.upgradable != 2 {
			t.Errorf("the counts before upgrading are %+v, want 2 to copy and 2 to upgrade, as read", c.total)
		}
	}
	if last == nil || last.total.copyable != 0 || last.total.upgradable != 0 {
		t.Errorf("the last counts are %+v, want none left to copy or upgrade", last)
	}
}

// Thumbnails are made all the time, not an hour at a time: each hour is a round on the page, the videos are read again, and one made is not
// made again.
func TestServeMakesThumbnailsWithoutStopping(t *testing.T) {
	for _, p := range []string{"ffmpeg", "djpeg", "cjpeg"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " is not installed")
		}
	}

	alone(t)
	hour := checkEvery
	checkEvery = 300 * time.Millisecond
	t.Cleanup(func() { checkEvery = hour })

	s := servertest.New(t)
	s.JellyfinSettings(`<Interval>10000</Interval><WidthResolutions><int>320</int></WidthResolutions><TileWidth>2</TileWidth><TileHeight>2</TileHeight><Qscale>2</Qscale><JpegQuality>90</JpegQuality><ProcessThreads>1</ProcessThreads>`)
	made := s.Episode("tv/Show/Show - 01x01 - Made.mkv")
	s.Picture(made, servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, AspectRatio: "16:9", FrameRate: 25, RunTime: 35 * time.Second})
	out, err := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25:duration=35", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-f", "matroska", s.Local(made)).CombinedOutput() //nolint:gosec // the test's own video, in its own folder
	if err != nil {
		t.Fatalf("making the video: %v: %s", err, out)
	}
	set(t, s)
	if _, err := Make(); err != nil {
		t.Fatal(err)
	}
	cout.Out, cout.Err = io.Discard, io.Discard //nolint:reassign // alone puts them back

	sv := newServer(GetFlags(), serving{every: 7 * 24 * time.Hour, state: filepath.Join(t.TempDir(), "state.json")})
	ctx, cancel := context.WithCancel(t.Context())
	var loop sync.WaitGroup
	loop.Go(func() { sv.sheetsLoop(ctx, io.Discard) })

	// several hours go by once it is made, each reading the videos again
	rounds := func() (made, failed, hours int) {
		sv.mu.Lock()
		defer sv.mu.Unlock()
		for _, r := range sv.state.Rounds {
			made, failed, hours = made+r.Made, failed+r.Failed, hours+1
		}

		return made, failed, hours
	}
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if n, _, _ := rounds(); n > 0 {
			break
		}
	}
	time.Sleep(4 * checkEvery)
	cancel()
	loop.Wait()

	if n, failed, hours := rounds(); n != 1 || failed != 0 || hours != 1 {
		t.Errorf("made %d and failed %d over %d rounds, want the one made once, and hours with nothing done left out: %+v", n, failed, hours, sv.state.Rounds[:min(2, len(sv.state.Rounds))])
	}
	if r := sv.state.Rounds[0]; r.What != roundTrickplays || r.Mended != 0 {
		t.Errorf("the round is %+v", r)
	}
	// the one made is no longer waiting, though Jellyfin has yet to find it
	if sv.state.Waiting != 0 || sv.state.Unfound != 1 || sv.state.Films != 1 || sv.state.UnfoundFilms != 1 || len(sv.state.History) != 1 || len(sv.state.Hourly) != 1 || sv.state.Jellyfin == nil {
		t.Errorf("%d waiting and %d for Jellyfin to find, history %+v, Jellyfin's %+v, want the one made counted as made, not waiting", sv.state.Waiting, sv.state.Unfound, sv.state.History, sv.state.Jellyfin)
	}
	if w := sv.making.underWay(); len(w) != 0 {
		t.Errorf("still being made: %+v", w)
	}
}

// A library holds a hundred odd widths of a handful each: the page names the few most common and counts the rest as one.
func TestTheRareWidthsAreFolded(t *testing.T) {
	sv := newServer(&FlagData{Size: 640}, serving{})

	got := sv.widths(map[string]int{"640": 800, "320": 50, "512": 40, "544": 30, "638": 3, "272": 2, "300": 1})
	want := []pageCount{{"640", 800, true, 0}, {"320", 50, false, 0}, {"512", 40, false, 0}, {"544", 30, false, 0}, {"", 6, false, 3}}
	if !slices.Equal(got, want) {
		t.Errorf("the widths are %+v, want %+v", got, want)
	}

	// one more than are named is shown as it is, not as one other width
	if got := sv.widths(map[string]int{"640": 9, "320": 5, "512": 4, "544": 3, "638": 1}); len(got) != 5 || got[4].Others != 0 {
		t.Errorf("five widths are %+v, want each named", got)
	}
}

// The time left on each step comes from its pace lately, counting the part done of each video being made, so it moves as they go.
func TestTheTimeLeft(t *testing.T) {
	l := &live{}
	l.start("making")
	l.since = time.Now().Add(-30 * time.Minute)
	l.count(5, 105, 0)
	u := l.begin("/v/a.mkv", 100)
	u.set(50)

	// 5.5 done in half an hour is 11 an hour, and the 99.5 left take about 9 hours
	n := l.now("Thumbnails", time.Time{})
	if n.PerHour < 10.9 || n.PerHour > 11.1 || n.Left < 9*time.Hour || n.Left > 9*time.Hour+5*time.Minute {
		t.Errorf("%.2f an hour with %s left, want 11 an hour and about 9 hours left", n.PerHour, n.Left)
	}

	// a step only just begun has no pace yet
	l.start("reading the BIFs")
	if n := l.now("BIFs", time.Time{}); n.PerHour != 0 || n.Left != 0 {
		t.Errorf("a step just begun has %.2f an hour and %s left, want none", n.PerHour, n.Left)
	}

	for d, want := range map[time.Duration]string{20 * time.Second: "a minute", 40 * time.Minute: "40 minutes", 30 * time.Hour: "30 hours", 9 * 24 * time.Hour: "9 days", 275 * 24 * time.Hour: "9 months", 3 * 365 * 24 * time.Hour: "3 years"} {
		if got := about(d); got != want {
			t.Errorf("about %s is %q, want %q", d, got, want)
		}
	}
}

// The finish date counts what Jellyfin makes of its own, as well as ebb.
func TestThePaceCountsJellyfin(t *testing.T) {
	now := time.Now()
	p := pace(pageState{Waiting: 1200}, now, 40, 24*60)
	if p.PerHour != 40 || p.Jellyfin != 60 || !p.Done.Equal(now.Add(12*time.Hour)) {
		t.Errorf("the pace is %+v, want ebb's 40 and Jellyfin's 60 an hour, done in 12 hours", p)
	}
}

// Counts kept by an older ebb have no count of BIFs that could be wider, so the page says it is still to come rather than none.
func TestOldCountsLackTheUpgrades(t *testing.T) {
	sv := newServer(&FlagData{Record: filepath.Join(t.TempDir(), "none.tsv")}, serving{every: 24 * time.Hour})
	sv.state.Counts = &pageCounts{Total: pageLibrary{With: 5, Without: 1}, Libraries: []pageLibrary{{Name: "TV", With: 5, Without: 1}}}

	page := httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if body := page.Body.String(); strings.Count(body, `title="counted at the next BIF round">…</td>`) != 3 {
		t.Errorf("the page does not say on the card, the library and the total that the upgrades are still to be counted:\n%s", body)
	}

	sv.state.Counts.Total.Narrow, sv.state.Counts.Total.NarrowCounted = 3, true
	page = httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if body := page.Body.String(); !strings.Contains(body, `<td class="mid">3</td></tr>`) {
		t.Error("the page does not give the 3 BIFs that could be wider")
	}
}

// Each task's button says what it is doing, and the window behind it what the task printed, in colour, from the last line the page had.
func TestTheTaskButtons(t *testing.T) {
	alone(t)
	cout.Out = io.Discard

	sv := newServer(&FlagData{Record: filepath.Join(t.TempDir(), "none.tsv")}, serving{every: 24 * time.Hour})
	sv.making.start("making")
	u := sv.making.begin("/mnt/video/tv/Show - 01x01.mkv", 100)
	defer sv.making.end(u)
	sv.copying.start(waiting)

	w := taskWriter{out: io.Discard, log: sv.making.log}
	say(w, paint(quiet, "reading the videos Jellyfin has no thumbnails of"))
	ctx := withLive(t.Context(), sv.making)
	printerOf(ctx).Printf("%s %s\n", paint(good, "made"), paint("bold", "Show <1> & 2.mkv"))

	ask := func(query string) tasksReply {
		t.Helper()
		got := httptest.NewRecorder()
		sv.routes().ServeHTTP(got, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/tasks"+query, nil))
		var r tasksReply
		if err := json.NewDecoder(got.Body).Decode(&r); err != nil {
			t.Fatal(err)
		}

		return r
	}

	r := ask("?task=trickplays&from=0")
	if len(r.Tasks) != 2 || r.Tasks[0].Label != "trickplays · making 1…" || !r.Tasks[0].Busy || r.Tasks[1].Label != "BIFs · waiting" || r.Tasks[1].Busy || r.Tasks[0].CanRun || !r.Tasks[1].CanRun {
		t.Errorf("the buttons are %+v, want trickplays making 1 and BIFs waiting", r.Tasks)
	}
	want := []string{`<span class="t-gray">reading the videos Jellyfin has no thumbnails of</span>`, `<span class="t-green">made</span> <span class="t-bold">Show &lt;1&gt; &amp; 2.mkv</span>`}
	if r.End != 2 || !slices.Equal(r.Lines, want) {
		t.Errorf("the lines are %q to %d, want %q to 2", r.Lines, r.End, want)
	}
	if r = ask("?task=trickplays&from=2"); len(r.Lines) != 0 || r.End != 2 {
		t.Errorf("asked from the last line, the lines are %q to %d, want none", r.Lines, r.End)
	}
	if r = ask(""); len(r.Lines) != 0 {
		t.Errorf("asked for no task's lines, they are %q", r.Lines)
	}

	// only the latest are kept, and one asked from before them gets all there are
	for i := range keptLines + 10 {
		sv.making.log.add(fmt.Sprintf("line %d\n", i))
	}
	if r = ask("?task=trickplays&from=1"); len(r.Lines) != keptLines || r.Lines[0] != "line 10" || r.End != keptLines+12 {
		t.Errorf("long after, %d lines from %q to %d, want the last %d", len(r.Lines), r.Lines[0], r.End, keptLines)
	}
}

// The Library card's trickplays move on from the last count as Jellyfin's database has fewer to make, and with the sets ebb made that Jellyfin has
// yet to find. Counts kept by an older ebb move on from the first hourly read after.
func TestTheTrickplaysMoveOn(t *testing.T) {
	c := &pageCounts{Total: pageLibrary{With: 900, Without: 100, JellyfinFound: 400}, Films: 600}
	if got := trickplaysNow(c, pageState{Films: 550, UnfoundFilms: 30}); got.Have != 480 || got.Missing != 520 {
		t.Errorf("the trickplays are %+v, want 480 have and 520 missing: 50 made by Jellyfin and 30 by ebb", got)
	}
	if got := fromNow(c, 550); got != c {
		t.Errorf("counts that have films waiting were changed: %+v", got)
	}

	old := &pageCounts{Total: c.Total}
	if got := trickplaysNow(old, pageState{Films: 550, UnfoundFilms: 30}); got.Have != 400 || got.Missing != 600 {
		t.Errorf("from an older ebb's counts before an hourly read the trickplays are %+v, want them as counted", got)
	}

	moved := fromNow(old, 550)
	if old.Films != 0 {
		t.Error("the counts the page may be reading were changed in place")
	}
	if got := trickplaysNow(moved, pageState{Films: 550, UnfoundFilms: 30}); got.Have != 430 || got.Missing != 570 {
		t.Errorf("from an older ebb's counts after an hourly read the trickplays are %+v, want 430 have and 570 missing: the 30 ebb made", got)
	}
	if got := trickplaysNow(moved, pageState{Films: 500, UnfoundFilms: 40}); got.Have != 490 || got.Missing != 510 {
		t.Errorf("an hour later the trickplays are %+v, want 490 have and 510 missing: 50 more found by Jellyfin and 10 more made by ebb", got)
	}
	if got := fromNow(nil, 550); got != nil {
		t.Errorf("no counts became %+v", got)
	}
}

// The record says which sets ebb made of videos Jellyfin had none of. Those still waiting are counted, read once, and the rest forgotten.
func TestEbbsSetsJellyfinHasYetToFind(t *testing.T) {
	record := filepath.Join(t.TempDir(), "changes.tsv")
	line := func(what, folder, why string) string {
		return "2026-12-20T11:04:32-07:00\t" + what + "\t/trickplay/" + folder[:2] + "/" + folder + "/640 - 10x10\t" + why + "\n"
	}
	const (
		film    = "f9e3f042-353e-880e-c138-dabf74428c03"
		extra   = "0a4ed890-7639-4a7c-ab2d-a2a82725c111"
		found   = "1b2c3d4e-0000-0000-0000-000000000000"
		widened = "2c3d4e5f-0000-0000-0000-000000000000"
	)
	text := line("made", film, noThumbnailsOf+"/mnt/video/tv/Show - 01x01.mkv") + line("made", extra, noThumbnailsOf+"/mnt/video/tv/trailer.mkv") +
		line("made", found, noThumbnailsOf+"/mnt/video/tv/Show - 01x02.mkv") + line("made", widened, narrowerOf+"/mnt/video/tv/Show - 01x03.mkv") +
		"2026-12-20T11:05:00-07:00\twrote\t/mnt/video/tv/Show - 01x01-640-10.bif\tno BIF\n"
	if err := os.WriteFile(record, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	sv := newServer(&FlagData{Record: record}, serving{every: 24 * time.Hour})
	videos := []jellyfin.Video{{ID: strings.ToUpper(film), Type: "Episode"}, {ID: strings.ToUpper(extra), Type: "Trailer"}, {ID: "AAAA", Type: "Movie"}, {ID: strings.ToUpper(widened), Type: "Episode", Thumbnails: []trickplay.Info{{Width: 320}}}}
	if unfound, films, waiting := sv.notFound(videos); unfound != 2 || films != 1 || waiting != 2 {
		t.Errorf("%d of ebb's to find, %d of them films and episodes, of %d waiting; want 2, 1 and 2", unfound, films, waiting)
	}
	if len(sv.unfound) != 2 || sv.unfound[found] {
		t.Errorf("ebb's sets to find are %v, want the one Jellyfin found forgotten", sv.unfound)
	}

	// Jellyfin finds the film's, and a line half written is read once it is whole
	if err := os.WriteFile(record, []byte(text+"2026-12-20T11:06:00-07:00\tmade\t/trickplay/ab/ab"), 0o600); err != nil {
		t.Fatal(err)
	}
	if unfound, films, _ := sv.notFound(videos[1:]); unfound != 1 || films != 0 {
		t.Errorf("once Jellyfin found the film's, %d to find and %d films; want the trailer's alone", unfound, films)
	}
}

// TestRunNow starts a waiting task from its window's button, leaves one at work alone, and lets no other site's page start one.
func TestRunNow(t *testing.T) {
	sv := newServer(&FlagData{}, serving{every: 24 * time.Hour})
	sv.making.start("making")
	sv.copying.start(waiting)

	post := func(path, from string) int {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://ebb.example/"+path, nil)
		if from != "" {
			r.Header.Set("Sec-Fetch-Site", from)
		}
		got := httptest.NewRecorder()
		sv.routes().ServeHTTP(got, r)

		return got.Code
	}

	if code := post("run/bifs", "cross-site"); code != http.StatusForbidden {
		t.Errorf("another site's page starting the BIFs got %d, want %d", code, http.StatusForbidden)
	}
	if len(sv.copying.wake) != 0 {
		t.Fatal("another site's page started the BIFs")
	}

	if code := post("run/bifs", "same-origin"); code != http.StatusAccepted {
		t.Errorf("starting the waiting BIFs got %d, want %d", code, http.StatusAccepted)
	}
	if code := post("run/bifs", ""); code != http.StatusAccepted || len(sv.copying.wake) != 1 {
		t.Errorf("starting them twice got %d with %d starts waiting, want %d with 1", code, len(sv.copying.wake), http.StatusAccepted)
	}

	// the round begins, which spends the click
	sv.copying.start("upgrading")
	if len(sv.copying.wake) != 0 {
		t.Error("a click from before the round began is still waiting to start another")
	}
	if code := post("run/bifs", "same-origin"); code != http.StatusConflict || len(sv.copying.wake) != 0 {
		t.Errorf("starting the BIFs at work got %d, want %d and nothing started", code, http.StatusConflict)
	}
	if code := post("run/trickplays", "same-origin"); code != http.StatusConflict {
		t.Errorf("starting the trickplays at work got %d, want %d", code, http.StatusConflict)
	}
	if code := post("run/nothing", "same-origin"); code != http.StatusNotFound {
		t.Errorf("starting a task there is not got %d, want %d", code, http.StatusNotFound)
	}
}

// TestOldNamesMoveOver reads the rounds and failures an older ebb kept under their new names.
func TestOldNamesMoveOver(t *testing.T) {
	state := filepath.Join(t.TempDir(), "serve.json")
	if err := os.WriteFile(state, []byte(`{"rounds":[{"what":"Jellyfin's thumbnails"},{"what":"Emby's BIFs"}],"failures":[{"what":"thumbnails","video":"/v/a.mkv"},{"what":"BIF","video":"/v/b.mkv"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	sv := newServer(&FlagData{}, serving{state: state})
	if err := sv.load(); err != nil {
		t.Fatal(err)
	}
	if r, f := sv.state.Rounds, sv.state.Failures; r[0].What != roundTrickplays || r[1].What != roundBIFs || f[0].What != failedTrickplay || f[1].What != failedBIF {
		t.Errorf("the rounds are %+v and failures %+v, want them under today's names", r, f)
	}
}

// A video ebb makes a trickplay of gets its BIF at once, in place of a narrower one, and the page's counts move with it.
func TestServeCutsTheBIFAsItMakesTheTrickplay(t *testing.T) {
	for _, p := range []string{"ffmpeg", "djpeg", "cjpeg"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " is not installed")
		}
	}

	alone(t)
	hour := checkEvery
	checkEvery = 300 * time.Millisecond
	t.Cleanup(func() { checkEvery = hour })

	s := servertest.New(t)
	s.JellyfinSettings(`<Interval>10000</Interval><WidthResolutions><int>640</int></WidthResolutions><TileWidth>2</TileWidth><TileHeight>2</TileHeight><Qscale>2</Qscale><JpegQuality>90</JpegQuality><ProcessThreads>1</ProcessThreads>`)
	s.Library("TV", "tvshows", "tv")
	made := s.Episode("tv/Show/Show - 01x01 - Made.mkv")
	s.Picture(made, servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, AspectRatio: "16:9", FrameRate: 25, RunTime: 35 * time.Second})
	out, err := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25:duration=35", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-f", "matroska", s.Local(made)).CombinedOutput() //nolint:gosec // the test's own video, in its own folder
	if err != nil {
		t.Fatalf("making the video: %v: %s", err, out)
	}
	old := s.BIF(made, "Show - 01x01 - Made-160-10.bif", 160, 90, 4)
	record := set(t, s)
	if _, err := Make(); err != nil {
		t.Fatal(err)
	}
	cout.Out, cout.Err = io.Discard, io.Discard //nolint:reassign // alone puts them back

	sv := newServer(GetFlags(), serving{every: 7 * 24 * time.Hour, cutBIFs: true, state: filepath.Join(t.TempDir(), "state.json")})
	tv := pageLibrary{Name: "TV", Episodes: 1, With: 1, Narrow: 1, NarrowCounted: true}
	sv.state.Counts = &pageCounts{Libraries: []pageLibrary{tv}, Total: tv, BIFs: 1, Widths: []pageCount{{Name: "160", N: 1}}, Size: 640}
	var said strings.Builder
	ctx, cancel := context.WithCancel(t.Context())
	var loop sync.WaitGroup
	loop.Go(func() { sv.sheetsLoop(ctx, taskWriter{out: io.Discard, log: sv.making.log}) })

	bifs := func() int {
		sv.mu.Lock()
		defer sv.mu.Unlock()
		n := 0
		for _, r := range sv.state.Rounds {
			n += r.BIFs
		}

		return n
	}
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline) && bifs() == 0; {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	loop.Wait()
	lines, _ := sv.making.log.since(0)
	said.WriteString(strings.Join(lines, "\n"))

	cut := filepath.Join(filepath.Dir(s.Local(made)), "Show - 01x01 - Made-640-10.bif")
	if info := servertest.Read(t, cut); info.Width != 640 || info.Frames != 4 || !strings.HasPrefix(info.Note, "jellyfin ") {
		t.Errorf("the BIF cut holds %+v, want ebb's 4 thumbnails 640 wide", info)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("the narrower BIF was left beside it")
	}
	if n := bifs(); n != 1 {
		t.Errorf("the rounds count %d BIFs cut, want 1", n)
	}
	if !strings.Contains(said.String(), "upgraded Show - 01x01 - Made-640-10.bif") {
		t.Errorf("the maker did not say the BIF was cut:\n%s", said.String())
	}
	kept := strings.Join(recorded(t, record), "\n")
	has := func(what, path string) bool { return strings.Contains(kept, "\t"+what+"\t"+path+"\t") }
	if !has("replaced", cut) && !has("wrote", cut) || !has("removed", old) {
		t.Errorf("the record does not have the BIF written and the old one removed:\n%s", kept)
	}

	c := sv.state.Counts
	if c.BIFs != 1 || c.Total.With != 1 || c.Total.Narrow != 0 || c.Libraries[0].Narrow != 0 || !slices.Equal(c.Widths, []pageCount{{Name: "640", N: 1, Good: true}}) {
		t.Errorf("the counts are %+v, want the one BIF 640 wide and none narrow", c)
	}
}

// Each BIF cut as its trickplay is made moves the page's counts on, and a BIF round's counts get back those cut after its read, not those before.
func TestTheBIFsCutMoveTheCounts(t *testing.T) {
	a := pageLibrary{Name: "A", With: 10, Without: 5, ToCopy: 2, ToUpgrade: 3, Narrow: 4, NarrowCounted: true}
	b := pageLibrary{Name: "B", With: 1, Without: 1, NarrowCounted: true}
	total := pageLibrary{Name: "total", With: 11, Without: 6, ToCopy: 2, ToUpgrade: 3, Narrow: 4, NarrowCounted: true}
	c := &pageCounts{Libraries: []pageLibrary{a, b}, Total: total, BIFs: 12, Widths: []pageCount{{"640", 6, true, 0}, {"320", 4, false, 0}, {"512", 1, false, 0}, {"544", 1, false, 0}, {"", 3, false, 2}}, Size: 640}

	// a video with no BIF that the BIF round would have copied, then one whose 320-wide BIF it would have upgraded, then one of a rare width
	moved := c.withCut(bifCut{Library: "A", Was: plan.Make, Width: 640, Wide: 640})
	moved = moved.withCut(bifCut{Library: "A", Was: plan.Upgrade, Had: []int{320}, Width: 640, Wide: 640})
	moved = moved.withCut(bifCut{Library: "A", Had: []int{300, 0}, Width: 640, Wide: 640})
	if got := moved.Libraries[0]; got.With != 11 || got.Without != 4 || got.ToCopy != 1 || got.ToUpgrade != 2 || got.Narrow != 2 {
		t.Errorf("library A is %+v, want one more with a BIF, one less to copy and to upgrade, and two less narrow", got)
	}
	if got := moved.Total; got.With != 12 || got.Without != 5 || got.Narrow != 2 {
		t.Errorf("the total is %+v", got)
	}
	if moved.Libraries[1] != b {
		t.Errorf("library B moved: %+v", moved.Libraries[1])
	}
	if want := []pageCount{{"640", 9, true, 0}, {"320", 3, false, 0}, {"512", 1, false, 0}, {"544", 1, false, 0}, {"", 2, false, 2}}; moved.BIFs != 12 || !slices.Equal(moved.Widths, want) {
		t.Errorf("%d BIFs by width %+v, want 12 by %+v: the one that could not be read is gone", moved.BIFs, moved.Widths, want)
	}
	if c.Total.With != 11 || c.Libraries[0].With != 10 || c.Widths[0].N != 6 {
		t.Error("the counts the page may be reading were changed in place")
	}

	// a width with none left goes, and one not named is added
	if got := (&pageCounts{Widths: []pageCount{{"320", 1, false, 0}}, Size: 640}).withCut(bifCut{Had: []int{320}, Width: 640, Wide: 640}).Widths; !slices.Equal(got, []pageCount{{"640", 1, true, 0}}) {
		t.Errorf("the widths are %+v, want the one 640 wide", got)
	}

	sv := newServer(&FlagData{Size: 640}, serving{state: filepath.Join(t.TempDir(), "state.json")})
	read := time.Now()
	sv.rounding = true
	sv.state.Counts = &pageCounts{}
	sv.bifAsMade("/v/before.mkv", &bifCut{At: read.Add(-time.Minute), Library: "A", Width: 640, Wide: 640}, nil)
	sv.bifAsMade("/v/after.mkv", &bifCut{At: read.Add(time.Minute), Library: "A", Width: 640, Wide: 640}, nil)
	sv.countsRead(&tallies{libraries: []libraryLine{{name: "A", with: 20, without: 5}}, total: libraryCounts{with: 20, without: 5}, bifs: 20, widths: map[string]int{"640": 20}, read: read})
	if got := sv.state.Counts.Total; got.With != 21 || got.Without != 4 || len(sv.cuts) != 1 {
		t.Errorf("the round's counts are %+v with %d cuts kept, want the one cut after its read put back", got, len(sv.cuts))
	}

	// a cut that failed is listed, and drops off once one goes in
	sv.bifAsMade("/v/failed.mkv", nil, errors.New("no room"))
	if len(sv.state.Failures) != 1 || sv.state.Failures[0].What != failedBIF {
		t.Errorf("the failures are %+v, want the BIF that failed", sv.state.Failures)
	}
	sv.bifAsMade("/v/failed.mkv", &bifCut{At: time.Now(), Width: 640, Wide: 640}, nil)
	if len(sv.state.Failures) != 0 {
		t.Errorf("the failures are %+v, want none once its BIF went in", sv.state.Failures)
	}
}

// The page counts the sets ebb made that Jellyfin's log says it then began making again itself, each once, as the work wasted it is.
func TestJellyfinMakingEbbsSetsAgain(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "data", "jellyfin.db")
	if err := os.MkdirAll(filepath.Join(dir, "log"), 0o750); err != nil {
		t.Fatal(err)
	}
	const (
		again  = "aaaaaaaa-0000-0000-0000-000000000001"
		first  = "aaaaaaaa-0000-0000-0000-000000000002"
		theirs = "aaaaaaaa-0000-0000-0000-000000000003"
		old    = "aaaaaaaa-0000-0000-0000-000000000004"
	)
	now := time.Now().Truncate(time.Second)
	record := filepath.Join(dir, "changes.tsv")
	made := func(id string, at time.Time) string {
		return at.Format(time.RFC3339) + "\tmade\t/trickplay/" + id[:2] + "/" + id + "/640 - 10x10\t" + narrowerOf + "/mnt/video/" + id + ".mkv\n"
	}
	if err := os.WriteFile(record, []byte(made(again, now.Add(-2*time.Hour))+made(first, now.Add(-time.Hour))+made(old, now.Add(-8*24*time.Hour))), 0o600); err != nil {
		t.Fatal(err)
	}
	began := func(id string, at time.Time) string {
		return at.Format("[2006-01-02 15:04:05.000 -07:00]") + ` [INF] [17] Jellyfin.Server.Implementations.Trickplay.TrickplayManager: Creating trickplay files at 640 width, for "/mnt/video/` + id + `.mkv" [ID: ` + id + "]\n"
	}
	log := began(again, now.Add(-time.Hour)) + began(first, now.Add(-90*time.Minute)) + began(theirs, now.Add(-time.Hour))
	if err := os.WriteFile(filepath.Join(dir, "log", "log_"+now.Format("20060102")+".log"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}

	sv := newServer(&FlagData{Record: record, JellyfinDB: db}, serving{})
	sv.lookForRemade(now)
	sv.lookForRemade(now)
	if sv.state.RemadeCount != 1 || len(sv.state.Remade) != 1 || !strings.EqualFold(sv.state.Remade[0].ID, again) || sv.state.Remade[0].Name() != again+".mkv" || sv.state.RemadeDay() != 1 {
		t.Errorf("made again: %d, %+v; want the one Jellyfin began after ebb made it, counted once", sv.state.RemadeCount, sv.state.Remade)
	}
	if !sv.state.RemadeSince.Equal(now) {
		t.Errorf("looking since %v, want %v", sv.state.RemadeSince, now)
	}
	if _, kept := sv.made[old]; kept {
		t.Error("a set Jellyfin found that ebb made over a week ago is still watched")
	}
}
