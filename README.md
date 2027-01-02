# emby-bif-builder

[![GitHub release](https://img.shields.io/github/v/release/katbyte/emby-bif-builder?color=blueviolet)](https://github.com/katbyte/emby-bif-builder/releases/latest)
[![Go Version](https://img.shields.io/github/go-mod/go-version/katbyte/emby-bif-builder?color=00ADD8)](https://github.com/katbyte/emby-bif-builder/blob/main/go.mod)
[![License](https://img.shields.io/github/license/katbyte/emby-bif-builder?color=blue)](https://github.com/katbyte/emby-bif-builder/blob/main/LICENSE)
![build](https://github.com/katbyte/emby-bif-builder/actions/workflows/build.yaml/badge.svg)
![tests](https://github.com/katbyte/emby-bif-builder/actions/workflows/pr-tests.yaml/badge.svg)
![acceptance](https://github.com/katbyte/emby-bif-builder/actions/workflows/pr-acceptance.yaml/badge.svg)
![lint](https://github.com/katbyte/emby-bif-builder/actions/workflows/pr-golangci-lint.yaml/badge.svg)
[![coverage](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/katbyte/emby-bif-builder/badges/coverage.json)](https://github.com/katbyte/emby-bif-builder/actions/workflows/coverage.yaml)

`ebb` gives Emby the pictures it shows while you scrub through a video and for its chapters: a BIF file beside each video. It also checks the BIFs already there, for ones that are broken or too short for their video, and finds ones left behind when their video was renamed or removed.

Where Jellyfin has already made thumbnails of a video, the BIF is cut from those, with no video decoded. Where it has not, the BIF can be built from the video with ffmpeg. Either way the pictures are 640 wide, where Emby's own are 320, which looks soft on a phone and blurry on a big screen.

It can also make Jellyfin's own thumbnails for the videos Jellyfin has not got to, as Jellyfin would, several videos at once.

**Colour means the same thing everywhere**: green is done or as it should be, yellow is something to do, red is wrong or failed, gray needs nothing, and cyan is what to look at. It is left out when the output is not a terminal.

**How it behaves.** It reads Emby's and Jellyfin's databases to know what there is, and never writes to either, nor takes a lock on them. It writes only BIFs, beside their videos, and Jellyfin's thumbnails when asked, in its trickplay folder. It removes only a BIF it is replacing. Each BIF is written under a hidden name and renamed into place once whole, so Emby never reads half of one. Every file it writes or removes goes in a record.

## Install

```bash
brew install katbyte/tap/emby-bif-builder               # or
go install github.com/katbyte/emby-bif-builder@latest   # which names it emby-bif-builder: make install names it ebb
```

or a ready-built program from the [releases](https://github.com/katbyte/emby-bif-builder/releases/latest), for Linux and macOS.

Every release is signed with cosign and carries a record of how it was built. To check a download, or the image:

```bash
gh attestation verify emby-bif-builder_*_linux_amd64.tar.gz --repo katbyte/emby-bif-builder
gh attestation verify oci://ghcr.io/katbyte/emby-bif-builder:latest --repo katbyte/emby-bif-builder
```

## Quick start

Point it at the two databases and Jellyfin's trickplay folder, in `~/.emby-bif-builder`:

```env
EMBY_DB_PATH=/home/docker/config/emby/data/library.db
JF_DB_PATH=/home/docker/config/jellyfin/data/jellyfin.db
JF_TRICKPLAY_PATH=/home/docker/config/jellyfin/data/trickplay
```

Then:

```bash
ebb scan                      # what is wrong or stray, then what has a BIF and what Jellyfin has, library by library
ebb copy --dry-run            # what copy would do, doing nothing
ebb copy                      # a BIF for every video Jellyfin has thumbnails of and that has none
ebb copy --upgrade            # and replace Emby's 320-wide ones with Jellyfin's 640-wide thumbnails
ebb build --keyframes         # a BIF from the video itself, for videos Jellyfin has not got to
ebb trickplay                 # Jellyfin's own thumbnails, for the videos it has not got to
ebb lookup <video, BIF or Jellyfin item ID>   # what one video has, and what copy would do for it
ebb rename                    # name each BIF for what it holds: -320-10.bif holding 640-wide pictures becomes -640-10.bif
ebb clean                     # remove the BIFs left behind when their video was renamed or removed
```

`--limit 10` does no more than ten, for a first try. `--libraries TV` looks at one library alone.

## What each command does

| Command | What it does |
|---|---|
| [`scan`](docs/commands.md#scan) | reads everything once, lists each BIF that is broken, short or long for its video with the run that replaces it, each stray and each video not found, then counts each library's videos, those with a BIF and without and what copy would do, and how wide, how named and who made the BIFs; with `--pictures`, reads every picture too |
| [`copy`](docs/commands.md#copy) | cuts a BIF from Jellyfin's thumbnail sheets for each video that has none; with `--upgrade`, also replaces BIFs narrower than Jellyfin's thumbnails, and removes the old ones |
| [`build`](docs/commands.md#build) | builds a BIF from the video with ffmpeg, for videos Jellyfin has no thumbnails of |
| [`trickplay`](docs/commands.md#trickplay) | makes Jellyfin's own thumbnails of each video it has none of, as Jellyfin would, for Jellyfin to find; those Jellyfin failed on first |
| [`serve`](docs/commands.md#serve) | runs until stopped, as a [container](docs/container.md) does: makes Jellyfin's thumbnails all the time, those it failed on first, upgrades Emby's BIFs every day or week, and shows it all on a web page |
| [`lookup`](docs/commands.md#lookup) | says what a video, a BIF beside one, a Jellyfin item ID or a trickplay folder is, and what each server has for it |
| [`rename`](docs/commands.md#rename) | names each BIF for what it holds, `<video>-<width>-<seconds>.bif`, so a `-320-10.bif` holding pictures 640 wide becomes `-640-10.bif` |
| [`clean`](docs/commands.md#clean) | removes the strays scan lists: BIFs whose video is no longer beside them, and half-written ones |

Films and episodes get BIFs. Trailers, theme videos and the other extras only do with `--extras`.

## Settings

All can be a flag, an environment variable, or a line in a settings file.

| Variable | Flag | Default | What it sets |
|---|---|---|---|
| `EMBY_BIF_BUILDER_EMBY_DB_PATH` | `--emby-db-path` | | Emby's `library.db`, for its libraries and videos |
| `EMBY_BIF_BUILDER_JF_DB_PATH` | `--jf-db-path` | | Jellyfin's `jellyfin.db`, for the thumbnails it has made |
| `EMBY_BIF_BUILDER_JF_TRICKPLAY_PATH` | `--jf-trickplay-path` | | Jellyfin's trickplay folder, where its thumbnail sheets are |
| `EMBY_BIF_BUILDER_MEDIA_PATHS` | `--media-paths` | none | where the videos are found when that is not where the servers see them, as `/mnt/video=/Volumes/video` |
| `EMBY_BIF_BUILDER_LIBRARIES` | `--libraries` | all | the only libraries to look at, by name: `TV,Movies` |
| `EMBY_BIF_BUILDER_EXTRAS` | `--extras` | `false` | give trailers and the other extras BIFs too |
| `EMBY_BIF_BUILDER_NAME` | `--name` | `size` | [what the BIFs written are called](#what-the-bifs-are-called) |
| `EMBY_BIF_BUILDER_RECORD` | `--record` | `~/.emby-bif-builder-changes.tsv` | the record of every BIF written, replaced or removed; empty for none |
| `EMBY_BIF_BUILDER_READ_WORKERS` | `--read-workers` | `32` | how many folders and BIFs are read at once |
| `EMBY_BIF_BUILDER_WORKERS` | `--workers` | one for each processor | how many BIFs are cut at once |
| `EMBY_BIF_BUILDER_BUILD_WORKERS` | `--build-workers` | one for each processor | how many videos are decoded at once |
| `EMBY_BIF_BUILDER_SIZE` | `--size` | `640` | how wide `build` makes the pictures, unless the video is narrower |
| `EMBY_BIF_BUILDER_FFMPEG` | `--ffmpeg` | `ffmpeg` | the ffmpeg `build` and `trickplay` run |
| `EMBY_BIF_BUILDER_HWACCEL` | `--hwaccel` | none | `cuda` to decode on an NVIDIA card |
| `EMBY_BIF_BUILDER_KEYFRAMES` | `--keyframes` | `false` | decode only key frames: many times faster, each picture the key frame at or before its time |
| `EMBY_BIF_BUILDER_EVERY` | `--every` | `day` | how often `serve` upgrades Emby's BIFs: `week`, `3d`, `12h` |
| `EMBY_BIF_BUILDER_FAILED_ONLY` | `--failed-only` | `false` | `serve` makes only the thumbnails Jellyfin failed on |
| `EMBY_BIF_BUILDER_CUT_BIFS` | `--cut-bifs` | `true` | `serve` cuts each video's BIF as soon as it makes the trickplay |
| `EMBY_BIF_BUILDER_LISTEN` | `--listen` | `:9097` | where `serve` shows its page |
| `EMBY_BIF_BUILDER_STATE` | `--state` | `~/.emby-bif-builder-serve.json` | where `serve` keeps its page's counts and rounds |
| `EMBY_BIF_BUILDER_LOG` | | `WARN` | log level: `INFO` or `DEBUG` say more |
| `EMBY_BIF_BUILDER_CONFIG` | `--config` | | the one settings file to read |

The settings file is `./.emby-bif-builder` or `~/.emby-bif-builder`. Its keys are the variable names without `EMBY_BIF_BUILDER_`. A flag or an environment variable wins over the file.

Each run also takes `--dry-run`, `--limit` and `--upgrade`, which are never settings, so a lasting setting cannot replace files nobody asked to.

## Where to run it

Anywhere that can read the two databases and Jellyfin's trickplay folder, and read and write the media.

- **On the media server's machine** it sees everything where the servers do, and a BIF it writes through the same share Emby reads the media from comes out just as Emby's own do: same owner, same permissions.
- **On another machine** that sees the media over a share, `--media-paths` says where: `/mnt/video=/Volumes/video`. A server folder mapped somewhere else gets a pair of its own, and the deepest folder wins.
- **A Mac cannot reach every name over a share.** A name whose accents are kept as separate characters, as some downloaded videos' are, is listed but cannot be opened, nor a BIF written beside it under its name. `ebb` leaves such a video and says so; run it where the files are for those.

The databases are opened read-only and as if they could not change, so no lock is taken and the servers never wait on `ebb`, even over a share. What a server wrote in its last few minutes and has not yet folded into its database file is seen on the next run.

`build` needs ffmpeg where it runs. It decodes on the processor unless told `--hwaccel cuda`, so a video card Jellyfin is busy with is left to it.

`trickplay` also needs libjpeg-turbo's `djpeg` and `cjpeg` (`brew install jpeg-turbo`, or `apt install libjpeg-turbo-progs`), and leave to write to Jellyfin's trickplay folder.

For thumbnails identical to Jellyfin's, byte for byte, `trickplay` needs Jellyfin's own ffmpeg. `make get-ffmpeg` copies Emby's and Jellyfin's out of their Docker images into `.ffmpeg/<server>/<version>/`, for Linux on Intel or AMD; `EMBY_IMAGE` and `JELLYFIN_IMAGE` pick the versions. Then `--ffmpeg .ffmpeg/jellyfin/12.3/ffmpeg`.

## What the BIFs are called

Emby finds a BIF beside a video whichever of these it is called, and shows what is inside. `--name` chooses:

- `size`, the default: `<video>-640-10.bif`, how wide the pictures inside are and how many seconds apart. A video narrower than 640 has pictures as wide as itself, and its BIF says so: `-576-10.bif`. [`ebb rename`](docs/commands.md#rename) gives the BIFs already there these names.
- `emby`: `<video>-320-10.bif`, the name Emby gave its own at 320, whatever the width inside.
- `bare`: `<video>.bif`, as Roku players named them.

## How this is built

- **Tested against made-up servers.** The tests lay out an Emby and a Jellyfin database with the tables and columns of real ones, a media folder, Jellyfin's thumbnail sheets, and BIFs as Emby makes them.
- **Each picture is checked to be the right one.** Every thumbnail in a test is painted a shade of its own, so a BIF cut from the wrong place, or out of order, fails. A video made by ffmpeg brightens by the second, so a picture taken at the wrong time fails.
- **The program is tested as it ships.** Live tests run the built program from a settings file and from the environment, copy, upgrade, run again and build, and check what is left on disk and in the record.
- **What no test reaches.** Emby and Jellyfin themselves. BIFs cut from Jellyfin's sheets were checked by hand in Emby's web player and Android app, for chapters and for scrubbing.
- **Checks CI runs.** Unit tests under the race detector, and the live tests. golangci-lint, CodeQL, govulncheck and a scan of the built program. Linters for the workflows, shell scripts, YAML, markdown and spelling.

## More

- [Every command, and what it does to each video](docs/commands.md)
- [Running it in a container](docs/container.md)
- [What a BIF is, and how Jellyfin keeps its thumbnails](docs/formats.md)
- [Development and tests](docs/development.md)
- [Contributing and releases](CONTRIBUTING.md)
