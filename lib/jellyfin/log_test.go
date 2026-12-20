package jellyfin_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/jellyfin"
)

// Lines as Jellyfin 12.3 writes them, but for the paths.
const (
	making   = `[%s -07:00] [INF] [61] Jellyfin.Server.Implementations.Trickplay.TrickplayManager: Creating trickplay files at 640 width, for "/mnt/video/tv/%s.mkv" [ID: %s]`
	command  = `[%s -07:00] [INF] [61] MediaBrowser.MediaEncoding.Encoder.MediaEncoder: Trickplay generation: "/usr/lib/jellyfin-ffmpeg/ffmpeg -loglevel error %s"`
	failed   = `[%s -07:00] [ERR] [17] Jellyfin.Server.Implementations.Trickplay.TrickplayManager: Error creating trickplay images.`
	finished = `[%s -07:00] [INF] [32] Jellyfin.Server.Implementations.Trickplay.TrickplayManager: Finished creation of trickplay files for "/mnt/video/tv/%s.mkv"`
)

// Jellyfin's log says which videos it last failed to make thumbnails of, read across its files oldest first: one it failed on and then made is not
// among them, and a failure before it said which video it was making is of none.
func TestJellyfinsFailures(t *testing.T) {
	t.Parallel()

	const (
		broken  = "9047bba5-239c-a3f0-28d9-2a7a3562cdfa"
		mended  = "76a8a380-1d14-878a-e27e-af6518278657"
		made    = "03bb68f6-5316-08c2-b7b6-01cf0f451e62"
		lastDay = "36819dc8-a3cc-1844-7796-89a05f28d9fb"
	)
	line := func(format string, args ...any) string {
		return fmt.Sprintf(format, args...) + "\n"
	}

	dir := t.TempDir()
	write(t, filepath.Join(dir, "log_20261218.log"),
		line(making, "2026-12-18 17:32:21.092", "Broken", broken)+
			line(command, "2026-12-18 17:32:21.121", strings.Repeat("-vf x ", 20000))+
			line(failed, "2026-12-18 17:35:11.178")+
			line(making, "2026-12-18 17:35:49.813", "Mended", mended)+
			line(failed, "2026-12-18 17:38:58.100")+
			line(making, "2026-12-18 17:39:35.000", "Made", made)+
			line(finished, "2026-12-18 17:43:14.000", "Made")+
			// a failure with no video said, as Jellyfin writes for some it cannot read
			line(failed, "2026-12-18 18:16:27.554"))
	write(t, filepath.Join(dir, "log_20261219.log"),
		line(making, "2026-12-19 03:00:01.000", "Mended", mended)+
			line(finished, "2026-12-19 03:02:00.000", "Mended")+
			line(making, "2026-12-19 03:05:00.000", "Last", lastDay)+
			line(failed, "2026-12-19 03:06:00.000"))
	write(t, filepath.Join(dir, "other.log"), line(making, "2026-12-19 04:00:00.000", "Other", "11111111-1111-1111-1111-111111111111")+line(failed, "2026-12-19 04:01:00.000"))

	got, err := jellyfin.Failed(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{strings.ToUpper(broken): "2026-12-18 17:35:11", strings.ToUpper(lastDay): "2026-12-19 03:06:00"}
	if len(got) != len(want) {
		t.Errorf("failed on %v, want %v", got, want)
	}
	for id, when := range want {
		if at, ok := got[id]; !ok || at.Format(time.DateTime) != when {
			t.Errorf("%s failed at %v (%t), want %s", id, at, ok, when)
		}
	}

	if _, err := jellyfin.Failed(filepath.Join(dir, "none")); err == nil {
		t.Error("a log folder that is not there gave no error")
	}
	if got := jellyfin.LogFolder("/config/data/jellyfin.db"); got != "/config/log" {
		t.Errorf("the log of a database in /config/data is in %s, want /config/log", got)
	}
}

// Jellyfin's log says what it is making now, how many it finished lately, how its task last ended and when it next runs.
func TestWhatJellyfinIsDoing(t *testing.T) {
	t.Parallel()

	const (
		ended = `[%s -07:00] [INF] [71] Emby.Server.Implementations.ScheduledTasks.TaskManager: "Generate Trickplay Images" %s after %d minute(s) and %d seconds`
		next  = `[%s -07:00] [INF] [10] Emby.Server.Implementations.ScheduledTasks.TaskManager: Daily trigger for "Generate Trickplay Images" set to fire at %s -07:00, which is 05:07:42.4882784 from now.`
		id    = "9047bba5-239c-a3f0-28d9-2a7a3562cdfa"
	)
	line := func(format string, args ...any) string {
		return fmt.Sprintf(format, args...) + "\n"
	}

	dir := t.TempDir()
	write(t, filepath.Join(dir, "log_20261217.log"), line(making, "2026-12-17 10:00:00.000", "Too Old", id)+line(finished, "2026-12-17 10:01:00.000", "Too Old"))
	write(t, filepath.Join(dir, "log_20261218.log"), line(making, "2026-12-18 23:00:00.000", "Yesterday", id)+line(finished, "2026-12-18 23:03:00.000", "Yesterday"))
	write(t, filepath.Join(dir, "log_20261219.log"),
		line(making, "2026-12-19 21:40:00.000", "Last Hour", id)+
			line(finished, "2026-12-19 21:45:00.000", "Last Hour")+
			line(making, "2026-12-19 21:50:00.000", "Cut Short", id)+
			line(ended, "2026-12-19 21:51:29.734", "Cancelled", 259, 19)+
			line(ended, "2026-12-19 21:51:29.787", "Aborted", 259, 19)+
			line(next, "2026-12-19 21:52:17.511", "2026-12-20 03:00:00.000")+
			line(making, "2026-12-19 22:20:00.000", "Now", id))

	now := time.Date(2026, 12, 19, 22, 30, 0, 0, time.FixedZone("", -7*60*60))
	a, err := jellyfin.Lately(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Making() || a.Video != "/mnt/video/tv/Now.mkv" || a.Since.Format(time.TimeOnly) != "22:20:00" {
		t.Errorf("making %q since %v, want Now since 22:20", a.Video, a.Since)
	}
	if a.Hour != 1 || a.Day != 2 {
		t.Errorf("finished %d in the hour and %d in the day, want 1 and 2", a.Hour, a.Day)
	}
	if a.How != "Cancelled" || a.Took != 259*time.Minute+19*time.Second || a.Ended.Format(time.TimeOnly) != "21:51:29" {
		t.Errorf("the task ended %s after %s at %v, want Cancelled after 4h19m19s at 21:51:29", a.How, a.Took, a.Ended)
	}
	if a.Next.Format(time.DateTime) != "2026-12-20 03:00:00" {
		t.Errorf("next due %v, want 03:00 the next day", a.Next)
	}

	// long after, Jellyfin has stopped, and the time it was due is past
	if a, err = jellyfin.Lately(dir, now.Add(6*time.Hour)); err != nil || a.Making() || !a.Next.IsZero() || a.Hour != 0 {
		t.Errorf("six hours on it is %+v, %v; want nothing being made and nothing due", a, err)
	}
}

// Jellyfin's task is running from the moment it was due, as Jellyfin sets the next time then, until it ends or Jellyfin starts again.
func TestJellyfinsTaskRunning(t *testing.T) {
	t.Parallel()

	const (
		next = `[%s -07:00] [INF] [55] Emby.Server.Implementations.ScheduledTasks.TaskManager: Daily trigger for "Generate Trickplay Images" set to fire at %s -07:00, which is 23:59:58.9983084 from now.`
		id   = "9047bba5-239c-a3f0-28d9-2a7a3562cdfa"
	)
	line := func(format string, args ...any) string {
		return fmt.Sprintf(format, args...) + "\n"
	}
	zone := time.FixedZone("", -7*60*60)

	dir := t.TempDir()
	write(t, filepath.Join(dir, "log_20261219.log"), line(next, "2026-12-19 21:57:11.841", "2026-12-20 03:00:00.000"))
	today := line(next, "2026-12-20 03:00:01.001", "2026-12-21 03:00:00.000") +
		line(making, "2026-12-20 03:02:00.000", "Broken", id) + line(failed, "2026-12-20 03:02:11.808") +
		line(making, "2026-12-20 09:50:00.000", "Made", id) + line(finished, "2026-12-20 09:55:00.000", "Made") +
		line(making, "2026-12-20 10:00:00.000", "Also Broken", id) + line(failed, "2026-12-20 10:00:15.000")
	write(t, filepath.Join(dir, "log_20261220.log"), today)

	a, err := jellyfin.Lately(dir, time.Date(2026, 12, 20, 10, 30, 0, 0, zone))
	if err != nil {
		t.Fatal(err)
	}
	if !a.Running() || a.Started.Format(time.DateTime) != "2026-12-20 03:00:00" || a.Made != 1 || a.Failed != 2 {
		t.Errorf("running %t since %v, %d made and %d failed; want since 03:00, 1 made and 2 failed", a.Running(), a.Started, a.Made, a.Failed)
	}
	if a.Hour != 1 || a.HourFailed != 1 || a.DayFailed != 2 {
		t.Errorf("in the last hour %d made and %d failed, %d failed in the day; want 1, 1 and 2", a.Hour, a.HourFailed, a.DayFailed)
	}

	// Jellyfin started again, which ends the run: it sets the next time then too, but not when it was due
	write(t, filepath.Join(dir, "log_20261220.log"), today+line(next, "2026-12-20 10:20:00.000", "2026-12-21 03:00:00.000"))
	if a, err = jellyfin.Lately(dir, time.Date(2026, 12, 20, 10, 30, 0, 0, zone)); err != nil || a.Running() {
		t.Errorf("after Jellyfin started again the task is running %t since %v (%v), want not running", a.Running(), a.Started, err)
	}
}

// write writes a file of the test's own.
func write(t *testing.T, path, text string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
