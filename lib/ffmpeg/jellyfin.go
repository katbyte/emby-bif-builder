package ffmpeg

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Stream is a video's picture as Jellyfin read it, which decides how Jellyfin takes thumbnails of it.
type Stream struct {
	// Index is the stream's number in the file, which ffmpeg is told to take.
	Index int
	// Codec and PixelFormat are how the picture is stored, as ffmpeg names them: h264 and yuv420p. They decide whether Jellyfin decodes it on the
	// video card.
	Codec       string
	PixelFormat string
	// Width and Height are the picture's size as stored, and AspectRatio its shape as shown, as "16:9", or "" when Jellyfin has none.
	Width       int
	Height      int
	AspectRatio string
	// FrameRate is the rate Jellyfin counts the frames at, 0 when it has none: ffmpeg is then told 30, as Jellyfin tells it.
	FrameRate float32
}

// Size is how big Jellyfin makes the thumbnails of a video, at most width wide: the video's own width when that is less, both sides made even, and
// as tall as the picture is shown. Scaled is whether that differs from the size it is stored at, as the video card is only then told a size.
func (s Stream) Size(width int) (w, h int, scaled bool) {
	inW, inH := s.Width, s.Height
	// a picture stored at another shape than it is shown is as tall as its width and shape say
	if wa, ha, ok := ratio(s.AspectRatio); ok && math.Abs(float64(inW)*ha-float64(inH)*wa) > .05 {
		inH = int(math.RoundToEven(float64(inW) * ha / wa))
	}

	w, h = inW, inH
	if limW, limH := min(s.Widest(width), 4096), min(inH, 4096); w > limW || h > limH {
		scale := min(float64(limW)/float64(w), float64(limH)/float64(h))
		w, h = min(limW, int(math.RoundToEven(float64(w)*scale))), min(limH, int(math.RoundToEven(float64(h)*scale)))
	}
	w, h = 2*(w/2), 2*(h/2)

	return w, h, w != inW || h != inH
}

// Widest is how wide Jellyfin lets a video's thumbnails be when set to width, and names their folder for: width, or the video's own width when that
// is less, made even.
func (s Stream) Widest(width int) int {
	if s.Width > 0 && s.Width < width {
		return 2 * (s.Width / 2)
	}

	return 2 * (width / 2)
}

// ratio is a shape written "16:9" as its two sides, and false when it is not one.
func ratio(s string) (w, h float64, ok bool) {
	a, b, found := strings.Cut(s, ":")
	if !found {
		return 0, 0, false
	}
	w, errW := strconv.ParseFloat(a, 64)
	h, errH := strconv.ParseFloat(b, 64)
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}

	return w, h, true
}

// OnCard says whether Jellyfin decodes the picture on an NVIDIA card when it may: the kinds and depths of picture the card takes, every kind
// allowed, as Jellyfin's own list of them reads.
func (s Stream) OnCard() bool {
	eight := []string{"yuv420p", "yuvj420p"}
	ten := append(slices.Clone(eight), "yuv420p10le")
	twelve := append(slices.Clone(ten), "yuv444p", "yuv444p10le", "yuv420p12le", "yuv444p12le")

	switch strings.ToLower(s.Codec) {
	case "h264", "avc", "mpeg2video", "vc1", "mpeg4", "vp8":
		return slices.Contains(eight, strings.ToLower(s.PixelFormat))
	case "vp9", "av1":
		return slices.Contains(ten, strings.ToLower(s.PixelFormat))
	case "hevc", "h265":
		return slices.Contains(twelve, strings.ToLower(s.PixelFormat))
	}

	return false
}

// OnCard says whether Jellyfin decodes the picture s on the video card when set as o is.
func (o Options) OnCard(s Stream) bool {
	return o.HWAccel == CUDA && s.OnCard()
}

// JellyfinArgs is what Jellyfin tells ffmpeg when it takes the thumbnails of the stream s of a video into dir, as its log shows it, for a picture
// that is not HDR, interlaced or turned. With HWAccel cuda the picture is decoded and scaled on the card when Jellyfin would put it there.
//
// Each frame is timed by its place in the video at Jellyfin's frame rate, not by when the file says to show it, and the frame nearest each step of
// the interval is taken. Width is the widest Jellyfin is set to make them, Quality its qscale, and Threads how many it encodes the pictures with.
//
// On the processor, a video whose picture changes size partway, as an advert cut into a recording does, is taken past the change as one: Jellyfin
// takes the thumbnails after it at the wrong times, or fails.
func (o Options) JellyfinArgs(video string, s Stream, dir string) []string {
	rate := s.FrameRate
	if rate <= 0 {
		rate = 30
	}
	every := strconv.FormatFloat(float64(float32(1/o.Interval.Seconds())), 'g', -1, 64)
	filter := fmt.Sprintf("setpts=N/%.3f/TB,fps=%s,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709,", rate, every)

	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if o.OnCard(s) {
		scale := "scale_cuda=format=yuv420p"
		if w, h, scaled := s.Size(o.Width); scaled {
			scale = fmt.Sprintf("scale_cuda=w=%d:h=%d:format=yuv420p", w, h)
		}
		filter += scale + ",hwdownload,format=yuv420p"

		args = append(args, "-init_hw_device", "cuda=cu:0", "-filter_hw_device", "cu", "-hwaccel", "cuda", "-hwaccel_output_format", "cuda", "-noautorotate", "-hwaccel_flags", "+unsafe_output", "-threads", "1", "-i", "file:"+video, "-noautoscale")
	} else {
		filter += fmt.Sprintf(`scale=trunc(min(max(iw\,ih*(a*sar))\,%d)/2)*2:trunc(ow/(a*sar)/2)*2,format=yuv420p`, s.Widest(o.Width))

		// Jellyfin sets the threads to decode with only when it is not allowed the card at all
		if o.HWAccel == "" {
			args = append(args, "-threads", strconv.Itoa(o.Threads))
		}
		// ebb's own: where the picture changes size partway, Jellyfin's ffmpeg starts counting the frames again, and takes the rest at the wrong times
		args = append(args, "-reinit_filter", "0", "-i", "file:"+video)
	}

	return append(args, "-map", "0:"+strconv.Itoa(s.Index), "-an", "-sn", "-vf", filter, "-threads", strconv.Itoa(o.Threads), "-c:v", "mjpeg", "-qscale:v", strconv.Itoa(o.Quality), "-fps_mode", "passthrough", "-f", "image2", filepath.Join(dir, "%08d.jpg"))
}
