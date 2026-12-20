package cli

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gookit/color"
	"github.com/katbyte/emby-bif-builder/lib/servertest"
	"github.com/katbyte/emby-bif-builder/lib/trickplay"
	"github.com/katbyte/go-kt/cout"
	"github.com/spf13/viper"
)

// alone cuts a test off from the settings of whoever runs it: viper and the output as they start, an empty home and working directory, and none of
// the program's variables set. viper is global, so none of these tests can run in parallel.
func alone(t *testing.T) {
	t.Helper()

	viper.Reset()
	t.Cleanup(viper.Reset)
	level, out, errs := cout.Level, cout.Out, cout.Err
	t.Cleanup(func() { cout.Level, cout.Out, cout.Err = level, out, errs }) //nolint:reassign // each command points cout at its own output, and this puts it back
	// what is printed is read as text, without the colours a terminal would show
	colours := color.Enable
	color.Enable = false
	t.Cleanup(func() { color.Enable = colours })

	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	t.Setenv(configEnv, "")
	for _, env := range envNames {
		t.Setenv(env, "")
	}
}

// set points the program at the made-up servers, and keeps the record of changes in the test's own folder.
func set(t *testing.T, s *servertest.Servers) string {
	t.Helper()

	s.Done()
	record := filepath.Join(t.TempDir(), "changes.tsv")
	for name, value := range map[string]string{"emby-db-path": s.EmbyDB, "jf-db-path": s.JellyfinDB, "jf-trickplay-path": s.Trickplay, "media-paths": s.MediaPaths(), "record": record} {
		t.Setenv(envNames[name], value)
	}

	return record
}

// run executes the program with these arguments and gives back what it printed, and what it said went wrong.
func run(t *testing.T, args ...string) (printed, said string, err error) {
	t.Helper()

	root, err := Make()
	if err != nil {
		t.Fatalf("Make: %v", err)
	}

	var out, errs bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errs)
	root.SetArgs(args)
	err = root.ExecuteContext(t.Context())

	return out.String(), errs.String(), err
}

// library is a TV library and a films one, each video in a state copy, upgrade or build has to tell apart.
type library struct {
	*servertest.Servers
	// fresh has Jellyfin thumbnails and no BIF; narrow has Emby's own 320-wide BIF; twice has that and an old bare one too; built has no
	// thumbnails and no BIF; wide has a 640-wide BIF Emby did not make; gone is a video Emby has whose file is not there.
	fresh, narrow, twice, built, wide, gone string
	// film has 544-wide thumbnails, and trailer, an extra, thumbnails and no BIF.
	film, trailer string
	// freshThumbnails and narrowThumbnails are Jellyfin's sets for fresh and narrow.
	freshThumbnails, narrowThumbnails trickplay.Info
}

func newLibrary(t *testing.T) *library {
	t.Helper()

	s := servertest.New(t)
	l := &library{Servers: s}
	s.Library("TV", "tvshows", "tv")
	s.Library("Movies", "movies", "movies")
	s.Show("tv/Show (2020)")

	l.fresh = s.Episode("tv/Show (2020)/Season 1/Show - 01x01 - Fresh.mkv")
	l.freshThumbnails = s.Thumbnails(l.fresh, 64, 36, 23)

	l.narrow = s.Episode("tv/Show (2020)/Season 1/Show - 01x02 - Narrow.mkv")
	l.narrowThumbnails = s.Thumbnails(l.narrow, 64, 36, 23)
	s.BIF(l.narrow, "Show - 01x02 - Narrow-320-10.bif", 32, 18, 23)

	l.twice = s.Episode("tv/Show (2020)/Season 1/Show - 01x03 - Twice.mkv")
	s.Thumbnails(l.twice, 64, 36, 23)
	s.BIF(l.twice, "Show - 01x03 - Twice-320-10.bif", 32, 18, 23)
	s.BIF(l.twice, "Show - 01x03 - Twice.bif", 32, 18, 23)

	l.built = s.Episode("tv/Show (2020)/Season 1/Show - 01x04 - Built.mkv")

	l.wide = s.Episode("tv/Show (2020)/Season 1/Show - 01x05 - Wide.mkv")
	s.Thumbnails(l.wide, 64, 36, 23)
	s.BIF(l.wide, "Show - 01x05 - Wide-640-10.bif", 64, 36, 23)

	l.gone = s.Episode("tv/Show (2020)/Season 1/Show - 01x06 - Gone.mkv")
	if err := os.Remove(s.Local(l.gone)); err != nil {
		t.Fatal(err)
	}

	l.film = s.Film("movies/Film (2000)/Film (2000).mkv")
	s.Thumbnails(l.film, 54, 40, 5)
	l.trailer = s.Trailer("movies/Film (2000)/trailers/Film (2000)-trailer.mkv")
	s.Thumbnails(l.trailer, 64, 36, 3)

	return l
}

