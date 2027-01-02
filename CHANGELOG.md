# Changelog

## Unreleased

- **Signed releases**, each with a record of how it was built. `gh attestation verify` checks a download or the image.
- **A release needs a signed tag.** One made without `git tag -s` stops before anything is built.

## 0.3.8 (2026-12-24)

- **`serve` cuts each video's BIF as soon as it makes the trickplay,** not once Jellyfin finds it; `--cut-bifs=false` turns it off.
- **The page counts the BIFs as they are cut,** not only after each BIF round.
- **The page says when Jellyfin makes a trickplay again that ebb already made,** so wasted work shows.

## 0.3.7 (2026-12-22)

- **The backlog chart counts each hour,** so it shows the shape of each day, not a line between days.

## 0.3.6 (2026-12-20)

- **The Library card's trickplays move straight after an upgrade,** not from the next round of BIFs.

## 0.3.5 (2026-12-20)

- **The Jellyfin card is short again,** and what Jellyfin is making has its own table above ebb's.
- **The Library card counts the BIFs and thumbnails that could be wider.**
- **A button at the top for each task** says what it is doing, opens what it prints, and starts one that is waiting.
- **The page shows what Emby is making itself,** from its log; mount Emby's `logs` folder beside its `data`.
- **A video that keeps failing waits longer each time,** up to a week, and `/failed.tsv` lists every failure.
- **Jellyfin's row says when its task is running,** with how many it made and failed.
- **The page says trickplays throughout,** and their counts move as they are made, ebb's counted before Jellyfin finds them.
- **The version links to its release.**

## 0.3.4 (2026-12-19)

- **The page says how long each step has left,** and what Jellyfin is making itself, which now counts toward the finish date.

## 0.3.3 (2026-12-19)

- **The page fills its cards minutes after a start, not fifteen,** and a card still counting says how far it has got.
- **The page names the four most common widths** and counts the rest as one.

## 0.3.2 (2026-12-19)

- **`serve` keeps every worker busy**, with no stop each hour; a hung ffmpeg is stopped, and a failed video waits a day.
- **The page shows each video being made** and how far it has got, each step of the BIF round, and the counts from the start.
- **The page dates the next BIF round right** during the first, and a restart no longer drags down ebb's pace.

## 0.3.1 (2026-12-19)

- **`serve` finds Jellyfin's incomplete thumbnails**, missing sheets or short of their video, lists them, and replaces no BIF from them.
- **`trickplay` and `build` decode a video per processor at once**, where they did one; `--build-workers` still sets it.

## 0.3.0 (2026-12-19)

- **`trickplay` makes thumbnails of videos whose picture changes size partway**, as an advert cut in does, where Jellyfin fails or mistimes them.
- **`trickplay` makes the videos Jellyfin failed on first.** `--failed-only` makes only those.
- **`trickplay` remakes thumbnails narrower than Jellyfin is now set to make**, beside the old ones.
- **`serve` keeps at it, with a web page.** It mends Jellyfin's failures hourly and upgrades Emby's BIFs daily, or as `--every` says.
- **A container image runs `serve`** with Jellyfin's own ffmpeg: `ghcr.io/katbyte/emby-bif-builder`.

## 0.2.1 (2026-12-19)

- **`trickplay` leaves videos in a `backdrops` folder**, such as theme videos, which Jellyfin makes no thumbnails of.

## 0.2.0 (2026-12-19)

- **The licence is now AGPL-3.0.** Anyone who runs a changed copy for others over a network must share their changes.
- **`scan` and `copy` no longer go quiet before the counts or the first BIF**: checking whether Jellyfin has made again the thumbnails of each video ebb cut a BIF from is a step of its own that says as it starts and ends and how far it has got, and when the share has not answered about one folder for a while, names the video and the folder. Over a share this check took many minutes with nothing said, and looked like the run had stopped.
- **That check is done once, a few folders at a time**, so one the share is slow to answer about no longer holds up the rest.
- **Reading the folders and BIFs is about three times quicker from a Mac over a share**: BIFs are read as a step of their own, 32 at once, so a folder of thousands no longer waits on one reader, and only the start of each is fetched, where a Mac fetched far more than was asked for. `--read-workers` sets how many are read at once; `--workers` now sets only how many BIFs are cut at once.
- **`copy` cuts one BIF for each processor at once, where it cut 8**: cutting is picture work, with little waiting on the share, so on a Mac with 18 processors a run takes a bit over half as long. `--workers` still sets it.
- **`scan` says as it reads how long Emby has each video as**, and how long that took.
- **Built with Go 1.27.5, which closes a hole that let a forged certificate pass as real.**
- **`trickplay` makes Jellyfin's own thumbnails** for videos it has not got to, as Jellyfin would, several at once.
- **`make get-ffmpeg` copies Emby's and Jellyfin's own ffmpeg** out of their images, so `trickplay` matches Jellyfin's sheets byte for byte.

