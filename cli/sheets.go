package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/inventory"
	"github.com/katbyte/emby-bif-builder/lib/plan"
	"github.com/katbyte/emby-bif-builder/lib/trickplay"
	"github.com/katbyte/emby-bif-builder/lib/verify"
	"github.com/katbyte/go-kt/parallel"
)

// sheetsTime is when Jellyfin last wrote a set of thumbnails' sheets, or why that cannot be told.
type sheetsTime struct {
	at  time.Time
	err error
}

// slowAnswer is how long the share can take to answer about one folder before the line saying how far the check has got names it.
const slowAnswer = 10 * time.Second

// checkSheets looks at when Jellyfin last wrote the thumbnails of each video whose BIF ebb cut from them, a few at once, so copy can tell which it has
// made again, and keeps what it found for the run. It says as it starts and ends, and every few seconds how far it has got and what the share is slow
// to answer about. Over a share each look can take a while, and one now and then minutes.
func (s *sources) checkSheets(ctx context.Context, f *FlagData, inv *inventory.Inventory, out io.Writer) error {
	// plan.Copy is first asked with a look that only notes the sets it asks about, so exactly those are looked at
	type set struct {
		video *inventory.Video
		info  trickplay.Info
	}
	var sets []set
	for _, v := range inv.Videos {
		if f.inScope(v) && v.Jellyfin != nil {
			plan.Copy(v, plan.CopyOptions{Upgrade: true, Changed: func(i trickplay.Info) (time.Time, error) {
				sets = append(sets, set{v, i})

				return time.Time{}, nil
			}})
		}
	}
	if len(sets) == 0 {
		return nil
	}

	say(out, paint(quiet, "checking whether Jellyfin has made again the thumbnails of "), paint(mark, number(len(sets))), paint(quiet, either(len(sets), " video", " videos")+" ebb cut BIFs from"))
	liveOf(ctx).start("checking when Jellyfin made each set of thumbnails")
	started := time.Now()

	var (
		found   = make([]sheetsTime, len(sets))
		done    atomic.Int64
		mu      sync.Mutex
		waiting = map[int]time.Time{}
		ended   = make(chan struct{})
		ticker  sync.WaitGroup
	)
	ticker.Go(func() {
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()

		for {
			select {
			case <-ended:
				return
			case <-tick.C:
			}

			mu.Lock()
			slowest, since := -1, time.Time{}
			for i, at := range waiting {
				if slowest < 0 || at.Before(since) {
					slowest, since = i, at
				}
			}
			mu.Unlock()

			line := checked(int(done.Load()), len(sets))
			if slowest >= 0 && time.Since(since) >= slowAnswer {
				line += slow(time.Since(since), sets[slowest].video.Local, sets[slowest].info.Folder(s.trickplay))
			}
			say(out, line)
		}
	})

	err := parallel.Each(ctx, len(sets), max(f.ReadWorkers, 1), func(ctx context.Context, i int) error {
		mu.Lock()
		waiting[i] = time.Now()
		mu.Unlock()

		at, err := trickplay.Changed(s.trickplay, sets[i].info)
		found[i] = sheetsTime{at, err}

		mu.Lock()
		delete(waiting, i)
		mu.Unlock()
		liveOf(ctx).count(int(done.Add(1)), len(sets), 0)

		return ctx.Err()
	})
	close(ended)
	ticker.Wait()
	if err != nil {
		return err
	}

	s.looked = make(map[string]sheetsTime, len(sets))
	for i, st := range sets {
		s.looked[st.info.Folder(s.trickplay)] = found[i]
	}
	say(out, paint(quiet, "checked "), paint(mark, number(len(sets))), paint(quiet, either(len(sets), " thumbnail folder", " thumbnail folders")+", in "+verify.Length(time.Since(started))))

	return nil
}

// checked is the line saying how far the check of Jellyfin's thumbnail folders has got: "checked 5,000 of 20,163 thumbnail folders, 24%".
func checked(done, of int) string {
	far := progress(done, of)

	return paint(quiet, "checked ") + paint(far, number(done)) + paint(quiet, " of ") + paint(mark, number(of)) + paint(quiet, " thumbnail folders, ") + paint(far, fmt.Sprintf("%d%%", done*100/max(of, 1)))
}

// slow is what the line saying how far the check has got adds when the share is slow to answer about one folder: how long, which video's and where.
func slow(waited time.Duration, video, folder string) string {
	return paint(quiet, "; ") + paint(todo, "the share has not answered for "+verify.Length(waited)) + paint(quiet, " about the thumbnails of ") + paint("bold", filepath.Base(video)) + paint(quiet, " in "+folder)
}
