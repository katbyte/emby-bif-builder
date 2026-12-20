package emby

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

// The lines of Emby's log that say it began a video's thumbnails and how that ended, an exit code other than 0 being a failure: it makes one at a
// time. And the line saying when its task making them is next due.
var (
	logMaking = regexp.MustCompile(`ProcessRun 'quick-extract-imageseries' Execute: .* -i file:"([^"]*)"`)
	logExited = regexp.MustCompile(`ProcessRun 'quick-extract-imageseries' Process exited with code (-?\d+)`)
	logNext   = regexp.MustCompile(`(Daily|Weekly) trigger for Video preview thumbnail extraction set to fire at (\d+/\d+/\d{4} \d\d:\d\d:\d\d)`)
)

// The times Emby's log writes: each line's, by its own clock with no zone, and the time a task is next due.
const (
	logTime = "2006-01-02 15:04:05.000"
	dueTime = "1/2/2006 15:04:05"
)

// quietAfter is how long Emby may be on one video before it is taken to have stopped.
const quietAfter = time.Hour

// LogFolder is where Emby keeps its log, beside the data folder its database is in.
func LogFolder(db string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(db)), "logs")
}

// Activity is what Emby's log says of its own making of thumbnails, as of now.
type Activity struct {
	// Video is the file Emby is making thumbnails of now, and Since when it began; empty when it is making none.
	Video string
	Since time.Time
	// Hour and Day are how many videos' thumbnails it made in the last hour and the last day, and HourFailed and DayFailed how many it failed on.
	Hour, Day, HourFailed, DayFailed int
	// Next is when its task is next due.
	Next time.Time
}

// Making is whether Emby is making thumbnails now.
func (a Activity) Making() bool { return a.Video != "" }

// Known is whether Emby is making thumbnails, or made or failed on any in the last day.
func (a Activity) Known() bool { return a.Making() || a.Day+a.DayFailed > 0 }

// Log reads what Emby's log says of its making of thumbnails. It keeps what it has read, so each file is read once and the one Emby is writing from
// where the last read stopped: Emby writes tens of megabytes of log a day. It is not safe for use by more than one goroutine at a time.
type Log struct {
	dir   string
	files map[string]*logFile
}

// NewLog is a reader of the log in dir.
func NewLog(dir string) *Log {
	return &Log{dir: dir, files: map[string]*logFile{}}
}

// logFile is what one file of the log said, as far as it has been read, its times by Emby's clock.
type logFile struct {
	info os.FileInfo
	read int64
	// ends is when each video's thumbnails ended and whether they failed, video and since the one begun and not yet ended
	ends  []end
	video string
	since time.Time
	// next is when the task was last said to be due, every how often, and last the time of the last line read
	next  time.Time
	every time.Duration
	last  time.Time
}

// end is a video's thumbnails ending: when, and whether they failed.
type end struct {
	at     time.Time
	failed bool
}

// Lately is what Emby's log says of its making of thumbnails as of now, from the files written to in the last day.
func (l *Log) Lately(now time.Time) (Activity, error) {
	names, err := filepath.Glob(filepath.Join(l.dir, "embyserver*.txt"))
	if err != nil {
		return Activity{}, err
	}
	if len(names) == 0 {
		if _, err := os.Stat(l.dir); err != nil {
			return Activity{}, err
		}
	}
	// those Emby has put aside are named for when, and the one it is writing comes last
	slices.SortFunc(names, func(a, b string) int {
		return cmpBool(filepath.Base(a) == "embyserver.txt", filepath.Base(b) == "embyserver.txt", strings.Compare(a, b))
	})

	var read []*logFile
	for _, name := range names {
		info, err := os.Stat(name)
		if err != nil || now.Sub(info.ModTime()) > 25*time.Hour {
			delete(l.files, name)

			continue
		}

		f := l.files[name]
		if f == nil || !os.SameFile(f.info, info) || info.Size() < f.read {
			f = &logFile{}
			l.files[name] = f
		}
		f.info = info
		if err := f.readOn(name, now); err != nil {
			return Activity{}, err
		}
		read = append(read, f)
	}
	for name := range l.files {
		if !slices.Contains(names, name) {
			delete(l.files, name)
		}
	}

	return activity(read, now), nil
}