## 0.1.1 (2026-10-20)

- **A BIF is named for what it holds**: `copy` and `build` name each `<video>-<width>-<seconds>.bif`, `-640-10.bif` for most, where they named it `-320-10.bif` whatever was inside. `--name emby` names them as before.
- **`rename` gives the BIFs already there the names for what they hold**: a `-320-10.bif` holding pictures 640 wide becomes `-640-10.bif`. Only the name changes, and each renaming is recorded. `scan` counts the BIFs it would rename.

## 0.1.0 (2026-10-20)

The first release: BIFs for Emby, cut from Jellyfin's thumbnails or built from the video.

- **`scan` reads everything once and says what it found**: each BIF that is broken, or whose pictures stop well before their video ends or run well past it, with the run that replaces it; each stray; each video Emby has whose file is not there. Then library by library the films, shows, episodes and extras, those with a BIF and without, and what `copy` would make or replace, and how wide the BIFs are, how they are named, who made them and how many are wrong. `--pictures` reads every picture in every BIF.
- **`copy` cuts a BIF from Jellyfin's thumbnails** for each video that has none, with nothing decoded: 640 wide for most videos, where Emby's own are 320.
- **`copy --upgrade` replaces narrower BIFs** with Jellyfin's wider thumbnails, and those that cannot be read or hold too few pictures, and removes every other BIF beside the video.
- **A BIF `ebb` cut is cut again** once Jellyfin has made its thumbnails again.
- **`build` makes a BIF from the video itself** with ffmpeg, for videos Jellyfin has not got to: on the processor or an NVIDIA card, from every frame or key frames alone.
- **A video a Mac cannot reach over a share is left, and said**: one whose name has its accents kept as separate characters is listed but cannot be opened, so its BIFs are not taken for broken, and no BIF is written beside it under a name Emby would not find. A file the share says is not there but its folder lists is not taken to be removed.
- **`clean` removes the strays**: BIFs left behind when their video was renamed or removed, and half-written ones a stopped run left, reading each folder again first and recording each removal.
- **`lookup` says what one video has**, named by its path, a BIF beside it, a Jellyfin item ID or a trickplay folder, and what `copy` would do for it.
- **Colour that means something**, the same in every command: green done or fine, yellow to do, red wrong or failed, gray nothing needed.
- **`copy` and `build` say each video as they go**: which of how many it is, what its BIF is made from and where it goes, then what was made and about how long the rest will take.
- **Progress goes from red to green**: the count and percentage of folders read, and the number of each video copied or built, change colour as the run goes.
- **Each step says what it is doing**: reading Emby's videos, then Jellyfin's thumbnails, then the folders, each with how many it found and how long it took.
- **Jellyfin's thumbnails are read in seconds over a share**, not a minute or two, from two of its indexes rather than every item.
- **A database read from a Mac over a share is read as it is now**: the Mac's copy of it in memory is dropped first, as the Mac is not told when the server changes it and would hand back parts of it as they were, which reads as a damaged database.
- **Nothing is written to either server's database**, and no lock is taken on one, so the servers never wait on it, even over a share.
- **Emby never reads half a BIF**: each is written under a hidden name and renamed into place once whole, and a BIF that appeared since its folder was read is left as it is.
- **Every BIF written, replaced or removed is recorded**, in a file only ever added to.
- **A dry run first**, and a limit on how many to do.
- **Runs where the servers do, or on another machine** that sees the media over a share, with `--media-paths` saying where.
- Ships as a Homebrew formula and ready-built programs, for Linux and macOS.
