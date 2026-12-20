// Package jellyfin reads what Jellyfin knows of its videos and their thumbnails, from Jellyfin's own database, without ever writing to it.
package jellyfin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katbyte/emby-bif-builder/lib/readonly"
	"github.com/katbyte/emby-bif-builder/lib/trickplay"
)

// Video is one of Jellyfin's videos and the sets of thumbnails it has made of it, widest first.
type Video struct {
	// ID is Jellyfin's item ID, upper case with dashes, as its database spells it.
	ID string
	// Path is the video's file as Jellyfin sees it, and Type what Jellyfin takes it for: Episode, Movie, Trailer, Video.
	Path string
	Type string
	// Thumbnails is every set Jellyfin has made, the widest first. It is empty for a video Jellyfin has not got to.
	Thumbnails []trickplay.Info
}

// Widest is the video's widest set of thumbnails, and whether it has any.
func (v Video) Widest() (trickplay.Info, bool) {
	if len(v.Thumbnails) == 0 {
		return trickplay.Info{}, false
	}

	return v.Thumbnails[0], true
}

// DB is Jellyfin's database, open read-only.
type DB struct {
	db *readonly.DB
}

// Open opens Jellyfin's database, jellyfin.db in its data folder, without being able to write to it.
func Open(ctx context.Context, path string) (*DB, error) {
	db, err := readonly.Open(ctx, path)
	if err != nil {
		return nil, err
	}

	return &DB{db: db}, nil
}

// Close lets the database go.
func (d *DB) Close() error {
	return d.db.Close()
}

// selectThumbnails asks for each set of thumbnails and the video it is of. Jellyfin keys a set on the video and its width, so a video can have more
// than one.
const selectThumbnails = `SELECT t.ItemId, b.Path, b.Type, t.Width, t.Height, t.TileWidth, t.TileHeight, t.ThumbnailCount, t.Interval
FROM TrickplayInfos t JOIN BaseItems b ON b.Id = t.ItemId`

// selectEveryThumbnail is selectThumbnails for every video at once. Each item's ID and type, and each item's path, are read whole from an index
// of their own and joined on the item's row, where looking each video up among the items reads a page of the database for each: seconds over a
// share, not a minute or two. It is one question, so the rows it joins are read together.
const selectEveryThumbnail = `WITH items AS MATERIALIZED (SELECT rowid AS r, Id, Type FROM BaseItems),
paths AS MATERIALIZED (SELECT rowid AS r, Path FROM BaseItems WHERE Path IS NOT NULL)
SELECT t.ItemId, p.Path, i.Type, t.Width, t.Height, t.TileWidth, t.TileHeight, t.ThumbnailCount, t.Interval
FROM TrickplayInfos t JOIN items i ON i.Id = t.ItemId JOIN paths p ON p.r = i.r`

// Thumbnails is every video Jellyfin has made thumbnails of, keyed on the video's path.
func (d *DB) Thumbnails(ctx context.Context) (map[string]Video, error) {
	var got sets
	if err := d.db.Rows(ctx, got.start, got.each, selectEveryThumbnail); err != nil {
		return nil, err
	}

	videos := got.done()
	byPath := make(map[string]Video, len(videos))
	for _, v := range videos {
		byPath[v.Path] = v
	}

	return byPath, nil
}

// ByID is the video with this item ID and its thumbnails, if Jellyfin has it.
func (d *DB) ByID(ctx context.Context, id string) (Video, bool, error) {
	return d.one(ctx, "b.Id = ?", strings.ToUpper(id))
}

// ByPath is the video at this path, as Jellyfin sees it, and its thumbnails, if Jellyfin has it.
func (d *DB) ByPath(ctx context.Context, path string) (Video, bool, error) {
	return d.one(ctx, "b.Path = ?", path)
}

