package ffmpeg_test

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/ffmpeg"
)

// Thumbnails are as big as Jellyfin makes them: no wider than asked or than the video, both sides even, and as tall as the picture is shown.
func TestJellyfinsThumbnailSize(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name          string
		stream        ffmpeg.Stream
		w, h          int
		scaled        bool
		folderNamedAt int
	}{
		{"a wide film", ffmpeg.Stream{Width: 1920, Height: 1080, AspectRatio: "16:9"}, 640, 360, true, 640},
		{"cut to a wider shape", ffmpeg.Stream{Width: 1920, Height: 800, AspectRatio: "2.40:1"}, 640, 266, true, 640},
		// 646 by 480 at 4:3 is shown 484 tall, so 480 once made 640 wide, as Jellyfin's log has it
		{"stored a little wide", ffmpeg.Stream{Width: 646, Height: 480, AspectRatio: "4:3"}, 640, 480, true, 640},
		{"stored narrow and shown wide", ffmpeg.Stream{Width: 720, Height: 480, AspectRatio: "16:9"}, 640, 360, true, 640},
		{"already the size", ffmpeg.Stream{Width: 640, Height: 480, AspectRatio: "4:3"}, 640, 480, false, 640},
		{"narrower than asked", ffmpeg.Stream{Width: 480, Height: 360, AspectRatio: "4:3"}, 480, 360, false, 480},
		{"an odd width", ffmpeg.Stream{Width: 525, Height: 394}, 524, 392, true, 524},
		{"no shape known", ffmpeg.Stream{Width: 1280, Height: 720}, 640, 360, true, 640},
	} {
		w, h, scaled := c.stream.Size(640)
		if w != c.w || h != c.h || scaled != c.scaled {
			t.Errorf("%s: %dx%d scaled %t, want %dx%d scaled %t", c.name, w, h, scaled, c.w, c.h, c.scaled)
		}
		if got := c.stream.Widest(640); got != c.folderNamedAt {
			t.Errorf("%s: its folder is named for %d wide, want %d", c.name, got, c.folderNamedAt)
		}
	}
}

// The card takes the kinds of picture Jellyfin puts on it and no others.
func TestWhichPicturesGoOnTheCard(t *testing.T) {
	t.Parallel()

	for s, want := range map[ffmpeg.Stream]bool{
		{Codec: "h264", PixelFormat: "yuv420p"}:      true,
		{Codec: "h264", PixelFormat: "yuv420p10le"}:  false,
		{Codec: "mpeg4", PixelFormat: "yuv420p"}:     true,
		{Codec: "hevc", PixelFormat: "yuv420p10le"}:  true,
		{Codec: "hevc", PixelFormat: "yuv444p12le"}:  true,
		{Codec: "av1", PixelFormat: "yuv420p10le"}:   true,
		{Codec: "vp9", PixelFormat: "yuv444p"}:       false,
		{Codec: "msmpeg4v3", PixelFormat: "yuv420p"}: false,
	} {
		if got := s.OnCard(); got != want {
			t.Errorf("%s %s on the card: %t, want %t", s.Codec, s.PixelFormat, got, want)
		}
	}
}

