package jellyfin_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/jellyfin"
	"github.com/katbyte/emby-bif-builder/lib/servertest"
)

// Every video Jellyfin has made thumbnails of is found by its path, with each set it has made, the widest first, and a video it has not got to
// yet is not among them.
func TestEveryVideosThumbnails(t *testing.T) {
	t.Parallel()

	s := servertest.New(t)
	two := s.Episode("tv/Show/Show - 01x01.mkv")
	small := s.Thumbnails(two, 32, 18, 5)
	big := s.Thumbnails(two, 64, 36, 5)
	s.JellyfinVideo("/mnt/video/tv/Show/Show - 01x02.mkv")
	s.Done()

	db, err := jellyfin.Open(t.Context(), s.JellyfinDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	all, err := db.Thumbnails(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("%d videos have thumbnails, want 1: %+v", len(all), all)
	}

	v := all[two]
	if v.ID != big.ItemID || v.Type != "Episode" || len(v.Thumbnails) != 2 || v.Thumbnails[0] != big || v.Thumbnails[1] != small {
		t.Errorf("the video is %+v, want both sets, the 64-wide first", v)
	}
	if w, ok := v.Widest(); !ok || w.Width != 64 || w.Interval != 10*time.Second {
		t.Errorf("the widest set is %+v", w)
	}
}

// A video is found by its item ID in either case, or by its path, with or without thumbnails, and one Jellyfin does not have is not found.
func TestFindingAVideo(t *testing.T) {
	t.Parallel()

	s := servertest.New(t)
	with := s.Episode("tv/Show/Show - 01x01.mkv")
	set := s.Thumbnails(with, 32, 18, 5)
	id := s.JellyfinVideo("/mnt/video/tv/Show/Show - 01x02.mkv")
	s.Done()

	db, err := jellyfin.Open(t.Context(), s.JellyfinDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	v, found, err := db.ByID(t.Context(), strings.ToLower(set.ItemID))
	if err != nil || !found || v.Path != with || len(v.Thumbnails) != 1 {
		t.Errorf("by ID found %+v (%t, %v)", v, found, err)
	}

	v, found, err = db.ByPath(t.Context(), "/mnt/video/tv/Show/Show - 01x02.mkv")
	if err != nil || !found || v.ID != id || len(v.Thumbnails) != 0 {
		t.Errorf("by path found %+v (%t, %v), want the video with no thumbnails", v, found, err)
	}
	if _, ok := v.Widest(); ok {
		t.Error("a video with no thumbnails has a widest set")
	}

	if _, found, err := db.ByPath(t.Context(), "/mnt/video/nothing.mkv"); found || err != nil {
		t.Errorf("a video Jellyfin does not have was found (%v)", err)
	}
}

// A database that is not there, or a folder in its place, is said.
func TestADatabaseThatIsNotThere(t *testing.T) {
	t.Parallel()

	s := servertest.New(t)
	s.Done()

	if _, err := jellyfin.Open(t.Context(), s.JellyfinDB+".missing"); err == nil {
		t.Error("a database that is not there was opened")
	}
	if _, err := jellyfin.Open(t.Context(), s.Trickplay); err == nil || !strings.Contains(err.Error(), "is a folder") {
		t.Errorf("a folder opened as a database gave %v", err)
	}
}

// The videos waiting are every film, episode, trailer and other video Jellyfin has a file of and no thumbnails of, in the order of their paths.
func TestVideosWaitingForThumbnails(t *testing.T) {
	t.Parallel()

	s := servertest.New(t)
	s.Thumbnails(s.Episode("tv/Show/Show - 01x01.mkv"), 32, 18, 5)
	b := s.JellyfinVideo("/mnt/video/tv/Show/Show - 01x03.mkv")
	a := s.JellyfinVideo("/mnt/video/tv/Show/Show - 01x02.mkv")
	s.Done()

	db, err := jellyfin.Open(t.Context(), s.JellyfinDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	waiting, err := db.Waiting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(waiting) != 2 || waiting[0].ID != a || waiting[1].ID != b || waiting[0].Type != "Episode" || waiting[0].Path != "/mnt/video/tv/Show/Show - 01x02.mkv" {
		t.Errorf("waiting are %+v, want 01x02 then 01x03", waiting)
	}
}

// What Jellyfin read of a video's picture is found by its ID: its number among the file's own streams, how it is stored, its size and shape, the
// rate its frames are counted at, and what Jellyfin makes thumbnails of its own way.
func TestWhatJellyfinReadOfAPicture(t *testing.T) {
	t.Parallel()

	s := servertest.New(t)
	plain := s.Picture("/mnt/video/films/Plain.mkv", servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 1920, Height: 1080, AspectRatio: "16:9", FrameRate: 23.976023976, RunTime: 90 * time.Minute})
	// a file of subtitles beside the video comes first in Jellyfin's numbering, and is not among the file's own streams
	subtitled := s.Picture("/mnt/video/films/Subtitled.mkv", servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 640, Height: 480, Subtitles: 1, ColorTransfer: "smpte2084", Interlaced: true})
	none := s.JellyfinVideo("/mnt/video/films/None.mkv")
	s.Done()

	db, err := jellyfin.Open(t.Context(), s.JellyfinDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	p, ok, err := db.Picture(t.Context(), plain)
	if err != nil || !ok {
		t.Fatalf("the plain film's picture: %t, %v", ok, err)
	}
	if p.Index != 0 || p.Codec != "h264" || p.PixelFormat != "yuv420p" || p.Width != 1920 || p.Height != 1080 || p.AspectRatio != "16:9" || p.FrameRate != float32(23.976023976) || p.RunTime != 90*time.Minute || p.HDR || p.Interlaced {
		t.Errorf("the plain film's picture is %+v", p)
	}

	p, ok, err = db.Picture(t.Context(), strings.ToLower(subtitled))
	if err != nil || !ok || p.Index != 0 || !p.HDR || !p.Interlaced {
		t.Errorf("the subtitled film's picture is %+v (%t, %v), want stream 0 of the file, HDR and interlaced", p, ok, err)
	}

	if _, ok, err := db.Picture(t.Context(), none); ok || err != nil {
		t.Errorf("a video with no picture read had one (%v)", err)
	}
}

// Each video's length comes by its item ID, however many are asked for at once, and a video Jellyfin has no length for, or an ID it does not have,
// is left out.
func TestTheLengths(t *testing.T) {
	t.Parallel()

	s := servertest.New(t)
	long := s.Episode("tv/Show/Show - 01x01.mkv")
	s.Thumbnails(long, 64, 36, 5)
	id := s.Picture(long, servertest.Picture{Codec: "h264", Width: 64, Height: 36, RunTime: 42 * time.Minute})
	none := s.Thumbnails(s.Episode("tv/Show/Show - 01x02.mkv"), 64, 36, 5)
	s.Done()

	db, err := jellyfin.Open(t.Context(), s.JellyfinDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	ids := make([]string, 0, 1202)
	ids = append(ids, strings.ToLower(id), none.ItemID)
	for n := range 1200 {
		ids = append(ids, fmt.Sprintf("00000000-0000-0000-0000-%012d", n))
	}
	got, err := db.Lengths(t.Context(), ids)
	if err != nil || len(got) != 1 || got[strings.ToUpper(id)] != 42*time.Minute {
		t.Errorf("the lengths are %v (%v), want the first video's alone, 42m", got, err)
	}
}
