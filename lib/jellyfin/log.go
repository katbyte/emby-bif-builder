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
	"strconv"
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

// Start is Jellyfin beginning to make a video's thumbnails: the video as it names it, and when.
type Start struct {
	Path string
	At   time.Time
}

// Begun is the videos Jellyfin's log in dir says it began making thumbnails of, by item ID as its database spells it, with the last time each, read
// from its last two files: today's and yesterday's.
func Begun(dir string) (map[string]Start, error) {
	files, err := filepath.Glob(filepath.Join(dir, "log_*.log"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		if _, err := os.Stat(dir); err != nil {
			return nil, err
		}
	}
	slices.Sort(files)

	begun := map[string]Start{}
	for _, path := range files[max(0, len(files)-2):] {
		if err := eachLine(path, func(line []byte) {
			if !bytes.Contains(line, logManager) {
				return
			}
			id, name := logMaking.FindSubmatch(line), logMakingPath.FindSubmatch(line)
			if id != nil && name != nil {
				begun[strings.ToUpper(string(id[1]))] = Start{Path: string(name[1]), At: lineTime(line)}
			}
		}); err != nil {
			return nil, err
		}
	}

	return begun, nil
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

// The lines of Jellyfin's log that say how its own task making thumbnails went, and when it next runs.
var (
	logMakingPath = regexp.MustCompile(`TrickplayManager: Creating trickplay files at \d+ width, for "(.*)" \[ID: `)
	logTaskEnded  = regexp.MustCompile(`"Generate Trickplay Images" (Completed|Cancelled|Aborted|Failed) after (\d+) minute\(s\) and (\d+) seconds`)
	logTaskNext   = regexp.MustCompile(`trigger for "Generate Trickplay Images" set to fire at (\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3} [-+]\d\d:\d\d)`)
)

// quietAfter is how long Jellyfin may be on one video before it is taken to have stopped: a long film takes it a few minutes.
const quietAfter = time.Hour

// Activity is what Jellyfin's log says of its own making of thumbnails, as of now.
type Activity struct {
	// Video is the file Jellyfin is making thumbnails of now, and Since when it began; empty when it is making none.
	Video string
	Since time.Time
	// Hour and Day are how many videos' thumbnails it finished in the last hour and the last day, and HourFailed and DayFailed how many it failed on.
	Hour, Day, HourFailed, DayFailed int
	// Started is when its task began, while it runs, and Made and Failed how many it has made and failed on since. The log says only when a
	// schedule starts it, not a click in Jellyfin's dashboard.
	Started      time.Time
	Made, Failed int
	// Ended is when its task last ended, How how it ended (Completed, Cancelled, Aborted or Failed) and Took how long it ran.
	Ended time.Time
	How   string
	Took  time.Duration
	// Next is when its task is next due, when that is still to come.
	Next time.Time
}

// Making is whether Jellyfin is making thumbnails now.
func (a Activity) Making() bool { return a.Video != "" }

// Running is whether its task is running, as far as the log says.
func (a Activity) Running() bool { return !a.Started.IsZero() }

// Known is whether the log said anything of its making of thumbnails.
func (a Activity) Known() bool {
	return a.Making() || a.Running() || a.Day+a.DayFailed > 0 || a.How != "" || !a.Next.IsZero()
}

// Lately is what Jellyfin's log in dir says of its making of thumbnails as of now, read from its last two files: today's and yesterday's.
func Lately(dir string, now time.Time) (Activity, error) {
	files, err := filepath.Glob(filepath.Join(dir, "log_*.log"))
	if err != nil {
		return Activity{}, err
	}
	if len(files) == 0 {
		if _, err := os.Stat(dir); err != nil {
			return Activity{}, err
		}
	}
	slices.Sort(files)

	var a Activity
	for _, path := range files[max(0, len(files)-2):] {
		if err := eachLine(path, func(line []byte) { noteLine(&a, line, now) }); err != nil {
			return Activity{}, err
		}
	}
	if a.Video != "" && now.Sub(a.Since) > quietAfter {
		a.Video, a.Since = "", time.Time{}
	}
	if !a.Next.After(now) {
		a.Next = time.Time{}
	}

	return a, nil
}

// noteLine notes in a what one line of the log says.
func noteLine(a *Activity, line []byte, now time.Time) {
	switch {
	case bytes.Contains(line, logManager):
		switch {
		case bytes.Contains(line, logFinished):
			a.Video, a.Since = "", time.Time{}
			a.Hour, a.Day = within(line, now, a.Hour, a.Day)
			if a.Running() {
				a.Made++
			}
		case bytes.Contains(line, logFailed):
			a.Video, a.Since = "", time.Time{}
			a.HourFailed, a.DayFailed = within(line, now, a.HourFailed, a.DayFailed)
			if a.Running() {
				a.Failed++
			}
		default:
			if m := logMakingPath.FindSubmatch(line); m != nil {
				a.Video, a.Since = string(m[1]), lineTime(line)
			}
		}
	case bytes.Contains(line, []byte(`"Generate Trickplay Images"`)):
		if m := logTaskEnded.FindSubmatch(line); m != nil {
			// Jellyfin says a task it cancelled was aborted too, a moment later: the first says how it ended
			at := lineTime(line)
			if at.Sub(a.Ended) > time.Minute {
				minutes, _ := strconv.Atoi(string(m[2]))
				seconds, _ := strconv.Atoi(string(m[3]))
				a.Ended, a.How, a.Took = at, string(m[1]), time.Duration(minutes)*time.Minute+time.Duration(seconds)*time.Second
			}
			a.Video, a.Since, a.Started = "", time.Time{}, time.Time{}
		}
		if m := logTaskNext.FindSubmatch(line); m != nil {
			if next, err := time.Parse("2006-01-02 15:04:05.000 -07:00", string(m[1])); err == nil {
				noteTrigger(a, lineTime(line), next)
			}
		}
	}
}

// noteTrigger notes Jellyfin setting when its task next runs. It does so as the task starts, at the moment it was due, and as Jellyfin starts,
// which ends a run under way.
func noteTrigger(a *Activity, at, next time.Time) {
	due := !a.Next.IsZero() && at.Sub(a.Next) >= -time.Minute && at.Sub(a.Next) <= time.Minute
	switch {
	case due && !a.Running():
		a.Started, a.Made, a.Failed = a.Next, 0, 0
	case !due:
		a.Started = time.Time{}
	}
	a.Next = next
}

// within adds a line to the counts of the last hour and the last day it falls in.
func within(line []byte, now time.Time, hour, day int) (inHour, inDay int) {
	at := lineTime(line)
	if now.Sub(at) <= time.Hour {
		hour++
	}
	if now.Sub(at) <= 24*time.Hour {
		day++
	}

	return hour, day
}
