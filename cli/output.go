package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/gookit/color"
	"github.com/katbyte/go-kt/cout"
)

// keptLines is how many of a task's latest lines serve keeps for the page.
const keptLines = 500

// output is what one of serve's tasks has printed lately, its colour tags kept, for the page's window on the task.
type output struct {
	mu sync.Mutex
	// lines is the last lines, of written in all, and partial a line still being printed
	lines   []string
	written int
	partial string
}

// add adds text, which may hold several lines or end partway through one. A nil output keeps nothing.
func (o *output) add(text string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()

	parts := strings.Split(o.partial+text, "\n")
	o.partial = parts[len(parts)-1]
	for _, line := range parts[:len(parts)-1] {
		o.lines = append(o.lines, line)
		o.written++
	}
	if len(o.lines) > keptLines {
		o.lines = append([]string(nil), o.lines[len(o.lines)-keptLines:]...)
	}
}

// since is the lines written after the first n, as many of them as are kept, and how many have been written in all.
func (o *output) since(n int) (lines []string, written int) {
	o.mu.Lock()
	defer o.mu.Unlock()

	first := o.written - len(o.lines)
	if n < first || n > o.written {
		n = first
	}

	return append([]string(nil), o.lines[n-first:]...), o.written
}

// taskWriter is where one of serve's tasks writes its lines: on to out as ever, and to the page's copy.
type taskWriter struct {
	out io.Writer
	log *output
}

func (w taskWriter) Write(p []byte) (int, error) {
	w.log.add(color.ClearCode(string(p)))

	return w.out.Write(p)
}

// printer prints a run's lines as cout does, and adds them to the page's copy of the task's output when serve is watching the run.
type printer struct {
	log *output
}

// printerOf is the printer for a run.
func printerOf(ctx context.Context) printer {
	if l := liveOf(ctx); l != nil {
		return printer{log: l.log}
	}

	return printer{}
}

// Printf prints normal output.
func (p printer) Printf(format string, args ...any) {
	cout.Printf(format, args...)
	p.keep(cout.VerbosityNormal, format, args)
}

// Verbosef prints detail only asked for with -v.
func (p printer) Verbosef(format string, args ...any) {
	cout.Verbosef(format, args...)
	p.keep(cout.VerbosityVerbose, format, args)
}

// Quietf prints in quiet mode and above.
func (p printer) Quietf(format string, args ...any) {
	cout.Quietf(format, args...)
	p.keep(cout.VerbosityQuiet, format, args)
}

// Errorf prints an error, in every mode but silent.
func (p printer) Errorf(format string, args ...any) {
	cout.Errorf(format, args...)
	p.keep(cout.VerbosityJSON, format, args)
}

// keep adds a line to the task's copy when the level prints it.
func (p printer) keep(least cout.Verbosity, format string, args []any) {
	if p.log != nil && cout.Level >= least {
		p.log.add(fmt.Sprintf(format, args...))
	}
}