// activity is what the files say, oldest first, their times put right: Emby's clock can be off the true time by hours when its idea of the zone is
// out of date, so how far is taken from when the newest file was last written and the last time it says.
func activity(files []*logFile, now time.Time) Activity {
	var a Activity
	if len(files) == 0 {
		return a
	}
	newest := files[len(files)-1]
	off := time.Duration(0)
	for _, f := range slices.Backward(files) {
		if !f.last.IsZero() {
			off = f.info.ModTime().Sub(f.last).Round(15 * time.Minute)

			break
		}
	}

	for _, f := range files {
		for _, e := range f.ends {
			at := e.at.Add(off)
			hour, day := now.Sub(at) <= time.Hour, now.Sub(at) <= 24*time.Hour
			switch {
			case e.failed && day:
				a.DayFailed++
				if hour {
					a.HourFailed++
				}
			case day:
				a.Day++
				if hour {
					a.Hour++
				}
			}
		}
		if !f.next.IsZero() {
			a.Next = f.next.Add(off)
			for f.every > 0 && !a.Next.After(now) {
				a.Next = a.Next.Add(f.every)
			}
		}
	}

	// a video begun in a file Emby has since put aside was cut short as it stopped
	if since := newest.since.Add(off); newest.video != "" && now.Sub(since) <= quietAfter {
		a.Video, a.Since = newest.video, since
	}
	if !a.Next.After(now) {
		a.Next = time.Time{}
	}

	return a
}

// readOn reads the file on from where it was last read, to the end of its last whole line, and forgets ends more than a day old.
func (f *logFile) readOn(name string, now time.Time) error {
	if f.info.Size() == f.read {
		return nil
	}
	file, err := os.Open(name) //nolint:gosec // Emby's own log, beside its database
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Seek(f.read, io.SeekStart); err != nil {
		return err
	}

	r := bufio.NewReaderSize(file, 64*1024)
	for {
		line, err := r.ReadSlice('\n')
		n := int64(len(line))
		// a long line is a command or a document, whose start is enough: the rest is passed over
		if errors.Is(err, bufio.ErrBufferFull) {
			line = bytes.Clone(line)
		}
		for errors.Is(err, bufio.ErrBufferFull) {
			var more []byte
			more, err = r.ReadSlice('\n')
			n += int64(len(more))
		}
		// a line still being written is read once it is whole
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}

		f.read += n
		f.note(line)
	}

	// the times here are Emby's, which may be hours off the true time: a day and a few hours back is kept, so none is lost
	f.ends = slices.DeleteFunc(f.ends, func(e end) bool { return now.Sub(e.at) > 36*time.Hour })

	return nil
}

// note notes what a line says.
func (f *logFile) note(line []byte) {
	if len(line) < len(logTime) {
		return
	}
	at, err := time.Parse(logTime, string(line[:len(logTime)]))
	if err != nil {
		return
	}
	f.last = at

	switch {
	case bytes.Contains(line, []byte("ProcessRun 'quick-extract-imageseries'")):
		if m := logExited.FindSubmatch(line); m != nil {
			f.ends = append(f.ends, end{at: at, failed: string(m[1]) != "0"})
			f.video, f.since = "", time.Time{}
		} else if m := logMaking.FindSubmatch(line); m != nil {
			f.video, f.since = string(m[1]), at
		}
	case bytes.Contains(line, []byte("Video preview thumbnail extraction")):
		if m := logNext.FindSubmatch(line); m != nil {
			if due, err := time.Parse(dueTime, string(m[2])); err == nil {
				f.next, f.every = due, 24*time.Hour
				if string(m[1]) == "Weekly" {
					f.every = 7 * 24 * time.Hour
				}
			}
		}
	}
}

// cmpBool orders false before true, and two the same by then.
func cmpBool(a, b bool, then int) int {
	switch {
	case a == b:
		return then
	case a:
		return 1
	default:
		return -1
	}
}