// bif is where the test finds the BIF of this name beside the video at path.
func (l *library) bif(path, name string) string {
	return filepath.Join(filepath.Dir(l.Local(path)), name)
}

// files is every file under the media folder, for seeing what a run changed.
func (l *library) files(t *testing.T) []string {
	t.Helper()

	var all []string
	if err := filepath.WalkDir(l.Media, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			all = append(all, strings.TrimPrefix(path, l.Media))
		}

		return err
	}); err != nil {
		t.Fatal(err)
	}

	return all
}

// TestStatsCountsEachLibrary counts films, shows, episodes and extras, what has a BIF, and what copy would do, library by library.
func TestScanCountsEachLibrary(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	set(t, l.Servers)

	out, _, err := run(t, "scan")
	if err != nil {
		t.Fatal(err)
	}

	// library, films, shows, episodes, extras, with a BIF, without, not found, Jellyfin has, to copy, to upgrade
	for _, want := range [][]string{
		{"Movies", "1", "0", "0", "1", "0", "1", "0", "1", "1", "0"},
		{"TV", "0", "1", "6", "0", "3", "2", "1", "4", "1", "2"},
		{"total", "1", "1", "6", "1", "3", "3", "1", "5", "2", "2"},
	} {
		if !hasRow(out, want) {
			t.Errorf("no row %v in:\n%s", want, out)
		}
	}
	for _, want := range []string{"BIFs beside the films and episodes: 4", "by width:  32: 3, 64: 1", "by name:   -320-10: 2, -640-10: 1, bare: 1", "Jellyfin has thumbnails of 5 of these videos", "by width:  64: 4, 54: 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("the counts lack %q:\n%s", want, out)
		}
	}
}

// hasRow says whether the output has a line of these fields.
func hasRow(out string, want []string) bool {
	for line := range strings.Lines(out) {
		if slices.Equal(strings.Fields(line), want) {
			return true
		}
	}

	return false
}

// TestADryRunChangesNothing says what copy would do, and does none of it.
func TestADryRunChangesNothing(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	record := set(t, l.Servers)
	before := l.files(t)

	out, _, err := run(t, "copy", "--upgrade", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}

	if after := l.files(t); !slices.Equal(before, after) {
		t.Errorf("a dry run changed the files from %v to %v", before, after)
	}
	if _, err := os.Stat(record); err == nil {
		t.Error("a dry run started a record of changes")
	}
	// each says which of how many it is, what it would do and why, what its BIF would be cut from and where it would go
	for _, want := range []string{
		"[2/4] would make    Show - 01x01 - Fresh-64-10.bif: no BIF\n      in            " + filepath.Dir(l.Local(l.fresh)) + "\n      from          Jellyfin's 23 thumbnails on 1 sheet in " + l.freshThumbnails.Folder(l.Trickplay) + "\n",
		"would upgrade Show - 01x02 - Narrow-64-10.bif: its BIF is 32 wide, Jellyfin's thumbnails 64\n",
		"would make 2, would upgrade 2, would remake 0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the dry run does not say %q:\n%s", want, out)
		}
	}
}

// TestCopyCutsJellyfinsThumbnails makes a BIF for each video with thumbnails and none of its own: Jellyfin's thumbnails, in order, as wide as
// Jellyfin's, named as Emby names its own, with ebb's note in it. A video that has one, even a narrower one, is left without --upgrade.
func TestCopyCutsJellyfinsThumbnails(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	record := set(t, l.Servers)

	out, _, err := run(t, "copy")
	if err != nil {
		t.Fatal(err)
	}

	made := l.bif(l.fresh, "Show - 01x01 - Fresh-64-10.bif")
	info := servertest.Read(t, made)
	if info.Frames != 23 || info.Width != 64 || info.Height != 36 || info.Interval != 10*time.Second || !strings.HasPrefix(info.Note, "jellyfin ") {
		t.Errorf("the BIF made holds %+v, want 23 pictures 64x36 ten seconds apart with ebb's note", info)
	}
	for k, pic := range servertest.Frames(t, made) {
		if got, want := int(servertest.ShadeOf(t, pic)), int(servertest.Shade(k)); got < want-6 || got > want+6 {
			t.Errorf("picture %d is shade %d, want about %d: not thumbnail %d", k, got, want, k)
		}
	}

	if info := servertest.Read(t, l.bif(l.film, "Film (2000)-54-10.bif")); info.Width != 54 || info.Frames != 5 {
		t.Errorf("the film's BIF holds %+v, want Jellyfin's 5 pictures 54 wide", info)
	}
	if info := servertest.Read(t, l.bif(l.narrow, "Show - 01x02 - Narrow-320-10.bif")); info.Width != 32 {
		t.Errorf("without --upgrade the narrow BIF was replaced: it is now %d wide", info.Width)
	}
	if _, err := os.Stat(l.bif(l.trailer, "Film (2000)-trailer-64-10.bif")); err == nil {
		t.Error("the trailer was given a BIF without --extras")
	}

	if !strings.Contains(out, "made 2, upgraded 0, remade 0, failed 0") {
		t.Errorf("the totals are wrong:\n%s", out)
	}
	// each is said as it starts, and again once it is made, with how many of how many are done, what it holds, its folder and what it was cut from
	for _, want := range []string{
		" making    Show - 01x01 - Fresh-64-10.bif: no BIF\n",
		"] made      Show - 01x01 - Fresh-64-10.bif: 23 pictures, 64x36, ",
		"      in        " + filepath.Dir(made) + "\n      from      Jellyfin's 23 thumbnails on 1 sheet in " + l.freshThumbnails.Folder(l.Trickplay) + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("copy does not say %q:\n%s", want, out)
		}
	}
	if lines := recorded(t, record); len(lines) != 2 || !strings.Contains(lines[0], "\twrote\t") {
		t.Errorf("the record holds %q, want the two BIFs written", lines)
	}
	leftovers(t, l)

	// a second run finds every one done
	out, _, err = run(t, "copy")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "made 0, upgraded 0, remade 0, failed 0") {
		t.Errorf("a second run did more:\n%s", out)
	}
}

