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

// write writes a file of the test's own.
func write(t *testing.T, path, text string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
