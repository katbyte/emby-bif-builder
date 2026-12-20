// Package ffmpeg takes the pictures for a BIF from a video itself, with ffmpeg: one every few seconds, at a set width.
package ffmpeg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options is how ffmpeg is run.
type Options struct {
	// Program is the ffmpeg to run: a name looked up on the PATH, or a path to one.
	Program string
	// HWAccel is the video card to decode with, "cuda" for an NVIDIA one, or "" to decode on the processor.
	HWAccel string
	// KeyFrames decodes only a video's key frames, which is much faster: each picture is then the key frame at or before its time, rather than the
	// frame at its time.
	KeyFrames bool
	// Width is how wide the pictures are, unless the video is narrower: no picture is made wider than the video is shown.
	Width int
	// Interval is how far apart in the video the pictures are taken.
	Interval time.Duration
	// Quality is ffmpeg's JPEG quality, 2 the best and 31 the worst.
	Quality int
	// Threads is how many threads ffmpeg writes the pictures with, as Jellyfin is set to use; 0 leaves it to ffmpeg.
	Threads int
	// Temp is where the pictures are put while they are taken, the system's own temporary folder when "".
	Temp string
	// Stall is how long ffmpeg may go without writing a picture before it is stopped, as one that has hung would be; 0 lets it run. Progress,
	// when set, is told every so often how many pictures it has written.
	Stall    time.Duration
	Progress func(pictures int)
}

// ErrStalled is ffmpeg stopped for writing no picture for as long as Options.Stall allows.
var ErrStalled = errors.New("ffmpeg wrote no picture")

// CUDA is an NVIDIA card, as the --hwaccel setting spells it.
const CUDA = "cuda"

// HWAccels is the video cards a picture can be decoded on, as the --hwaccel setting spells them.
var HWAccels = []string{"", CUDA}

// Args is what ffmpeg is told, to write the pictures of video into dir.
//
// A picture is taken for each step of the interval from the start, the frame at or before that time, so picture k is k*Interval in as Emby and
// Jellyfin count it. Its width is the lesser of Width and the video's own width as shown, which counts its pixels' shape, and its height follows.
func (o Options) Args(video, dir string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if o.HWAccel != "" {
		args = append(args, "-hwaccel", o.HWAccel, "-hwaccel_output_format", o.HWAccel)
	}
	if o.KeyFrames {
		args = append(args, "-skip_frame", "nokey")
	}

	// the rate filter's own rounding takes each picture from half a step later, so it is told to round up: the frame at or before each step
	every := strconv.FormatFloat(o.Interval.Seconds(), 'f', -1, 64)
	size := fmt.Sprintf("w='trunc(min(%d\\,iw*sar)/2)*2':h='trunc(ow/dar/2)*2'", o.Width)
	filter := "fps=1/" + every + ":round=up,scale=" + size + ",setsar=1"
	if o.HWAccel == CUDA {
		filter = "fps=1/" + every + ":round=up,scale_cuda=" + size + ":format=yuv420p,hwdownload,format=yuv420p,setsar=1"
	}

	return append(args, "-i", video, "-an", "-sn", "-dn", "-map", "0:V:0", "-vf", filter, "-fps_mode", "passthrough", "-c:v", "mjpeg", "-q:v", strconv.Itoa(o.Quality), "-pix_fmt", "yuvj420p", "-f", "image2", filepath.Join(dir, "%06d.jpg"))
}

// Frames takes the pictures of the video, in order. What ffmpeg says when it fails is part of the error.
func Frames(ctx context.Context, o Options, video string) ([][]byte, error) {
	return take(ctx, o, video, func(dir string) []string { return o.Args(video, dir) })
}

// JellyfinFrames takes the thumbnails of the stream s of a video as Jellyfin does, in order. What ffmpeg says when it fails is part of the error.
func JellyfinFrames(ctx context.Context, o Options, video string, s Stream) ([][]byte, error) {
	return take(ctx, o, video, func(dir string) []string { return o.JellyfinArgs(video, s, dir) })
}