// one is the video the condition picks, with its thumbnails or without: a video Jellyfin has not made any of yet is still one it has.
func (d *DB) one(ctx context.Context, where, arg string) (Video, bool, error) {
	v := Video{}
	err := d.db.Retry(ctx, func() error {
		return d.db.QueryRowContext(ctx, "SELECT b.Id, b.Path, b.Type FROM BaseItems b WHERE "+where, arg).Scan(&v.ID, &v.Path, &v.Type)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Video{}, false, nil
	}
	if err != nil {
		return Video{}, false, err
	}
	v.Type = shortType(v.Type)

	var got sets
	if err := d.db.Rows(ctx, got.start, got.each, selectThumbnails+" WHERE t.ItemId = ?", v.ID); err != nil {
		return Video{}, false, err
	}
	if found := got.done(); len(found) == 1 {
		v.Thumbnails = found[0].Thumbnails
	}

	return v, true, nil
}

// sets gathers rows of selectThumbnails into videos, each with every set it has.
type sets struct {
	videos []Video
	at     map[string]int
}

// start forgets what an earlier try gathered.
func (s *sets) start() {
	s.videos, s.at = nil, map[string]int{}
}

// each gathers one row.
func (s *sets) each(rows *sql.Rows) error {
	var (
		path, kind sql.NullString
		i          trickplay.Info
		interval   int64
	)
	if err := rows.Scan(&i.ItemID, &path, &kind, &i.Width, &i.Height, &i.Columns, &i.Rows, &i.Count, &interval); err != nil {
		return err
	}
	i.Interval = time.Duration(interval) * time.Millisecond

	n, ok := s.at[i.ItemID]
	if !ok {
		n = len(s.videos)
		s.at[i.ItemID] = n
		s.videos = append(s.videos, Video{ID: i.ItemID, Path: path.String, Type: shortType(kind.String)})
	}
	s.videos[n].Thumbnails = append(s.videos[n].Thumbnails, i)

	return nil
}

// done is the videos gathered, each with its sets widest first.
func (s *sets) done() []Video {
	for _, v := range s.videos {
		slices.SortFunc(v.Thumbnails, func(a, b trickplay.Info) int { return b.Width - a.Width })
	}

	return s.videos
}

// videoTypes is the kinds of item Jellyfin takes thumbnails of, as its database names them.
var videoTypes = []any{"MediaBrowser.Controller.Entities.Movies.Movie", "MediaBrowser.Controller.Entities.TV.Episode", "MediaBrowser.Controller.Entities.Trailer", "MediaBrowser.Controller.Entities.Video", "MediaBrowser.Controller.Entities.MusicVideo"}

// selectWaiting asks for every video with a file and no thumbnails yet, read from the indexes as selectEveryThumbnail is, in the order of their
// paths.
const selectWaiting = `WITH items AS MATERIALIZED (SELECT rowid AS r, Id, Type FROM BaseItems WHERE Type IN (?, ?, ?, ?, ?)),
paths AS MATERIALIZED (SELECT rowid AS r, Path FROM BaseItems WHERE Path IS NOT NULL)
SELECT i.Id, p.Path, i.Type FROM items i JOIN paths p ON p.r = i.r
WHERE NOT EXISTS (SELECT 1 FROM TrickplayInfos t WHERE t.ItemId = i.Id)
ORDER BY p.Path`

// Waiting is every video Jellyfin has a file for and has made no thumbnails of yet, in the order of their paths.
func (d *DB) Waiting(ctx context.Context) ([]Video, error) {
	var videos []Video
	start := func() { videos = nil }
	each := func(rows *sql.Rows) error {
		var v Video
		if err := rows.Scan(&v.ID, &v.Path, &v.Type); err != nil {
			return err
		}
		v.Type = shortType(v.Type)
		videos = append(videos, v)

		return nil
	}
	if err := d.db.Rows(ctx, start, each, selectWaiting, videoTypes...); err != nil {
		return nil, err
	}

	return videos, nil
}

// Picture is what Jellyfin read of a video's first picture, and how long the video runs: what decides how Jellyfin takes thumbnails of it.
type Picture struct {
	// Index is the picture's stream number in the file, and Codec and PixelFormat how it is stored, as ffmpeg names them.
	Index       int
	Codec       string
	PixelFormat string
	// Width and Height are its size as stored, 0 when Jellyfin has none, and AspectRatio its shape as shown, "16:9".
	Width       int
	Height      int
	AspectRatio string
	// FrameRate is the rate Jellyfin counts its frames at: the average, unless that reads as 1000 or more, then the real rate. 0 when it has none.
	FrameRate float32
	// HDR, Interlaced and Rotation are what Jellyfin takes thumbnails of in ways of their own: a picture of high dynamic range, one made of two
	// fields, one stored turned by so many degrees.
	HDR        bool
	Interlaced bool
	Rotation   int
	// RunTime is how long the video runs.
	RunTime time.Duration
}

// selectPicture asks for a video's first picture stream and how long the video runs. Jellyfin numbers files of subtitles beside the video among
// the video's own streams, so the picture's number in the file is how many of the video's own come before it.
const selectPicture = `SELECT (SELECT count(*) FROM MediaStreamInfos x WHERE x.ItemId = s.ItemId AND x.StreamIndex < s.StreamIndex AND coalesce(x.IsExternal, 0) = 0), s.Codec, s.PixelFormat, s.Width, s.Height, s.AspectRatio, s.AverageFrameRate, s.RealFrameRate, s.ColorTransfer, s.DvProfile, s.IsInterlaced, s.Rotation, b.RunTimeTicks
FROM BaseItems b JOIN MediaStreamInfos s ON s.ItemId = b.Id AND s.StreamType = 1
WHERE b.Id = ? ORDER BY s.StreamIndex LIMIT 1`

// Picture is what Jellyfin read of the first picture of the video with this item ID, and false when it read none.
func (d *DB) Picture(ctx context.Context, id string) (Picture, bool, error) {
	var (
		p                              Picture
		codec, format, shape, transfer sql.NullString
		width, height, dv, rotation    sql.NullInt64
		average, actual                sql.NullFloat64
		interlaced                     sql.NullBool
		ticks                          sql.NullInt64
	)
	err := d.db.Retry(ctx, func() error {
		return d.db.QueryRowContext(ctx, selectPicture, strings.ToUpper(id)).Scan(&p.Index, &codec, &format, &width, &height, &shape, &average, &actual, &transfer, &dv, &interlaced, &rotation, &ticks)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Picture{}, false, nil
	}
	if err != nil {
		return Picture{}, false, err
	}

	p.Codec, p.PixelFormat, p.AspectRatio = codec.String, format.String, shape.String
	p.Width, p.Height, p.Rotation = int(width.Int64), int(height.Int64), int(rotation.Int64)
	p.Interlaced, p.RunTime = interlaced.Bool, time.Duration(ticks.Int64)*100
	// a missing average is not under 1000 either, as Jellyfin compares it
	if average.Valid && average.Float64 < 1000 {
		p.FrameRate = float32(average.Float64)
	} else if actual.Valid {
		p.FrameRate = float32(actual.Float64)
	}
	p.HDR = transfer.String == "smpte2084" || transfer.String == "arib-std-b67" || dv.Int64 > 0

	return p, true, nil
}

// lengthsAtOnce is how many videos' lengths are asked for in one question of Jellyfin's database.
const lengthsAtOnce = 500

// Lengths is how long Jellyfin read each of these videos to run, by item ID as its database spells it. A video Jellyfin has no length for is left
// out.
func (d *DB) Lengths(ctx context.Context, ids []string) (map[string]time.Duration, error) {
	lengths := make(map[string]time.Duration, len(ids))
	for batch := range slices.Chunk(ids, lengthsAtOnce) {
		args := make([]any, 0, len(batch))
		for _, id := range batch {
			args = append(args, strings.ToUpper(id))
		}

		got := map[string]time.Duration{}
		each := func(rows *sql.Rows) error {
			var (
				id    string
				ticks int64
			)
			if err := rows.Scan(&id, &ticks); err != nil {
				return err
			}
			// Jellyfin counts in ticks of a ten-millionth of a second
			got[id] = time.Duration(ticks) * 100

			return nil
		}
		if err := d.db.Rows(ctx, func() { clear(got) }, each, "SELECT Id, RunTimeTicks FROM BaseItems WHERE RunTimeTicks > 0 AND Id IN (?"+strings.Repeat(", ?", len(args)-1)+")", args...); err != nil {
			return nil, fmt.Errorf("reading how long Jellyfin's videos are: %w", err)
		}
		maps.Copy(lengths, got)
	}

	return lengths, nil
}

// shortType is Jellyfin's type without the namespace it is written with: Episode for MediaBrowser.Controller.Entities.TV.Episode.
func shortType(t string) string {
	return t[strings.LastIndex(t, ".")+1:]
}