// recorded is the record's lines.
func recorded(t *testing.T, path string) []string {
	t.Helper()

	raw, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// leftovers fails the test if a hidden file a BIF was written to was left behind.
func leftovers(t *testing.T, l *library) {
	t.Helper()

	for _, f := range l.files(t) {
		if strings.Contains(f, ".ebb-tmp") {
			t.Errorf("%s was left behind", f)
		}
	}
}

// TestUpgradeReplacesNarrowerBIFs replaces Emby's 320-wide BIFs with Jellyfin's wider thumbnails, and removes any other BIF beside the video, so
// Emby has one to choose. What was removed is in the record.
func TestUpgradeReplacesNarrowerBIFs(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	record := set(t, l.Servers)

	out, _, err := run(t, "copy", "--upgrade")
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range []string{l.narrow, l.twice} {
		name := strings.TrimSuffix(filepath.Base(v), ".mkv") + "-64-10.bif"
		if info := servertest.Read(t, l.bif(v, name)); info.Width != 64 || !strings.HasPrefix(info.Note, "jellyfin ") {
			t.Errorf("%s holds %+v, want Jellyfin's 64-wide thumbnails", name, info)
		}
	}
	// the new BIFs are named for what they hold, and every old one beside them is removed
	for _, old := range []string{l.bif(l.narrow, "Show - 01x02 - Narrow-320-10.bif"), l.bif(l.twice, "Show - 01x03 - Twice-320-10.bif"), l.bif(l.twice, "Show - 01x03 - Twice.bif")} {
		if _, err := os.Stat(old); err == nil {
			t.Errorf("the old BIF %s beside the upgraded one is still there", filepath.Base(old))
		}
	}
	if info := servertest.Read(t, l.bif(l.wide, "Show - 01x05 - Wide-640-10.bif")); info.Note != "" {
		t.Error("a BIF as wide as Jellyfin's was replaced")
	}

	if !strings.Contains(out, "made 2, upgraded 2, remade 0, failed 0") || !strings.Contains(out, "removed 3 old BIFs") {
		t.Errorf("the totals are wrong:\n%s", out)
	}
	bare := l.bif(l.twice, "Show - 01x03 - Twice.bif")
	if lines := recorded(t, record); !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "\tremoved\t"+bare+"\t") }) {
		t.Errorf("the record does not hold the bare BIF's removal: %q", lines)
	}
	leftovers(t, l)
}

// TestRemakeWhenJellyfinMadeItsThumbnailsAgain cuts a BIF ebb made again once Jellyfin has made the thumbnails it was cut from again, and no other.
func TestRemakeWhenJellyfinMadeItsThumbnailsAgain(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	set(t, l.Servers)

	if _, _, err := run(t, "copy"); err != nil {
		t.Fatal(err)
	}

	// Jellyfin writes the fresh episode's sheets again
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(l.freshThumbnails.Folder(l.Trickplay), "0.jpg"), later, later); err != nil {
		t.Fatal(err)
	}

	out, said, err := run(t, "copy")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "made 0, upgraded 0, remade 1, failed 0") || !strings.Contains(out, "] remade    Show - 01x01 - Fresh-64-10.bif: ") {
		t.Errorf("the BIF was not cut again:\n%s", out)
	}
	// the look at Jellyfin's folders is said as it starts and ends, as over a share it can take minutes
	for _, want := range []string{"checking whether Jellyfin has made again the thumbnails of 2 videos ebb cut BIFs from\n", "checked 2 thumbnail folders, in "} {
		if !strings.Contains(said, want) {
			t.Errorf("the run did not say %q:\n%s", want, said)
		}
	}
}