// ffmpeg is told what Jellyfin tells it, as Jellyfin's own log has it for these videos, but for the program, the folder written to, and keeping
// going on the processor where the picture changes size.
func TestJellyfinsCommand(t *testing.T) {
	t.Parallel()

	o := ffmpeg.Options{Program: "ffmpeg", Width: 640, Interval: 10 * time.Second, Quality: 2, Threads: 6}
	for _, c := range []struct {
		name    string
		hwaccel string
		video   string
		stream  ffmpeg.Stream
		logged  string
	}{
		{
			"scaled on the card", "cuda", "/mnt/video/tv/Cold Case - 02x10.mkv",
			ffmpeg.Stream{Index: 0, Codec: "hevc", PixelFormat: "yuv420p", Width: 1920, Height: 1080, AspectRatio: "16:9", FrameRate: 23.976025},
			`-loglevel error -init_hw_device cuda=cu:0 -filter_hw_device cu -hwaccel cuda -hwaccel_output_format cuda -noautorotate -hwaccel_flags +unsafe_output -threads 1 -i file:/mnt/video/tv/Cold Case - 02x10.mkv -noautoscale -map 0:0 -an -sn -vf setpts=N/23.976/TB,fps=0.10000000149011612,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709,scale_cuda=w=640:h=360:format=yuv420p,hwdownload,format=yuv420p -threads 6 -c:v mjpeg -qscale:v 2 -fps_mode passthrough -f image2`,
		},
		{
			"already the size, on the card", "cuda", "/mnt/video/tv/Little Bear - 05x03.mkv",
			ffmpeg.Stream{Index: 1, Codec: "h264", PixelFormat: "yuv420p", Width: 640, Height: 480, AspectRatio: "4:3", FrameRate: 23.976025},
			`-loglevel error -init_hw_device cuda=cu:0 -filter_hw_device cu -hwaccel cuda -hwaccel_output_format cuda -noautorotate -hwaccel_flags +unsafe_output -threads 1 -i file:/mnt/video/tv/Little Bear - 05x03.mkv -noautoscale -map 0:1 -an -sn -vf setpts=N/23.976/TB,fps=0.10000000149011612,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709,scale_cuda=format=yuv420p,hwdownload,format=yuv420p -threads 6 -c:v mjpeg -qscale:v 2 -fps_mode passthrough -f image2`,
		},
		{
			"too deep for the card", "cuda", "/mnt/video/tv/Xena - 04x14.mkv",
			ffmpeg.Stream{Index: 0, Codec: "h264", PixelFormat: "yuv420p10le", Width: 698, Height: 474, AspectRatio: "4:3", FrameRate: 23.976025},
			`-loglevel error -i file:/mnt/video/tv/Xena - 04x14.mkv -map 0:0 -an -sn -vf setpts=N/23.976/TB,fps=0.10000000149011612,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709,scale=trunc(min(max(iw\,ih*(a*sar))\,640)/2)*2:trunc(ow/(a*sar)/2)*2,format=yuv420p -threads 6 -c:v mjpeg -qscale:v 2 -fps_mode passthrough -f image2`,
		},
		{
			// as Jellyfin does when not let use the card at all, and with no rate known
			"on the processor", "", "/mnt/video/films/Film.mkv",
			ffmpeg.Stream{Index: 0, Codec: "h264", PixelFormat: "yuv420p", Width: 1920, Height: 1080, AspectRatio: "16:9"},
			`-loglevel error -threads 6 -i file:/mnt/video/films/Film.mkv -map 0:0 -an -sn -vf setpts=N/30.000/TB,fps=0.10000000149011612,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709,scale=trunc(min(max(iw\,ih*(a*sar))\,640)/2)*2:trunc(ow/(a*sar)/2)*2,format=yuv420p -threads 6 -c:v mjpeg -qscale:v 2 -fps_mode passthrough -f image2`,
		},
	} {
		o.HWAccel = c.hwaccel
		got := o.JellyfinArgs(c.video, c.stream, "out")
		if got[len(got)-1] != "out/%08d.jpg" {
			t.Errorf("%s: written to %s, want out/%%08d.jpg", c.name, got[len(got)-1])
		}
		got = slices.DeleteFunc(got[:len(got)-1], func(a string) bool { return a == "-hide_banner" || a == "-nostdin" })

		// ebb's own, on the processor alone, so a picture that changes size partway is taken past the change
		at := slices.Index(got, "-reinit_filter")
		if onCard := c.hwaccel == ffmpeg.CUDA && c.stream.OnCard(); onCard != (at < 0) || at >= 0 && got[at+1] != "0" {
			t.Errorf("%s: told -reinit_filter at %d, want it set to 0 on the processor alone: %q", c.name, at, got)
		} else if at >= 0 {
			got = slices.Delete(got, at, at+2)
		}

		// the logged command split where Jellyfin's quotes do not hold a space
		want := strings.Fields(strings.NewReplacer(" - ", "\x00-\x00", "Cold Case", "Cold\x00Case", "Little Bear", "Little\x00Bear").Replace(c.logged))
		for i := range want {
			want[i] = strings.NewReplacer("\x00-\x00", " - ", "\x00", " ").Replace(want[i])
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got  %q\n want %q", c.name, got, want)
		}
	}
}

