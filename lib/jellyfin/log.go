package jellyfin

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The lines of Jellyfin's log that say how making a video's thumbnails went. Jellyfin makes one video's at a time, so the line saying it failed or
// finished is of the video it last said it was making.
var (
	logMaking   = regexp.MustCompile(`TrickplayManager: Creating trickplay files at \d+ width, for ".*" \[ID: ([0-9A-Fa-f-]{36})\]`)
	logFinished = []byte("TrickplayManager: Finished creation of trickplay files for ")
	logFailed   = []byte("TrickplayManager: Error creating trickplay images.")
	logManager  = []byte("TrickplayManager: ")
)

// logTime is how Jellyfin's log writes when, at the start of each line.
const logTime = "[2006-01-02 15:04:05.000 -07:00]"

// LogFolder is where Jellyfin keeps its log, beside the data folder its database is in.
func LogFolder(db string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(db)), "log")
}

// Failed is the videos Jellyfin's log says it last failed to make thumbnails of, by item ID as its database spells it, with when it failed. Its log
// is each log_*.log in dir, read oldest first, so one it has since made is not among them. Jellyfin keeps only the last few days of its log.
func Failed(dir string) (map[string]time.Time, error) {
	files, err := filepath.Glob(filepath.Join(dir, "log_*.log"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		if _, err := os.Stat(dir); err != nil {
			return nil, err
		}
	}
	// named for the day, and a number for each further file that day
	slices.Sort(files)

	failed := map[string]time.Time{}
	making := ""
	for _, path := range files {
		if err := eachLine(path, func(line []byte) {
			if !bytes.Contains(line, logManager) {
				return
			}

			switch {
			case bytes.Contains(line, logFailed):
				if making != "" {
					failed[making] = lineTime(line)
				}
				making = ""
			case bytes.Contains(line, logFinished):
				delete(failed, making)
				making = ""
			default:
				if m := logMaking.FindSubmatch(line); m != nil {
					making = strings.ToUpper(string(m[1]))
				}
			}
		}); err != nil {
			return nil, err
		}
	}

	return failed, nil
}

// eachLine hands each line of a file to each, its start alone when it is long: the lines that matter are short, and some others hold a whole
// command or document.
func eachLine(path string, each func([]byte)) error {
	f, err := os.Open(path) //nolint:gosec // Jellyfin's own log, where the settings say it is
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, long, err := r.ReadLine()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}

		each(line)
		for long {
			if _, long, err = r.ReadLine(); err != nil {
				break
			}
		}
	}
}

// lineTime is when a line of Jellyfin's log was written, or the zero time when it does not say.
func lineTime(line []byte) time.Time {
	if len(line) < len(logTime) {
		return time.Time{}
	}
	t, _ := time.Parse(logTime, string(line[:len(logTime)]))

	return t
}