// TestCheckingTheThumbnailsSaysWhatIsSlow says how far the look at Jellyfin's folders has got, and which one the share has not answered about.
func TestCheckingTheThumbnailsSaysWhatIsSlow(t *testing.T) {
	alone(t)

	if got, want := color.ClearTag(checked(5000, 20163)), "checked 5,000 of 20,163 thumbnail folders, 24%"; got != want {
		t.Errorf("checked is %q, want %q", got, want)
	}
	if got, want := color.ClearTag(slow(45*time.Second, "/v/Show - 01x01 - Fresh.mkv", "/t/ab/ab12/64 - 10x10")), "; the share has not answered for 45s about the thumbnails of Show - 01x01 - Fresh.mkv in /t/ab/ab12/64 - 10x10"; got != want {
		t.Errorf("slow is %q, want %q", got, want)
	}
}

// TestLimitStopsAfterSoMany makes no more BIFs than --limit says.
func TestLimitStopsAfterSoMany(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	set(t, l.Servers)

	out, _, err := run(t, "copy", "--upgrade", "--limit", "1", "--workers", "1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "made 1, upgraded 0, remade 0, failed 0") {
		t.Errorf("--limit 1 did more than one:\n%s", out)
	}
}

// TestNamingTheBIFs names what is written by its width, or bare, when --name says so.
func TestNamingTheBIFs(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	set(t, l.Servers)

	if _, _, err := run(t, "copy", "--name", "size"); err != nil {
		t.Fatal(err)
	}
	servertest.Read(t, l.bif(l.fresh, "Show - 01x01 - Fresh-64-10.bif"))
	servertest.Read(t, l.bif(l.film, "Film (2000)-54-10.bif"))

	if _, _, err := run(t, "copy", "--name", "tiny"); err == nil || !strings.Contains(err.Error(), "--name (EMBY_BIF_BUILDER_NAME)") {
		t.Errorf("a name ebb does not know gave %v, want it said which setting", err)
	}
}

// TestExtrasGetBIFsWhenAskedFor gives the trailer a BIF too with --extras.
func TestExtrasGetBIFsWhenAskedFor(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	set(t, l.Servers)

	if _, _, err := run(t, "copy", "--extras", "--libraries", "movies"); err != nil {
		t.Fatal(err)
	}
	servertest.Read(t, l.bif(l.trailer, "Film (2000)-trailer-64-10.bif"))
	if _, err := os.Stat(l.bif(l.fresh, "Show - 01x01 - Fresh-64-10.bif")); err == nil {
		t.Error("--libraries movies gave the TV library BIFs too")
	}

	if _, _, err := run(t, "copy", "--libraries", "Cartoons"); err == nil || !strings.Contains(err.Error(), "it has Movies, TV") {
		t.Errorf("a library Emby does not have gave %v, want the ones it has listed", err)
	}
}

// TestWhatEachCommandNeeds says which settings are missing, by flag and variable.
func TestWhatEachCommandNeeds(t *testing.T) {
	alone(t)

	_, _, err := run(t, "copy")
	if err == nil || !strings.Contains(err.Error(), "--emby-db-path (EMBY_BIF_BUILDER_EMBY_DB_PATH)") || !strings.Contains(err.Error(), "--jf-trickplay-path (EMBY_BIF_BUILDER_JF_TRICKPLAY_PATH)") {
		t.Errorf("copy with nothing set gave %v, want the settings it needs named", err)
	}

	_, _, err = run(t, "scan", "--workers", "0")
	if err == nil || !strings.Contains(err.Error(), "--workers") {
		t.Errorf("no workers gave %v", err)
	}

	_, _, err = run(t, "scan", "--read-workers", "0")
	if err == nil || !strings.Contains(err.Error(), "--read-workers") {
		t.Errorf("no read workers gave %v", err)
	}
}

// TestLookup says what a video has, found by its path, by a BIF beside it, or by Jellyfin's ID for it.
func TestLookup(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	set(t, l.Servers)

	out, _, err := run(t, "lookup", l.narrow, l.bif(l.twice, "Show - 01x03 - Twice.bif"), strings.ToLower(l.freshThumbnails.ItemID))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		l.narrow + "\n",
		"Emby:       episode",
		"BIF:        Show - 01x02 - Narrow-320-10.bif",
		"32x18, 23 pictures 10s apart",
		"thumbnails: 64x36, 23 of them 10s apart, on sheets of 10x10",
		"copy would leave: its BIF is 32 wide, Jellyfin's thumbnails 64: --upgrade replaces it",
		"copy --upgrade would upgrade",
		l.twice + "\n",
		"BIF:        Show - 01x03 - Twice.bif",
		l.fresh + "\n",
		"copy would make: no BIF",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lookup does not say %q:\n%s", want, out)
		}
	}

	out, _, err = run(t, "lookup", l.Local(l.fresh))
	if err != nil || !strings.HasPrefix(out, l.fresh+"\n") {
		t.Errorf("looking up the video where it is found here gave %v:\n%s", err, out)
	}

	out, _, err = run(t, "lookup", "no-such-thing.mkv")
	if err == nil || !strings.Contains(out, "nothing has it") {
		t.Errorf("looking up nothing gave %v:\n%s", err, out)
	}
}

