# Commands

Every command but `trickplay` reads Emby's libraries and videos from its database, then reads each folder the videos are in, once, for whether each video is there and what BIFs are beside it. Over a share that takes a few minutes for a few hundred thousand videos; a line on the way says how far it has got. `--quiet` leaves that out.

A BIF is any file beside a video named `<video>.bif` or `<video>-<width>-<seconds>.bif`, where `<video>` is the video's file name without its extension. What a BIF holds is read from the file itself, not its name: a `-320-10.bif` can hold pictures 640 wide.

## scan

Reads everything once and says what it found: first each thing to look at, a line each, then the counts. Nothing is written.

### What it lists

| Listed as | What it is |
|---|---|
| broken | a BIF that cannot be read: it is not a BIF, it was cut short, its index is out of order, or its first picture cannot be shown |
| short | a BIF whose pictures stop well before the video does: a single picture for an hour of video, say |
| long | a BIF whose pictures run well past the video's end, as a BIF of another cut of the video would |
| unopened | a BIF that is listed but cannot be opened from here: see below. Nothing is known of it, so it is not counted as wrong |
| stray | a BIF none of whose names could be a video's beside it, or a half-written one a stopped run of `ebb` left: [`clean`](#clean) removes them |
| not found | a video Emby has whose file is not there, with whether its folder is there, gone too, or cannot be read |

How long each video is comes from Emby's database, and a short or long line says how long Emby has the video as, since that can be what is wrong. A BIF may fall short of its video, or run past it, by a tenth of the video and a picture or two before it is wrong, as the last picture falls either side of the end and the length Emby read can be a little out. A single picture of a clip under twenty seconds is fine. A BIF of a video Emby has no length for is only checked for whether it can be read, and the counts say how many there were.

Each broken, short or long line says whether `copy --upgrade` or `build --upgrade` replaces the BIF. A line that says neither is one no run of `ebb` replaces: a BIF already as wide as Jellyfin's thumbnails or as the video, say.

A stray is a BIF beside no video of its name: a video is beside it when a file of a video's kind has the name the BIF is named from, a folder does (a disc's), or Emby has a video of that name there and it was found. A video Emby has not got to yet keeps its BIF. A half-written BIF counts once it is an hour old, so one a run is writing now is never taken for one. Only the folders Emby's videos are in are read: a folder whose every video is gone, and that Emby no longer has, is not.

A video not found is most often one renamed or removed since Emby last read the library; once Emby reads it again, it drops the video or finds it where it went. `copy` and `build` leave it alone.

### The counts

Library by library:

| Column | What it counts |
|---|---|
| films, shows, episodes, extras | what Emby has in the library |
| with a BIF, without | the videos with one or more BIFs beside them, and those with none |
| not found | the videos Emby has whose file is not there |
| Jellyfin has | the videos Jellyfin has made thumbnails of |
| to copy | the videos with no BIF that Jellyfin has thumbnails of: what `copy` would make |
| to upgrade | the videos whose BIF is narrower than Jellyfin's thumbnails, cannot be read, or holds less than half as many pictures: what `copy --upgrade` would replace |

Then the BIFs: how wide their pictures are, how they are named and how many are named for other than what they hold, who made them (Emby, or `ebb` from Jellyfin or from the video), how many are broken, short or long and how many of those each run would replace, how many hold a single picture and how many of those are short for their video, how many cannot be opened from here, how many videos have more than one, and how many are strays. Then Jellyfin's thumbnails: how many videos have them, how wide, and how many are of videos Emby does not have.

Extras are counted in their column and left out of the rest unless `--extras` is given.

### Reading every picture

Reading a BIF reads its start: the header, the index of where each picture is, and the first picture. `--pictures` reads the whole of each and every picture in it, which finds a picture past the first that cannot be shown, holds nothing, or is a size other than the first. That is all of every BIF over the share, so it takes a good deal longer.

`--quiet` leaves out the lists and the lines on the way, and gives the counts alone.

### From a Mac

A Mac over a share lists a file whose name has its accents kept as separate characters, as some downloaded videos' are, but cannot open it. Such a video's BIFs are listed as unopened and counted apart from those that cannot be read, and `copy` and `build` leave the video, as a BIF written from the Mac would be named so Emby does not find it. Run `ebb` where the files are for those.

