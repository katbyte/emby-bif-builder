package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/jellyfin"
	"github.com/katbyte/emby-bif-builder/lib/trickplay"
	"github.com/katbyte/emby-bif-builder/lib/verify"
	"github.com/katbyte/go-kt/parallel"
)

// badSet is a set of Jellyfin's thumbnails found wrong: whose it is, which it is, and what is wrong with it.
type badSet struct {
	video   jellyfin.Video
	info    trickplay.Info
	problem verify.Problem
}

// checkSets looks at every set of thumbnails Jellyfin has made, for sheets that are not there and for thumbnails that fall well short of their video
// or run well past it, as long as Jellyfin read the video to be. It returns how many sets it looked at, and the bad ones by folder.
func (s *sources) checkSets(ctx context.Context, f *FlagData, out io.Writer) (looked int, found map[string]badSet, err error) {
	all, err := s.jellyfin.Thumbnails(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("reading Jellyfin's thumbnails: %w", err)
	}

	type set struct {
		video jellyfin.Video
		info  trickplay.Info
	}
	sets := make([]set, 0, len(all))
	ids := make([]string, 0, len(all))
	for _, v := range all {
		ids = append(ids, v.ID)
		for _, i := range v.Thumbnails {
			sets = append(sets, set{v, i})
		}
	}
	lengths, err := s.jellyfin.Lengths(ctx, ids)
	if err != nil {
		return 0, nil, err
	}

	say(out, paint(quiet, "checking Jellyfin's "), paint(mark, number(len(sets))), paint(quiet, " sets of thumbnails for missing sheets, and against how long each video is"))
	started := time.Now()
	found = map[string]badSet{}

	var (
		mu     sync.Mutex
		done   atomic.Int64
		ended  = make(chan struct{})
		ticker sync.WaitGroup
	)
	ticker.Go(func() {
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()

		for {
			select {
			case <-ended:
				return
			case <-tick.C:
				say(out, checked(int(done.Load()), len(sets)))
			}
		}
	})

	err = parallel.Each(ctx, len(sets), max(f.ReadWorkers, 1), func(ctx context.Context, n int) error {
		st := sets[n]
		missing, unread := trickplay.Missing(s.trickplay, st.info)
		p, wrong := verify.Problem{Kind: verify.Broken}, true
		if unread != nil {
			p.Why = "its folder cannot be read: " + unread.Error()
		} else {
			p, wrong = verify.Set(st.info, missing, lengths[st.video.ID])
		}

		if wrong {
			mu.Lock()
			found[st.info.Folder(s.trickplay)] = badSet{st.video, st.info, p}
			mu.Unlock()
		}
		liveOf(ctx).count(int(done.Add(1)), len(sets), 0)

		return ctx.Err()
	})
	close(ended)
	ticker.Wait()
	if err != nil {
		return 0, nil, err
	}

	colour := good
	if len(found) > 0 {
		colour = bad
	}
	say(out, paint(quiet, "checked "), paint(mark, number(len(sets))), paint(quiet, " sets of Jellyfin's thumbnails: "), paint(colour, number(len(found))), paint(quiet, " incomplete, in "+verify.Length(time.Since(started))))

	return len(sets), found, nil
}

// inOrder is the bad sets in the order the page lists them: those missing sheets first, then those short, then long, each in the order of their
// videos' paths, the widest set first.
func inOrder(found map[string]badSet) []badSet {
	sets := make([]badSet, 0, len(found))
	for _, b := range found {
		sets = append(sets, b)
	}
	slices.SortFunc(sets, func(a, b badSet) int {
		return cmp.Or(cmp.Compare(a.problem.Kind, b.problem.Kind), cmp.Compare(a.video.Path, b.video.Path), cmp.Compare(b.info.Width, a.info.Width))
	})

	return sets
}