// TestStrays lists the BIFs whose video is gone, and removes them with --remove, recording each, while a BIF whose video is there stays.
func TestScanAndCleanStrays(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	record := set(t, l.Servers)
	stray := l.BIF(l.gone, "Show - 01x06 - Gone-320-10.bif", 32, 18, 23)

	out, _, err := run(t, "scan")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "stray     "+stray+": no video of its name beside it") || !strings.Contains(out, "  strays:    1, ") {
		t.Errorf("scan does not list and count the gone video's BIF:\n%s", out)
	}

	out, _, err = run(t, "clean", "--dry-run")
	if err != nil || !strings.Contains(out, "would remove "+stray+": ") || !strings.Contains(out, "would remove 1 stray, ") {
		t.Errorf("clean --dry-run does not say it would remove the stray (%v):\n%s", err, out)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Error("scanning, or a dry run of clean, removed a stray")
	}

	out, _, err = run(t, "clean")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stray); err == nil {
		t.Error("the stray is still there")
	}
	if !strings.Contains(out, "removed 1 stray, ") {
		t.Errorf("the totals are wrong:\n%s", out)
	}
	if lines := recorded(t, record); len(lines) != 1 || !strings.Contains(lines[0], "\tremoved\t"+stray+"\tstray: no video of its name beside it") {
		t.Errorf("the record holds %q", lines)
	}
	servertest.Read(t, l.bif(l.narrow, "Show - 01x02 - Narrow-320-10.bif"))
}

// TestVersion prints the program's name and version.
// scan lists each BIF that cannot be read, or whose pictures stop well before its video ends or run well past it, with the run that replaces it,
// counts them, and changes nothing. Reading every picture finds a picture past the first that cannot be shown.
func TestScanFindsWrongBIFs(t *testing.T) {
	alone(t)
	l := newLibrary(t)

	// narrow's BIF is cut short, built's holds one picture of nearly four minutes, and wide's runs well past its video's minute. twice's videos have
	// no length, so its BIFs are only checked for whether they can be read
	narrow := l.bif(l.narrow, "Show - 01x02 - Narrow-320-10.bif")
	fi, err := os.Stat(narrow)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(narrow, fi.Size()-100); err != nil {
		t.Fatal(err)
	}
	built := l.BIF(l.built, "Show - 01x04 - Built-320-10.bif", 32, 18, 1)
	wide := l.bif(l.wide, "Show - 01x05 - Wide-640-10.bif")
	l.Length(l.narrow, 230*time.Second)
	l.Length(l.built, 230*time.Second)
	l.Length(l.wide, time.Minute)
	set(t, l.Servers)
	before := l.files(t)

	out, _, err := run(t, "scan")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"broken    " + narrow + ": cut short: its pictures run to byte ",
		"short     " + built + ": its 1 picture covers 10s, where Emby has the video as 3m 50s long; build --upgrade replaces it\n",
		"long      " + wide + ": its 23 pictures cover 3m 50s, where Emby has the video as 1m 00s long\n",
		"  wrong:     1 broken, 1 short, 1 long; copy --upgrade replaces 1; build --upgrade replaces 1\n",
		"             1 hold a single picture, 1 of them short for their video\n",
		"Emby has no length for the videos of 2 BIFs, so those were only checked for whether they can be read\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scan does not say %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "; copy --upgrade replaces it\n") {
		t.Errorf("scan does not say copy --upgrade replaces the broken BIF:\n%s", out)
	}

	// the third picture of twice's bare BIF is spoilt where it starts, which reading the start of the file does not reach
	bare := l.bif(l.twice, "Show - 01x03 - Twice.bif")
	raw, err := os.ReadFile(bare) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	at := binary.LittleEndian.Uint32(raw[64+2*8+4:])
	copy(raw[at:], []byte{0, 0, 0, 0})
	if err := os.WriteFile(bare, raw, 0o600); err != nil { //nolint:gosec // the test's own file
		t.Fatal(err)
	}
	if out, _, _ = run(t, "scan"); strings.Contains(out, bare) {
		t.Errorf("scan without --pictures read past the first picture:\n%s", out)
	}

	out, _, err = run(t, "scan", "--pictures")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "broken    "+bare+": broken: picture 2 cannot be shown: ") || !strings.Contains(out, "  wrong:     2 broken, 1 short, 1 long") {
		t.Errorf("scan --pictures does not find the spoilt picture:\n%s", out)
	}

	// --quiet keeps the counts and leaves out the lists
	out, _, err = run(t, "scan", "--quiet")
	if err != nil || strings.Contains(out, narrow) || !strings.Contains(out, "  wrong:     1 broken, 1 short, 1 long") {
		t.Errorf("scan --quiet gave (%v):\n%s", err, out)
	}

	if after := l.files(t); !slices.Equal(before, after) {
		t.Errorf("scan changed the files: before %q, after %q", before, after)
	}
}

