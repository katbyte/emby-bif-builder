package trickplay_test

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/trickplay"
)

// Jellyfin's settings are read from its system.xml, and what it does not hold is Jellyfin's own default.
func TestReadingJellyfinsSettings(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(options string) string {
		path := filepath.Join(dir, strings.ReplaceAll(t.Name(), "/", "-")+".xml")
		xml := `<?xml version="1.0" encoding="utf-8"?><ServerConfiguration><TrickplayOptions>` + options + `</TrickplayOptions></ServerConfiguration>`
		if err := os.WriteFile(path, []byte(xml), 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	// as kt's server is set
	got, err := trickplay.ReadSettings(write(`<EnableHwAcceleration>true</EnableHwAcceleration><EnableKeyFrameOnlyExtraction>false</EnableKeyFrameOnlyExtraction><Interval>10000</Interval><WidthResolutions><int>640</int></WidthResolutions><TileWidth>10</TileWidth><TileHeight>10</TileHeight><Qscale>2</Qscale><JpegQuality>90</JpegQuality><ProcessThreads>6</ProcessThreads>`))
	if err != nil {
		t.Fatal(err)
	}
	want := trickplay.Settings{Interval: 10 * time.Second, Widths: []int{640}, Columns: 10, Rows: 10, Qscale: 2, Quality: 90, Threads: 6}
	if got.Interval != want.Interval || !slices.Equal(got.Widths, want.Widths) || got.Columns != 10 || got.Rows != 10 || got.Qscale != 2 || got.Quality != 90 || got.Threads != 6 || got.KeyFrames {
		t.Errorf("read %+v, want %+v", got, want)
	}

	// nothing set is Jellyfin's defaults, and an interval under a second is a second, as Jellyfin makes it
	got, err = trickplay.ReadSettings(write(`<Interval>500</Interval><EnableKeyFrameOnlyExtraction>true</EnableKeyFrameOnlyExtraction>`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Interval != time.Second || !slices.Equal(got.Widths, []int{320}) || got.Columns != 10 || got.Qscale != 4 || got.Quality != 90 || got.Threads != 1 || !got.KeyFrames {
		t.Errorf("read %+v, want Jellyfin's defaults, a second apart, key frames alone", got)
	}

	if _, err := trickplay.ReadSettings(filepath.Join(dir, "missing.xml")); err == nil {
		t.Error("settings that are not there were read")
	}
}

// turbo is libjpeg-turbo's programs. A test without them is skipped.
func turbo(t *testing.T) trickplay.JPEG {
	t.Helper()

	j := trickplay.JPEG{Djpeg: "djpeg", Cjpeg: "cjpeg"}
	for _, p := range []string{j.Djpeg, j.Cjpeg} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip("libjpeg-turbo is not installed")
		}
	}
	if err := j.Check(t.Context()); err != nil {
		t.Fatal(err)
	}

	return j
}

// thumbnail is a 16x8 JPEG painted shade k.
func thumbnail(t *testing.T, k int) []byte {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, 16, 8))
	for y := range 8 {
		for x := range 16 {
			img.Set(x, y, color.RGBA{R: shade(k), G: shade(k), B: shade(k), A: 255})
		}
	}

	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}

	return b.Bytes()
}

// decode reads a JPEG, failing the test when it cannot.
func decode(t *testing.T, pic []byte) image.Image {
	t.Helper()

	img, err := jpeg.Decode(bytes.NewReader(pic))
	if err != nil {
		t.Fatal(err)
	}

	return img
}

// The thumbnails are laid out as Jellyfin lays them: across and then down, every sheet full size and black after the last, and cutting them back
// out gives each in its place.
func TestSheetsAreLaidOutAsJellyfinsAre(t *testing.T) {
	t.Parallel()

	j := turbo(t)
	frames := make([][]byte, 0, 8)
	for k := range 8 {
		frames = append(frames, thumbnail(t, k))
	}

	sheets, w, h, err := j.Sheets(t.Context(), frames, 3, 2, 90)
	if err != nil {
		t.Fatal(err)
	}
	if len(sheets) != 2 || w != 16 || h != 8 {
		t.Fatalf("laid out %d sheets of %dx%d thumbnails, want 2 of 16x8", len(sheets), w, h)
	}

	root := t.TempDir()
	if err := trickplay.Write(root, eight, sheets); err != nil {
		t.Fatal(err)
	}
	cut, err := trickplay.Cut(t.Context(), root, eight, 95)
	if err != nil {
		t.Fatal(err)
	}
	for k, f := range cut {
		got, _, _, _ := decode(t, f).At(8, 4).RGBA()
		if diff := int(got>>8) - int(shade(k)); diff < -6 || diff > 6 {
			t.Errorf("thumbnail %d is shade %d, want about %d: laid out in the wrong place", k, got>>8, shade(k))
		}
	}

	// the last sheet holds two, and is black where the other four would be
	last := decode(t, sheets[1])
	if b := last.Bounds(); b.Dx() != 48 || b.Dy() != 16 {
		t.Errorf("the last sheet is %dx%d, want the full 48x16", b.Dx(), b.Dy())
	}
	if r, _, _, _ := last.At(40, 12).RGBA(); r>>8 > 4 {
		t.Errorf("the last sheet is shade %d after its last thumbnail, want black", r>>8)
	}

	// a thumbnail of another size than the first is turned away, as Jellyfin turns it away
	img := image.NewRGBA(image.Rect(0, 0, 32, 8))
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := j.Sheets(t.Context(), append(frames[:2:2], b.Bytes()), 3, 2, 90); err == nil || !strings.Contains(err.Error(), "thumbnail 2 is 32x8") {
		t.Errorf("a thumbnail of another size gave %v, want it named", err)
	}
}

// A set is written where Jellyfin keeps it, with nothing left behind, and a set already there is left as it is.
func TestWritingASet(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sheets := [][]byte{[]byte("first"), []byte("second")}
	if err := trickplay.Write(root, eight, sheets); err != nil {
		t.Fatal(err)
	}

	dir := eight.Folder(root)
	for n, want := range sheets {
		got, err := os.ReadFile(filepath.Join(dir, []string{"0.jpg", "1.jpg"}[n])) //nolint:gosec // the test's own file
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("sheet %d holds %q (%v), want %q", n, got, err, want)
		}
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("the folder is %v (%v), want one anyone can read", info.Mode(), err)
	}

	// the hidden folder the sheets were written in is gone
	beside, err := os.ReadDir(filepath.Dir(filepath.Dir(dir)))
	if err != nil {
		t.Fatal(err)
	}
	if len(beside) != 1 || beside[0].Name() != filepath.Base(filepath.Dir(dir)) {
		t.Errorf("left beside the video's folder: %v", beside)
	}

	if err := trickplay.Write(root, eight, [][]byte{[]byte("other")}); err == nil || !strings.Contains(err.Error(), "already there") {
		t.Errorf("writing over a set gave %v, want it said and left", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "0.jpg")); string(got) != "first" { //nolint:gosec // the test's own file
		t.Errorf("the set already there was changed to %q", got)
	}
}
