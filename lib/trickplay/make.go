package trickplay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Settings is how Jellyfin is set to make thumbnails, as its system.xml says.
type Settings struct {
	// Interval is how far apart the thumbnails are, and Widths how wide each set of them is: a set is made for each.
	Interval time.Duration
	Widths   []int
	// Columns and Rows is how many thumbnails each sheet holds across and down.
	Columns int
	Rows    int
	// Qscale is how well ffmpeg keeps each thumbnail, 2 the best and 31 the worst, Quality how well each sheet is kept, out of 100, and Threads how
	// many threads ffmpeg writes the thumbnails with.
	Qscale  int
	Quality int
	Threads int
	// KeyFrames is whether Jellyfin takes key frames alone, which ebb does not copy.
	KeyFrames bool
}

// ReadSettings reads Jellyfin's trickplay settings from its system.xml, each one it does not hold being Jellyfin's own default.
func ReadSettings(path string) (Settings, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // Jellyfin's settings, beside the database the user named
	if err != nil {
		return Settings{}, err
	}

	var cfg struct {
		Trickplay struct {
			Interval     int
			Widths       []int `xml:"WidthResolutions>int"`
			TileWidth    int
			TileHeight   int
			Qscale       int
			JpegQuality  int
			Threads      int  `xml:"ProcessThreads"`
			KeyFrameOnly bool `xml:"EnableKeyFrameOnlyExtraction"`
		} `xml:"TrickplayOptions"`
	}
	t := &cfg.Trickplay
	t.Interval, t.TileWidth, t.TileHeight, t.Qscale, t.JpegQuality, t.Threads = 10000, 10, 10, 4, 90, 1
	if err := xml.Unmarshal(raw, &cfg); err != nil {
		return Settings{}, fmt.Errorf("%s cannot be read: %w", path, err)
	}
	if len(t.Widths) == 0 {
		t.Widths = []int{320}
	}

	// Jellyfin takes no thumbnails closer than a second apart, whatever it is set to
	return Settings{Interval: time.Duration(max(t.Interval, 1000)) * time.Millisecond, Widths: t.Widths, Columns: t.TileWidth, Rows: t.TileHeight, Qscale: t.Qscale, Quality: t.JpegQuality, Threads: t.Threads, KeyFrames: t.KeyFrameOnly}, nil
}

// JPEG is libjpeg-turbo's djpeg and cjpeg: the programs of the picture library Jellyfin reads thumbnails and writes sheets with, so sheets made
// with them are as near Jellyfin's as the thumbnails allow, and the same size on disk.
type JPEG struct {
	Djpeg string
	Cjpeg string
}

// Check runs each program to see that it can be run and is libjpeg-turbo's, and says what to do when it is not.
func (j JPEG) Check(ctx context.Context) error {
	for _, program := range []string{j.Djpeg, j.Cjpeg} {
		// each says its version and stops, as it is given nothing to read
		out, err := exec.CommandContext(ctx, program, "-version").CombinedOutput() //nolint:gosec // the program is the user's own setting
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("there is no %s to run: install libjpeg-turbo (brew install jpeg-turbo, or apt install libjpeg-turbo-progs)", program)
		}
		if !bytes.Contains(out, []byte("libjpeg-turbo")) {
			return fmt.Errorf("%s does not say it is libjpeg-turbo's: %s", program, strings.TrimSpace(string(out)))
		}
	}

	return nil
}