// scan lists each video Emby has whose file is not there, and whether its folder is there or gone too.
func TestScanListsVideosNotFound(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	moved := l.Episode("tv/Moved (2001)/Moved - 01x01.mkv")
	if err := os.RemoveAll(filepath.Dir(l.Local(moved))); err != nil {
		t.Fatal(err)
	}
	set(t, l.Servers)

	out, _, err := run(t, "scan")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"not found " + l.Local(l.gone) + ": its folder is there, the file is not; Emby has it as episode ",
		"not found " + l.Local(moved) + ": its folder is gone too; Emby has it as episode ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scan does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "not found "+l.Local(l.fresh)) {
		t.Errorf("scan lists a video that is there as not found:\n%s", out)
	}
}

// rename names each BIF for what it holds, says it first with --dry-run, leaves one whose new name another already has, and records each renaming.
func TestRename(t *testing.T) {
	alone(t)
	l := newLibrary(t)
	record := set(t, l.Servers)

	out, _, err := run(t, "scan")
	if err != nil || !strings.Contains(out, "  misnamed:  4 ") {
		t.Errorf("scan does not count the 4 misnamed BIFs (%v):\n%s", err, out)
	}

	before := l.files(t)
	out, _, err = run(t, "rename", "--dry-run")
	if err != nil || !strings.Contains(out, "would rename Show - 01x05 - Wide-640-10.bif\n") || !strings.Contains(out, "would rename 3 BIFs") {
		t.Errorf("rename --dry-run gave (%v):\n%s", err, out)
	}
	if after := l.files(t); !slices.Equal(before, after) {
		t.Errorf("a dry run renamed: before %q, after %q", before, after)
	}

	out, _, err = run(t, "rename")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Show - 01x02 - Narrow-32-10.bif", "Show - 01x03 - Twice-32-10.bif", "Show - 01x05 - Wide-64-10.bif", "Show - 01x03 - Twice.bif"} {
		if _, err := os.Stat(filepath.Join(filepath.Dir(l.Local(l.narrow)), name)); err != nil {
			t.Errorf("%s is not there: %v", name, err)
		}
	}
	if !strings.Contains(out, "renamed 3 BIFs, failed 0") || !strings.Contains(out, "left 1 BIF whose new name another BIF beside the video already has") {
		t.Errorf("the totals are wrong:\n%s", out)
	}
	if lines := recorded(t, record); len(lines) != 3 || !strings.Contains(lines[0], "\trenamed\t") {
		t.Errorf("the record holds %q, want the three renamings", lines)
	}

	if out, _, err = run(t, "rename"); err != nil || !strings.Contains(out, "renamed 0 BIFs") {
		t.Errorf("a second rename gave (%v):\n%s", err, out)
	}
}

func TestVersion(t *testing.T) {
	alone(t)

	out, _, err := run(t, "version")
	if err != nil || !strings.HasPrefix(out, "ebb ") {
		t.Errorf("version said %q (%v)", out, err)
	}
}

// TestBuildFromTheVideo builds a BIF from a video Jellyfin has no thumbnails of, with ffmpeg, and leaves the videos Jellyfin has to copy. A test
// without ffmpeg is skipped.
func TestBuildFromTheVideo(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}

	alone(t)
	l := newLibrary(t)
	set(t, l.Servers)

	// a 25-second video, in place of the stand-in for one
	video := l.Local(l.built)
	if err := os.Remove(video); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25:duration=25", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-f", "matroska", video).CombinedOutput() //nolint:gosec // the test's own video, in its own folder
	if err != nil {
		t.Fatalf("making the video: %v: %s", err, out)
	}

	said, _, err := run(t, "build", "--name", "size", "--keyframes")
	if err != nil {
		t.Fatal(err)
	}

	info := servertest.Read(t, l.bif(l.built, "Show - 01x04 - Built-640-10.bif"))
	if info.Frames != 3 || info.Width != 640 || info.Height != 360 || info.Note != "ffmpeg 640 keyframes" {
		t.Errorf("the BIF built holds %+v, want 3 pictures 640x360 with ebb's note", info)
	}
	if _, err := os.Stat(l.bif(l.fresh, "Show - 01x01 - Fresh-640-10.bif")); err == nil {
		t.Error("a video Jellyfin has thumbnails of was built from")
	}
	if !strings.Contains(said, "made 1, upgraded 0, remade 0, failed 0") || !strings.Contains(said, "have Jellyfin thumbnails, for copy") {
		t.Errorf("the totals are wrong:\n%s", said)
	}

	// a video ffmpeg cannot read is said, and fails the run, and the others go on
	alone(t)
	set(t, l.Servers)
	if err := os.Remove(l.bif(l.built, "Show - 01x04 - Built-640-10.bif")); err != nil {
		t.Fatal(err)
	}
	l.Episode("tv/Show (2020)/Season 1/Show - 01x07 - Broken.mkv")
	set(t, l.Servers)
	said, errs, err := run(t, "build")
	if err == nil || !strings.Contains(errs, "Show - 01x07 - Broken.mkv: ffmpeg failed") || !strings.Contains(said, "made 1, upgraded 0, remade 0, failed 1") {
		t.Errorf("a video ffmpeg cannot read gave %v:\n%s\n%s", err, said, errs)
	}
}

