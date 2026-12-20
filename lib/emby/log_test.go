package emby_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/emby"
)

// Lines as Emby 4.11 writes them, but for the paths. It names some of its loggers in hidden characters, as logger is.
const (
	logger = "\u202d\u202e\u206b"
	making = "%s Info " + logger + ": ProcessRun 'quick-extract-imageseries' Execute: /bin/ffmpeg -f matroska -threads 1 -skip_interval 10 -i file:\"/mnt/video/tv/%s.mkv\" -an -sn -vf \"scale=w=320:h=180\" -f image2 -b:v 100M \"/var/emby/cache/cache/temp/a8f1/img_%%05d.jpg\""
	exited = "%s Info " + logger + ": ProcessRun 'quick-extract-imageseries' Process exited with code %d"
	other  = `%s Info HttpClient: GET https://example.com/%s`
	due    = `%s Info TaskManager: Daily trigger for Video preview thumbnail extraction set to fire at %s, which is 59.63 minutes from now.`
)

// Emby's log says what it is making now and how many it made and failed on lately, its times put right by when the log was last written.
func TestWhatEmbyIsDoing(t *testing.T) {
	t.Parallel()

	line := func(format string, args ...any) string {
		return fmt.Sprintf(format, args...) + "\n"
	}
	dir := t.TempDir()
	// Emby's clock is an hour behind: its last line says 09:37 of a file last written at 10:37
	now := time.Date(2026, 12, 20, 10, 40, 0, 0, time.UTC)
	put := func(name, text string, written time.Time) {
		t.Helper()
		path := filepath.Join(dir, name)
		write(t, path, text)
		if err := os.Chtimes(path, written, written); err != nil {
			t.Fatal(err)
		}
	}

	put("embyserver-63933100000.txt", line(making, "2026-12-18 02:00:00.000", "Too Old")+line(exited, "2026-12-18 02:01:00.000", 0), now.Add(-48*time.Hour))
	put("embyserver-63933300000.txt",
		line(due, "2026-12-20 01:00:22.188", "12/20/2026 02:00:00")+
			line(making, "2026-12-20 02:00:04.497", "Made")+line(exited, "2026-12-20 02:00:08.000", 0)+
			line(making, "2026-12-20 02:00:09.000", "Failed")+line(exited, "2026-12-20 02:00:10.000", 1)+
			line(making, "2026-12-20 02:00:11.000", "Cut Short"), now.Add(-7*time.Hour))
	current := line(other, "2026-12-20 08:00:00.000", strings.Repeat("x", 100_000)) +
		line(making, "2026-12-20 09:10:00.000", "Last Hour") + line(exited, "2026-12-20 09:20:00.000", 0) +
		line(making, "2026-12-20 09:30:00.000", "Now") + line(other, "2026-12-20 09:37:05.484", "y")
	put("embyserver.txt", current, now.Add(-3*time.Minute))

	l := emby.NewLog(dir)
	a, err := l.Lately(now)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Making() || a.Video != "/mnt/video/tv/Now.mkv" || a.Since.Format(time.TimeOnly) != "10:30:00" {
		t.Errorf("making %q since %v, want Now since 10:30 by the true clock", a.Video, a.Since)
	}
	if a.Hour != 1 || a.Day != 2 || a.HourFailed != 0 || a.DayFailed != 1 {
		t.Errorf("made %d and %d, failed %d and %d in the hour and the day; want 1 and 2, 0 and 1", a.Hour, a.Day, a.HourFailed, a.DayFailed)
	}
	if a.Next.Format(time.DateTime) != "2026-12-21 03:00:00" {
		t.Errorf("next due %v, want 03:00 tomorrow by the true clock", a.Next)
	}

	// a line half written is read once it is whole, and only what was added is read again
	put("embyserver.txt", current+line(exited, "2026-12-20 09:39:00.000", 0)+"2026-12-20 09:39:30.000 Info", now)
	if a, err = l.Lately(now); err != nil || a.Making() || a.Hour != 2 || a.Day != 3 {
		t.Errorf("with Now made it is %+v, %v; want nothing being made, 2 in the hour and 3 in the day", a, err)
	}

	// Emby puts its log aside as it starts again, and a video it was making then was cut short
	if err := os.Rename(filepath.Join(dir, "embyserver.txt"), filepath.Join(dir, "embyserver-63933400000.txt")); err != nil {
		t.Fatal(err)
	}
	put("embyserver.txt", line(making, "2026-12-20 09:39:50.000", "Begun Again"), now)
	if a, err = l.Lately(now); err != nil || a.Video != "/mnt/video/tv/Begun Again.mkv" || a.Day != 3 {
		t.Errorf("after Emby started again it is %+v, %v; want Begun Again being made and 3 in the day", a, err)
	}

	if _, err := emby.NewLog(filepath.Join(dir, "none")).Lately(now); err == nil {
		t.Error("a log folder that is not there gave no error")
	}
	if got := emby.LogFolder("/config/data/library.db"); got != "/config/logs" {
		t.Errorf("the log of a database in /config/data is in %s, want /config/logs", got)
	}
}

// write writes a file of the test's own.
func write(t *testing.T, path, text string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