## copy

For each video Jellyfin has made thumbnails of (`copy-from-jf` is the same command):

| The video has | `copy` | `copy --upgrade` |
|---|---|---|
| no BIF | makes one | makes one |
| a BIF narrower than Jellyfin's thumbnails | leaves it | replaces it |
| a BIF that cannot be read, or holds less than half as many pictures | leaves it | replaces it |
| a BIF `ebb` cut, and Jellyfin has made its thumbnails again since | cuts it again | cuts it again |
| a BIF as wide as Jellyfin's thumbnails | leaves it | leaves it |
| no file where Emby has it | leaves it | leaves it |

The BIF holds Jellyfin's thumbnails as they are: the same width (640 for most videos, the video's own for one narrower), the same number, as far apart. Each is cut from its sheet and kept as a JPEG of quality 90, as Jellyfin keeps the sheets. Nothing is decoded but the sheets.

When a BIF is replaced, every other BIF beside the video is removed once the new one is in place, so Emby has only one to choose. A BIF written under the name of one already there takes its place in one step.

`ebb` knows a BIF it cut by a comment in its first picture naming the set of thumbnails and when their sheets were written, which anything showing the picture passes over. That is how it tells when Jellyfin has made them again.

## build

For each video Jellyfin has no thumbnails of, and that has no BIF, ffmpeg decodes the video and takes a picture every 10 seconds, or as often as the video's library is set to in Emby. Picture `k` is the frame at or before `k` × 10 seconds in, as Emby and Jellyfin count them. The pictures are `--size` wide, 640, unless the video is narrower as shown; a video whose pixels are not square is shown at its proper shape.

- `--keyframes` decodes only the key frames, which is many times faster. Each picture is then the key frame at or before its time, which can be a few seconds early.
- `--hwaccel cuda` decodes on an NVIDIA card, with an ffmpeg built to. A card already decoding for Jellyfin's own thumbnails is shared, and each goes slower.
- `--build-workers` says how many videos are decoded at once, one for each processor unless set.

With `--upgrade`, a BIF narrower than `--size`, and narrower than the video itself as Emby read it, is replaced, as is one that cannot be read.

Without `--jf-db-path`, every video without a BIF is built from, Jellyfin's or not.

## trickplay

Makes Jellyfin's own thumbnails of each video it has none of yet, as Jellyfin would: the same frames, the same size, the same sheets, in its trickplay folder. Jellyfin makes them one video at a time; `ebb` makes `--build-workers` at once, and can run on another machine. It reads Jellyfin alone, not Emby.

How they are made is read from Jellyfin's settings, `config/system.xml` beside its `data` folder, and ffmpeg is told what Jellyfin tells it. `--hwaccel cuda` decodes on an NVIDIA card the videos Jellyfin would put there.

Jellyfin adds the sheets to its database when its trickplay task or a library scan next reaches each video. `ebb` never writes to the database. A video whose folder is already there is left until Jellyfin finds it. Jellyfin works out how many thumbnails a set holds from the video's length, so it can be one or two out at the end, more for a video whose file gives the wrong frame rate.

Left to Jellyfin: videos that are HDR, interlaced or turned, which it makes its own way, and every video when it is set to key frames alone. Videos in a `backdrops` folder, as theme videos are, are left too, as Jellyfin makes none of them.

A video whose picture changes size partway, as an advert cut into a recording does, is taken past the change. Jellyfin's ffmpeg starts counting its frames again there, so Jellyfin takes the rest at the wrong times, or on a video card makes none. One that fails on the card is taken again on the processor.

The videos Jellyfin's log says it failed on go first, read from the `log` folder beside its `data` folder. `--failed-only` makes only those.

A video whose thumbnails are narrower than Jellyfin is now set to make, as those made before it was set wider are, gets wider ones beside them. One whose thumbnails are already as wide as the video is left.

It needs libjpeg-turbo's `djpeg` and `cjpeg`, which read and write the sheets as Jellyfin does. A set is written in a hidden folder and moved into place once whole, so Jellyfin never finds half of one.

With Jellyfin's own ffmpeg, from `make get-ffmpeg`, the sheets are Jellyfin's byte for byte, but for a video whose picture changes size. With another they hold the same pictures, a shade or so apart. A video Jellyfin shrinks on its video card also needs `--hwaccel cuda` and that card.