// take runs ffmpeg with the arguments args gives for a temporary folder, and reads back the pictures it wrote there, in order.
func take(ctx context.Context, o Options, video string, args func(dir string) []string) ([][]byte, error) {
	dir, err := os.MkdirTemp(o.Temp, "ebb-frames-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// a watch on the folder says how far ffmpeg has got, and stops it once it has written nothing for too long
	run, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var watching sync.WaitGroup
	if o.Stall > 0 || o.Progress != nil {
		watching.Go(func() { o.watch(run, dir, stop) })
	}

	var stderr bytes.Buffer
	cmd := exec.CommandContext(run, o.Program, args(dir)...) //nolint:gosec // the program is the user's own setting, and the video one a server has
	cmd.Stderr = &stderr
	// once stopped, it is not waited on for long: something it started can hold what it says open
	cmd.WaitDelay = 5 * time.Second
	err = cmd.Run()
	stalled := context.Cause(run)
	stop(nil)
	watching.Wait()

	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(stalled, ErrStalled):
		return nil, fmt.Errorf("%w for %s, so it was stopped", ErrStalled, verbal(o.Stall))
	case err != nil:
		return nil, fmt.Errorf("ffmpeg failed on %s: %w: %s", video, err, lastLines(stderr.String(), 5))
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".jpg") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("ffmpeg took no pictures of %s: %s", video, lastLines(stderr.String(), 5))
	}

	frames := make([][]byte, 0, len(names))
	for _, n := range names {
		pic, err := os.ReadFile(filepath.Join(dir, n)) //nolint:gosec // a picture ffmpeg wrote into ebb's own temporary folder
		if err != nil {
			return nil, err
		}
		frames = append(frames, pic)
	}

	return frames, nil
}

// watch counts the pictures ffmpeg has written every so often, tells Progress, and stops ffmpeg with ErrStalled once none has come for Stall.
func (o Options) watch(ctx context.Context, dir string, stop context.CancelCauseFunc) {
	every := 15 * time.Second
	if o.Stall > 0 {
		every = min(every, o.Stall/4)
	}
	tick := time.NewTicker(every)
	defer tick.Stop()

	seen, since := 0, time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		if n := pictures(dir); n > seen {
			seen, since = n, time.Now()
			if o.Progress != nil {
				o.Progress(n)
			}
		}
		if o.Stall > 0 && time.Since(since) >= o.Stall {
			stop(ErrStalled)

			return
		}
	}
}

// pictures is how many pictures are in the folder ffmpeg writes them to.
func pictures(dir string) int {
	entries, _ := os.ReadDir(dir)
	n := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".jpg") {
			n++
		}
	}

	return n
}

// verbal is a length of time as a person says it: "10 minutes", "30 seconds".
func verbal(d time.Duration) string {
	switch {
	case d >= time.Minute && d%time.Minute == 0:
		return plural(int(d/time.Minute), "minute")
	case d >= time.Second && d%time.Second == 0:
		return plural(int(d/time.Second), "second")
	default:
		return d.String()
	}
}

// plural is n of a unit, the unit with an s unless there is one.
func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}

	return strconv.Itoa(n) + " " + unit + "s"
}

// Check runs the program to see that it is an ffmpeg that can be run, and says what to do when it is not.
func Check(ctx context.Context, program string) error {
	out, err := exec.CommandContext(ctx, program, "-hide_banner", "-version").Output()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("there is no %s to run: install ffmpeg, or point --ffmpeg at one", program)
		}

		return fmt.Errorf("%s does not run: %w", program, err)
	}
	if !bytes.HasPrefix(out, []byte("ffmpeg version")) {
		return fmt.Errorf("%s does not say it is ffmpeg", program)
	}

	return nil
}

// lastLines is the last few lines of what a program said, on one line, for an error.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	if len(lines) == 1 && lines[0] == "" {
		return "it said nothing"
	}

	return strings.Join(lines, " / ")
}