// The thumbnails are taken where Jellyfin takes them: the first frame, then one each interval on, counted at Jellyfin's frame rate. A test without
// ffmpeg is skipped.
func TestJellyfinFrames(t *testing.T) {
	t.Parallel()

	video := clip(t, 25, "1280x720", "1:1")
	o := options()
	o.Threads = 2
	frames, err := ffmpeg.JellyfinFrames(t.Context(), o, video, ffmpeg.Stream{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, AspectRatio: "16:9", FrameRate: 25})
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 3 {
		t.Fatalf("took %d thumbnails of 25 seconds, want 3: at 0, 10 and 20 seconds", len(frames))
	}

	// the clip brightens by the second, so how much brighter each thumbnail is than the first says how far in it was taken
	var first float64
	for k, f := range frames {
		img, err := jpeg.Decode(bytes.NewReader(f))
		if err != nil {
			t.Fatal(err)
		}
		if b := img.Bounds(); b.Dx() != 640 || b.Dy() != 360 {
			t.Errorf("thumbnail %d is %dx%d, want 640x360", k, b.Dx(), b.Dy())
		}
		r, _, _, _ := img.At(320, 180).RGBA()
		if k == 0 {
			// the clip starts black, kept at 16
			if first = float64(r >> 8); first > 20 {
				t.Errorf("the first thumbnail is shade %.0f, want the black first frame", first)
			}
		}
		at := (float64(r>>8) - first) / perSecond
		if want := float64(k * 10); at < want-1 || at > want+1 {
			t.Errorf("thumbnail %d was taken %.1f seconds in, want %.0f", k, at, want)
		}
	}
}

// A video whose picture changes size partway, as an advert cut into a recording does, is taken past the change: each thumbnail the size it began
// at and ten seconds after the last. Jellyfin's own way fails at the change with one thread to decode with, and takes the rest at the wrong times
// with more. A test without ffmpeg is skipped.
func TestJellyfinFramesPastAChangeInSize(t *testing.T) {
	t.Parallel()

	video := changing(t)
	for _, threads := range []int{1, 6} {
		o := options()
		o.Threads = threads
		frames, err := ffmpeg.JellyfinFrames(t.Context(), o, video, ffmpeg.Stream{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, AspectRatio: "16:9", FrameRate: 25})
		if err != nil {
			t.Fatalf("%d threads: %v", threads, err)
		}
		if len(frames) != 6 {
			t.Fatalf("%d threads took %d thumbnails of 55 seconds, want 6", threads, len(frames))
		}

		first := when(t, frames[0])
		for k, f := range frames {
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(f))
			if err != nil || cfg.Width != 640 || cfg.Height != 360 {
				t.Errorf("%d threads: thumbnail %d is %dx%d (%v), want 640x360", threads, k, cfg.Width, cfg.Height, err)
			}
			if at, want := when(t, f)-first, float64(k*10); at < want-1 || at > want+1 {
				t.Errorf("%d threads: thumbnail %d was taken %.1f seconds after the first, want %.0f", threads, k, at, want)
			}
		}
	}
}

// changing makes a 55-second video that gets brighter by the second, 1280x720 for 25 seconds and then 854x480, as a recording with an advert cut
// in can be. A test without ffmpeg to make one is skipped.
func changing(t *testing.T) string {
	t.Helper()

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}

	dir := t.TempDir()
	parts := make([]string, 0, 2)
	for _, p := range []struct {
		size          string
		from, seconds int
	}{{"1280x720", 0, 25}, {"854x480", 25, 30}} {
		part := filepath.Join(dir, p.size+".ts")
		src := fmt.Sprintf("color=c=black:size=%s:rate=25:duration=%d,format=yuv420p,geq=lum='16+(T+%d)*%d':cb=128:cr=128,setsar=1", p.size, p.seconds, p.from, brightness)
		out, err := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", src, "-c:v", "libx264", "-g", "50", "-pix_fmt", "yuv420p", part).CombinedOutput() //nolint:gosec // the test's own clip, made in its own folder
		if err != nil {
			t.Fatalf("making the clip: %v: %s", err, out)
		}
		parts = append(parts, part)
	}

	path := filepath.Join(dir, "changing.mkv")
	out, err := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-i", "concat:"+strings.Join(parts, "|"), "-c", "copy", path).CombinedOutput() //nolint:gosec // the test's own clips, joined in their own folder
	if err != nil {
		t.Fatalf("joining the clips: %v: %s", err, out)
	}

	return path
}
