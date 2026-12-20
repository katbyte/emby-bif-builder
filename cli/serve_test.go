package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	sv := &server{f: GetFlags(), set: serving{every: 7 * 24 * time.Hour, state: state}, live: &live{}}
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
	again := &server{f: sv.f, set: sv.set, live: &live{}}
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
	sv := &server{f: &FlagData{Record: filepath.Join(t.TempDir(), "none.tsv")}, set: serving{every: 24 * time.Hour}, live: &live{}}

	page := httptest.NewRecorder()
	sv.routes().ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if body := page.Body.String(); page.Code != http.StatusOK || !strings.Contains(body, "Not counted yet") || !strings.Contains(body, "Starting") {
		t.Errorf("the page gave %d:\n%s", page.Code, body)
	}
}