// A tally names the most common first, and counts the rest together when there are too many to name.
func TestTallies(t *testing.T) {
	t.Parallel()

	if got := tallyOf(map[string]int{"640": 5, "320": 9, "544": 2, "292": 1}, 2, "widths", nil); got != "320: 9, 640: 5, 2 other widths: 3" {
		t.Errorf("tally %q", got)
	}
	if got := tallyOf(nil, 2, "widths", nil); got != "none" {
		t.Errorf("an empty tally reads %q", got)
	}
	if got := number(-1234567); got != "-1,234,567" {
		t.Errorf("a number reads %q", got)
	}
}

// TestTrickplayMakesJellyfinsThumbnails makes Jellyfin's thumbnails of a video it has none of, laid out as Jellyfin's settings say, and leaves the
// rest, each for its reason. A test without ffmpeg or libjpeg-turbo is skipped.
func TestTrickplayMakesJellyfinsThumbnails(t *testing.T) {
	for _, p := range []string{"ffmpeg", "djpeg", "cjpeg"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " is not installed")
		}
	}

	alone(t)
	s := servertest.New(t)
	s.JellyfinSettings(`<Interval>10000</Interval><WidthResolutions><int>320</int></WidthResolutions><TileWidth>2</TileWidth><TileHeight>2</TileHeight><Qscale>2</Qscale><JpegQuality>90</JpegQuality><ProcessThreads>1</ProcessThreads>`)

	// a 55-second video, six thumbnails on two sheets of four
	made := s.Episode("tv/Show/Show - 01x01 - Made.mkv")
	id := s.Picture(made, servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, AspectRatio: "16:9", FrameRate: 25, RunTime: 55 * time.Second})
	out, err := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25:duration=55", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-f", "matroska", s.Local(made)).CombinedOutput() //nolint:gosec // the test's own video, in its own folder
	if err != nil {
		t.Fatalf("making the video: %v: %s", err, out)
	}

	s.Picture(s.Episode("tv/Show/Show - 01x02 - HDR.mkv"), servertest.Picture{Codec: "hevc", PixelFormat: "yuv420p10le", Width: 3840, Height: 2160, ColorTransfer: "smpte2084", RunTime: time.Minute})
	s.Picture(s.Episode("tv/Show/Show - 01x03 - Short.mkv"), servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, RunTime: 5 * time.Second})
	gone := s.Episode("tv/Show/Show - 01x04 - Gone.mkv")
	s.Picture(gone, servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, RunTime: time.Minute})
	if err := os.Remove(s.Local(gone)); err != nil {
		t.Fatal(err)
	}
	s.Thumbnails(s.Episode("tv/Show/Show - 01x05 - Done.mkv"), 64, 36, 5)
	s.Picture(s.Episode("tv/Show/backdrops/theme.mp4"), servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, RunTime: time.Minute})
	record := set(t, s)

	folder := trickplay.Info{ItemID: id, Width: 320, Columns: 2, Rows: 2}.Folder(s.Trickplay)
	printed, said, err := run(t, "trickplay", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	all := printed + said
	for _, want := range []string{"Jellyfin has 5 videos with no thumbnails yet", "would make Show - 01x01 - Made.mkv: 6 thumbnails, 320x180", "would make 1", "1 are not found here", "1 are in a backdrops folder", "1 are shorter than one thumbnail apart", "left to Jellyfin: 1 are HDR"} {
		if !strings.Contains(all, want) {
			t.Errorf("the dry run did not say %q:\n%s", want, all)
		}
	}
	if _, err := os.Stat(filepath.Dir(folder)); err == nil {
		t.Error("the dry run made thumbnails")
	}

	printed, said, err = run(t, "trickplay")
	if err != nil {
		t.Fatalf("%v:\n%s%s", err, printed, said)
	}
	if all := printed + said; !strings.Contains(all, "Show - 01x01 - Made.mkv: 6 thumbnails on 2 sheets, 320x180") || !strings.Contains(all, "made 1, failed 0") {
		t.Errorf("the run said:\n%s", all)
	}
	for n := range 2 {
		raw, readErr := os.ReadFile(filepath.Join(folder, fmt.Sprintf("%d.jpg", n))) //nolint:gosec // the test's own file
		if readErr != nil {
			t.Fatal(readErr)
		}
		cfg, decodeErr := jpeg.DecodeConfig(bytes.NewReader(raw))
		if decodeErr != nil || cfg.Width != 640 || cfg.Height != 360 {
			t.Errorf("sheet %d is %dx%d (%v), want two by two thumbnails of 320x180", n, cfg.Width, cfg.Height, decodeErr)
		}
	}
	if lines := recorded(t, record); len(lines) != 1 || !strings.Contains(lines[0], folder) {
		t.Errorf("the record holds %q, want the folder made", lines)
	}

	// the sheets wait for Jellyfin to find them, and are not made again
	printed, said, err = run(t, "trickplay")
	if err != nil || !strings.Contains(printed+said, "1 have sheets Jellyfin has yet to find") || !strings.Contains(printed+said, "made 0, failed 0") {
		t.Errorf("a second run gave %v:\n%s%s", err, printed, said)
	}

	// a video Jellyfin's log says it failed on goes first, or alone with --failed-only
	failed := s.Episode("tv/Show/Show - 01x06 - Failed.mkv")
	failedID := s.Picture(failed, servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, RunTime: time.Minute})
	logs := filepath.Join(filepath.Dir(filepath.Dir(s.JellyfinDB)), "log")
	if err := os.MkdirAll(logs, 0o750); err != nil {
		t.Fatal(err)
	}
	log := "[2026-12-19 17:43:20.123 -07:00] [INF] [17] Jellyfin.Server.Implementations.Trickplay.TrickplayManager: Creating trickplay files at 320 width, for \"" + failed + "\" [ID: " + strings.ToLower(failedID) + "]\n" +
		"[2026-12-19 17:43:41.826 -07:00] [ERR] [17] Jellyfin.Server.Implementations.Trickplay.TrickplayManager: Error creating trickplay images.\n"
	if err := os.WriteFile(filepath.Join(logs, "log_20261219.log"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(folder)); err != nil {
		t.Fatal(err)
	}
	// one at a time, so the lines come in the order the videos are taken
	printed, said, err = run(t, "trickplay", "--dry-run", "--build-workers", "1")
	if all := printed + said; err != nil || !strings.Contains(all, "Jellyfin's log says it failed on 1 of them") || strings.Index(all, "01x06 - Failed.mkv") > strings.Index(all, "01x01 - Made.mkv") {
		t.Errorf("the video Jellyfin failed on did not go first (%v):\n%s", err, all)
	}
	printed, said, err = run(t, "trickplay", "--dry-run", "--failed-only")
	if all := printed + said; err != nil || !strings.Contains(all, "would make Show - 01x06 - Failed.mkv") || strings.Contains(all, "01x01 - Made.mkv") {
		t.Errorf("--failed-only made other than the video Jellyfin failed on (%v):\n%s", err, all)
	}

	// a video whose thumbnails are narrower than Jellyfin is now set to make gets wider ones beside them, and one as wide as the video is left
	if err := os.Remove(s.Local(failed)); err != nil {
		t.Fatal(err)
	}
	narrow := s.Episode("tv/Show/Show - 01x07 - Narrow.mkv")
	s.Thumbnails(narrow, 160, 90, 5)
	narrowID := s.Picture(narrow, servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 1280, Height: 720, AspectRatio: "16:9", FrameRate: 25, RunTime: 55 * time.Second})
	video, err := os.ReadFile(s.Local(made))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Local(narrow), video, 0o600); err != nil { //nolint:gosec // the test's own video, in its own folder
		t.Fatal(err)
	}
	small := s.Episode("tv/Show/Show - 01x08 - Small.mkv")
	s.Thumbnails(small, 240, 180, 5)
	s.Picture(small, servertest.Picture{Codec: "h264", PixelFormat: "yuv420p", Width: 240, Height: 180, RunTime: time.Minute})

	printed, said, err = run(t, "trickplay")
	for _, want := range []string{"and 3 with thumbnails narrower than 320", "Show - 01x07 - Narrow.mkv: 6 thumbnails on 2 sheets, 320x180", "made 2, failed 0, 1 wider than Jellyfin's", "1 have thumbnails as wide as the video"} {
		if err != nil || !strings.Contains(printed+said, want) {
			t.Errorf("the run did not say %q (%v):\n%s%s", want, err, printed, said)
		}
	}
	if _, err := os.Stat(trickplay.Info{ItemID: narrowID, Width: 320, Columns: 2, Rows: 2}.Folder(s.Trickplay)); err != nil {
		t.Errorf("the wider thumbnails were not made: %v", err)
	}
	if lines := recorded(t, record); !slices.ContainsFunc(lines, func(line string) bool { return strings.HasSuffix(line, "\t"+narrowerOf+narrow) }) {
		t.Errorf("the record does not say the wider thumbnails were made in place of narrower ones: %q", lines)
	}

	// Jellyfin set to take key frames alone picks other frames, so nothing is made
	s.JellyfinSettings(`<EnableKeyFrameOnlyExtraction>true</EnableKeyFrameOnlyExtraction>`)
	if _, _, err := run(t, "trickplay"); err == nil || !strings.Contains(err.Error(), "key frames alone") {
		t.Errorf("Jellyfin set to key frames gave %v, want it said", err)
	}
}