// Sheets lays the thumbnails out as Jellyfin does: columns across and rows down on each sheet, left to right and then top to bottom, every sheet the
// full size and black after its last thumbnail, each kept as a JPEG at quality. It returns them, and how big each thumbnail is. A thumbnail of
// another size than the first is an error, as it is to Jellyfin.
func (j JPEG) Sheets(ctx context.Context, frames [][]byte, columns, rows, quality int) (sheets [][]byte, w, h int, err error) {
	if len(frames) == 0 {
		return nil, 0, 0, errors.New("there are no thumbnails to lay out")
	}

	per := columns * rows
	for start := 0; start < len(frames); start += per {
		var sheet []byte
		for k, frame := range frames[start:min(start+per, len(frames))] {
			pw, ph, px, err := j.decode(ctx, frame)
			if err != nil {
				return nil, 0, 0, fmt.Errorf("thumbnail %d: %w", start+k, err)
			}
			if sheet == nil {
				if w == 0 {
					w, h = pw, ph
				}
				sheet = make([]byte, w*columns*h*rows*3)
			}
			if pw != w || ph != h {
				return nil, 0, 0, fmt.Errorf("thumbnail %d is %dx%d, where the first is %dx%d", start+k, pw, ph, w, h)
			}

			x, y, stride := (k%columns)*w, (k/columns)*h, w*columns*3
			for line := range h {
				copy(sheet[(y+line)*stride+x*3:], px[line*w*3:(line+1)*w*3])
			}
		}

		jpg, err := j.encode(ctx, w*columns, h*rows, sheet, quality)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("sheet %d: %w", len(sheets), err)
		}
		sheets = append(sheets, jpg)
	}

	return sheets, w, h, nil
}

// decode reads a JPEG into its size and its pixels, three bytes each, a row at a time from the top.
func (j JPEG) decode(ctx context.Context, jpg []byte) (w, h int, px []byte, err error) {
	out, err := run(ctx, j.Djpeg, jpg, "-rgb")
	if err != nil {
		return 0, 0, nil, err
	}

	r := bufio.NewReader(bytes.NewReader(out))
	var magic string
	var top int
	if _, err := fmt.Fscan(r, &magic, &w, &h, &top); err != nil || magic != "P6" || top != 255 {
		return 0, 0, nil, fmt.Errorf("%s gave back something other than a picture", filepath.Base(j.Djpeg))
	}
	// a single space ends the header
	if _, err := r.ReadByte(); err != nil {
		return 0, 0, nil, err
	}
	px = make([]byte, w*h*3)
	if _, err := io.ReadFull(r, px); err != nil {
		return 0, 0, nil, fmt.Errorf("%s gave back part of a picture: %w", filepath.Base(j.Djpeg), err)
	}

	return w, h, px, nil
}

// encode writes pixels, three bytes each, as a JPEG at quality, with the tables made for the picture as Jellyfin's are.
func (j JPEG) encode(ctx context.Context, w, h int, px []byte, quality int) ([]byte, error) {
	in := append(fmt.Appendf(nil, "P6\n%d %d\n255\n", w, h), px...)

	return run(ctx, j.Cjpeg, in, "-quality", strconv.Itoa(quality), "-optimize")
}

// run runs one of the programs, handing it in and giving back what it wrote. What it says when it fails is the error.
func run(ctx context.Context, program string, in []byte, args ...string) ([]byte, error) {
	var out, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, program, args...) //nolint:gosec // the program is the user's own setting
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s failed: %w: %s", filepath.Base(program), err, strings.TrimSpace(stderr.String()))
	}

	return out.Bytes(), nil
}

// Write puts the sheets where Jellyfin keeps this set of thumbnails, named 0.jpg, 1.jpg and on, for Jellyfin to find. They are written into a
// hidden folder first and moved into place once all are there, so Jellyfin never finds half a set. A set already there is left as it is, and said.
func Write(root string, i Info, sheets [][]byte) error {
	dir := i.Folder(root)
	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("%s is already there", dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	// the hidden folder is beside the video's own, where Jellyfin never clears out what it does not know
	item := filepath.Dir(dir)
	if err := os.MkdirAll(filepath.Dir(item), 0o755); err != nil { //nolint:gosec // Jellyfin has to read what is in it
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(item), ".ebb-"+filepath.Base(item)+"-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	for n, sheet := range sheets {
		if err := os.WriteFile(filepath.Join(tmp, strconv.Itoa(n)+".jpg"), sheet, 0o644); err != nil { //nolint:gosec // Jellyfin has to read it
			return err
		}
	}
	if err := os.Chmod(tmp, 0o755); err != nil { //nolint:gosec // Jellyfin has to read what is in it
		return err
	}
	if err := os.MkdirAll(item, 0o755); err != nil { //nolint:gosec // Jellyfin has to read what is in it
		return err
	}
	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("%s was made while these were", dir)
	}

	return os.Rename(tmp, dir)
}