## serve

Runs until stopped, as a [container](container.md) does. It makes Jellyfin's thumbnails all the time, as `trickplay` does: those Jellyfin's log says it failed on first, then the rest Jellyfin has yet to make. `--failed-only` makes only the failures. The list is read again every hour, and no worker waits on another. An ffmpeg that writes no thumbnail for 10 minutes is stopped, and a video ebb failed on waits a day before it is tried again, then two, four and at most a week.

Each video's BIF is cut from its thumbnails as soon as they are made, as `copy --upgrade` would, rather than wait for Jellyfin to find them. `--cut-bifs=false` leaves it to the BIF round.

Alongside, once a day, it runs `copy --upgrade`, so Emby's BIFs become Jellyfin's 640-wide thumbnails. `--every week` makes that weekly; `3d`, `2w` and `12h` work too.

First it checks every set of Jellyfin's thumbnails: for sheets that are not there, and for thumbnails that fall well short of their video or run well past it, by the rule a BIF is held to, against the length Jellyfin read. No BIF is cut from such a set in place of one the video has, nor from sheets that are not there.

A web page on port 9097 (`--listen`) shows what each is doing, with a button for each that opens what it prints and can start one that is waiting, each video being made and how far it has got, what Emby and Jellyfin are making themselves, as their logs say, each library's videos, BIFs and trickplays, what is missing or could be wider, the backlog by day and about when it will be done, the videos that failed, all of them listed at `/failed.tsv`, the incomplete trickplays, how often Jellyfin made a trickplay again that ebb had made, each round, and the latest changes. Its counts and rounds are kept in `--state`, so a restart shows them and keeps to the schedule.

## lookup

Takes any number of things, each one of:

- a video, as the servers see it or as it is found here,
- a BIF beside a video,
- a Jellyfin item ID, with or without its dashes, in either case,
- a folder or sheet in Jellyfin's trickplay folder, which is named by the item ID.

For each it says what video it is and what that video has: where it is found, what Emby takes it for and which library holds it, each BIF beside it and what it holds, Jellyfin's item and thumbnails and how many of their sheets are there, and what `copy` and `copy --upgrade` would do for it.

## rename

Names each BIF for what it holds: `<video>-<width>-<seconds>.bif`, how wide its pictures are and how many seconds apart, read from the BIF itself. A `-320-10.bif` holding pictures 640 wide becomes `-640-10.bif`, and a bare `<video>.bif` gets its width and seconds. `copy` and `build` name the BIFs they write this way unless `--name` says otherwise, so `rename` is for the BIFs already there: those `ebb` wrote before, and any other whose name does not say what is inside.

A BIF that cannot be read, or cannot be opened from here, is left as it is, as is one whose new name another BIF beside the video already has. Only the name changes, with nothing read or written but that, and each renaming goes in the record. `--dry-run` says what would be renamed and renames nothing; `--limit` stops after so many. `scan` counts the BIFs `rename` would rename.

## clean

Removes the strays `scan` lists: each BIF none of whose names could be a video's beside it, left when its video was renamed or removed, whoever made it, and each half-written BIF a stopped run of `ebb` left, once it is an hour old.

Each folder is read again just before its strays are removed, and a BIF whose video has come back since stays. Each removal goes in the record. `--dry-run` says what would be removed and removes nothing.

## What every run that writes does

- **It is safe to stop.** An interrupt stops it between BIFs. A BIF being written is under a hidden name, `.<name>.<random>.ebb-tmp`, and is removed.
- **It says what it is doing.** Each video is said as it starts: which of how many it is, what is being done and why, what its BIF is made from (Jellyfin's set of thumbnails and how many sheets, or the video and how ffmpeg is taking its pictures) and the BIF it is written to. Once made, a line says what the BIF holds, how long it took and about how long the rest will take, and a line for each old BIF removed. Then the totals, with why the rest were left. `--verbose` adds a line for each video left and why.
- **A failure stops nothing else.** It is said, counted, and the run ends badly once the rest are done.
- **It keeps a record.** A line for every BIF written, replaced or removed, with tabs between when, what, the file and why, added to `--record`. The record is only ever added to.
- **It tries before doing.** `--dry-run` says what would be done and does nothing. `--limit` stops after so many videos.
