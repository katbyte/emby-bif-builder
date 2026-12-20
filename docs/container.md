# Running it in a container

The image runs [`ebb serve`](commands.md#serve) with Jellyfin's own ffmpeg, so the thumbnails it makes are Jellyfin's byte for byte. It is `ghcr.io/katbyte/emby-bif-builder`, for Intel and ARM; `make docker` builds one from source.

It runs ffmpeg at a lower priority, as Jellyfin does, so the servers' own work comes first. It decodes on the processor, leaving the video card to Jellyfin.

## What it needs

- **Emby's `data` and `logs` folders**, read-only: its database, and its log, which says what Emby is making itself.
- **Jellyfin's folder**, read-only: its database, its settings in `config`, and its `log`.
- **The media**, to write BIFs beside the videos, and **Jellyfin's trickplay folder**, to write thumbnails in.
- **`/data`**, for the page's counts and the record of every change.

Run it as the user that owns the media, so what it writes comes out as the servers' own files do. Make the `/data` folder first, owned by that user.

## An example

```yaml
services:
  ebb:
    image: ghcr.io/katbyte/emby-bif-builder:latest
    container_name: ebb
    restart: always
    user: "1000:1000"
    volumes:
      - /srv/emby/data:/emby/data:ro
      - /srv/emby/logs:/emby/logs:ro
      - /srv/jellyfin:/jellyfin:ro
      - /srv/media:/srv/media
      - /srv/ebb:/data
    environment:
      - "EMBY_BIF_BUILDER_EMBY_DB_PATH=/emby/data/library.db"
      - "EMBY_BIF_BUILDER_JF_DB_PATH=/jellyfin/data/jellyfin.db"
      - "EMBY_BIF_BUILDER_JF_TRICKPLAY_PATH=/srv/media/.trickplay"
      # the servers see the media as /mnt/video; here it is where the host has it
      - "EMBY_BIF_BUILDER_MEDIA_PATHS=/mnt/video=/srv/media"
      - "EMBY_BIF_BUILDER_BUILD_WORKERS=8"
      - "EMBY_BIF_BUILDER_EVERY=week"
      # - "EMBY_BIF_BUILDER_FAILED_ONLY=true"
    # the page has no password and names every video it changes: keep it off the internet
    ports:
      - "9097:9097"
```

Any other setting in the [README](../README.md#settings) can be set the same way.
