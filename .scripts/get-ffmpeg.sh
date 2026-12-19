#!/usr/bin/env bash
#
# Copies a server's own ffmpeg out of its Docker image, with every library it loads, so ebb can run the very ffmpeg the server runs. Each server
# ships a build of its own, and only that build makes pictures identical to the server's.
#
# The copy is for Linux on Intel or AMD, as the servers' images are. It lands in <dir>/<server>/<version>/, where version is the image's tag, and
# ffmpeg and ffprobe there run it with its own libraries, whatever Linux they are on. On a Mac they run only inside a Linux container.
#
# Usage: ./.scripts/get-ffmpeg.sh <server> <image> <ffmpeg in the image> <dir>
#        ./.scripts/get-ffmpeg.sh jellyfin jellyfin/jellyfin:12.3 /usr/lib/jellyfin-ffmpeg/ffmpeg .ffmpeg
set -euo pipefail

SERVER="${1:?name the server: emby or jellyfin}"
IMAGE="${2:?name the image, as jellyfin/jellyfin:12.3}"
FFMPEG="${3:?name where ffmpeg is in the image, as /usr/lib/jellyfin-ffmpeg/ffmpeg}"
DIR="${4:?name the folder to put it in, as .ffmpeg}"

PLATFORM=linux/amd64
DEST="$DIR/$SERVER/${IMAGE##*:}"

echo "==> pulling $IMAGE for $PLATFORM..."
docker pull --quiet --platform "$PLATFORM" "$IMAGE" > /dev/null

# a half-copied folder from a run that stopped is started again
rm -rf "$DEST"
mkdir -p "$DEST/bin" "$DEST/lib"
DEST="$(cd "$DEST" && pwd)"

# inside the image, ffmpeg and ffprobe each list the libraries they load, as the image finds them, and each is copied out with links followed,
# beside the image's own loader
echo "==> copying $SERVER's ffmpeg out of $IMAGE into $DEST..."
docker run --rm --platform "$PLATFORM" --user "$(id -u):$(id -g)" --entrypoint /bin/sh -v "$DEST:/out" "$IMAGE" -c '
  set -eu
  ffmpeg=$1
  ffprobe=$(dirname "$ffmpeg")/ffprobe
  for ld in /lib64/ld-linux-x86-64.so.2 /lib/ld-linux-x86-64.so.2 /lib/x86_64-linux-gnu/ld-linux-x86-64.so.2; do
    [ -e "$ld" ] && break
  done
  cp -L "$ffmpeg" "$ffprobe" /out/bin/
  cp -L "$ld" /out/lib/ld-linux-x86-64.so.2
  libs=$(for p in "$ffmpeg" "$ffprobe"; do LD_TRACE_LOADED_OBJECTS=1 "$p"; done | sed -n "s/.*=> \(\/[^ ]*\) .*/\1/p" | sort -u)
  [ -n "$libs" ]
  for lib in $libs; do
    cp -L "$lib" /out/lib/
  done
  "$ffmpeg" -hide_banner -version | head -1 | cut -d" " -f3 > /out/version
' sh "$FFMPEG"

# ffmpeg and ffprobe run the copies with the libraries beside them, not the machine's own; a video card's own libraries are still the machine's
for program in ffmpeg ffprobe; do
  cat > "$DEST/$program" <<EOF
#!/bin/sh
# $SERVER's $program, from $IMAGE: $(cat "$DEST/version")
here=\$(dirname "\$(readlink -f "\$0")")
exec "\$here/lib/ld-linux-x86-64.so.2" --library-path "\$here/lib" "\$here/bin/$program" "\$@"
EOF
  chmod +x "$DEST/$program"
done

echo "    $(cat "$DEST/version"), $(du -sh "$DEST" | cut -f1)"
echo "    run it as --ffmpeg $DEST/ffmpeg"
