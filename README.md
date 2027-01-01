<br/>
<p align="center">
<img src="assets/go2tv-logo-color.svg" width="225" alt="Go2TV logo">
</p>
<br/>
<div align="center">
<p>

[![Release Version](https://img.shields.io/github/v/release/alexballas/Go2TV?label=Release)](https://github.com/alexballas/Go2TV/releases/latest)
[![Tests](https://github.com/alexballas/go2tv/actions/workflows/go.yml/badge.svg?branch=devel)](https://github.com/alexballas/go2tv/actions/workflows/go.yml)
</p>
Cast media files to Smart TVs, Chromecast and AirPlay devices.<br/>
<b>New in 3.0: AirPlay 2 from Linux, Windows, macOS and Android.</b>
</div>

---

## What is Go2TV?

Go2TV lets you play video, audio, and image files on your Smart TV, Chromecast or AirPlay device directly from your computer or phone. It works with:

- **Smart TVs** - Samsung, LG, Sony, and others that support DLNA/UPnP
- **Chromecast** - Google Chromecast, Chromecast with Google TV, and compatible devices
- **AirPlay** - Apple TV, smart TVs with AirPlay 2, Macs with AirPlay Receiver turned on, and AirPlay 2 speakers (audio)
- **Apps** - BubbleUPnP, GMediaRender, and other media receiver apps

No need to copy files to a USB drive or set up a media server. Just select your file, pick your device, and play.

## New in 3.0: AirPlay 2

No iPhone or Mac needed to cast from. Go2TV sends to Apple TV, AirPlay 2 smart TVs, Macs and AirPlay 2 speakers from Linux, Windows, macOS and Android.

- **Plays what AirPlay can't** - MKV is remuxed to HLS without re-encoding; VP9, Opus and other unsupported codecs are transcoded (requires FFmpeg)
- **HDR stays HDR** - HDR10 and HLG video keeps its HDR when played directly or remuxed
- **Subtitles** - External or embedded MKV subtitles shown as a subtitle track, or burned in
- **Full control** - Pause, seek and volume, including seeking while a file is still being converted
- **Pair once** - PIN or receiver password; one pairing works in the desktop app, CLI and Web UI
- **Wherever Go2TV runs** - Desktop app, Android, CLI and headless server mode with the Web UI
- **Speakers too** - HomePod and other AirPlay 2 speakers, including PTP speakers such as Sonos Era (not on Android)

See [AirPlay](#airplay) for setup, supported receivers and limits.

## Features

- **Internet radio** - Browse Radio Browser stations by name, genre, or country; save favorites and cast to DLNA, Chromecast or AirPlay
- **Auto-discovery** - Automatically finds Smart TVs, Chromecast and AirPlay devices on your network
- **Transcoding** - Converts incompatible video formats on-the-fly (requires FFmpeg)
- **Subtitles** - Supports external SRT/VTT/ASS/SSA files and embedded MKV subtitles
- **Seek support** - Jump to any position, or skip back 10s / forward 30s
- **Audio track selection** - Pick another language or commentary track (needs FFmpeg)
- **Torrent playback** - Paste a magnet link or open a .torrent, choose a media file, and cast while downloading. Missing ranges download on demand, including FFmpeg input seeks.
- **Playlist playback** - Single-file and multi-file playlists with add/remove/reorder/select support
- **Loop and auto-play** - Loop the current file or auto-play through the playlist
- **DLNA Gapless Playback** - Supported for DLNA devices
- **RTMP Server** - Cast live streams from OBS directly to Chromecast (requires FFmpeg)
- **Cast Desktop** - Cast desktop as a live stream to DLNA, Chromecast or AirPlay devices (requires FFmpeg)
- **Web UI (server mode)** - Browse media roots, tune in to internet radio and control casting from any browser on your network
- **GUI and CLI** - Use the graphical interface or command line

---

## Screenshots

**GUI Mode**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/screenshots/gui-airplay-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="assets/screenshots/gui-airplay-light.png">
  <img alt="Go2TV GUI casting to an AirPlay device" src="assets/screenshots/gui-airplay-dark.png">
</picture>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/screenshots/gui-settings-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="assets/screenshots/gui-settings-light.png">
  <img alt="Go2TV GUI settings" src="assets/screenshots/gui-settings-dark.png">
</picture>

**CLI Mode**

![Go2TV CLI](assets/screenshots/cli.gif)

**Web UI (Server Mode)**

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/webui-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="assets/webui-light.png">
  <img alt="Go2TV Web UI" src="assets/webui-dark.png">
</picture>

---

## Installation

**macOS**: Install with Homebrew:

```bash
brew install --cask go2tv
```

**Linux**: Install from [Flathub](https://flathub.org/en/apps/app.go2tv.go2tv):

```bash
flatpak install flathub app.go2tv.go2tv
```

Or **download the latest release** from the [releases page](https://github.com/alexballas/Go2TV/releases/latest).

- **Windows GUI**: Download `go2tv_vX.Y.Z_windows_amd64.zip`, extract, and run `go2tv.exe`
- **Windows CLI**: Download `go2tv_vX.Y.Z_windows_amd64_lite.zip`, extract, and run `go2tv-lite.exe`
- **macOS**: Download `go2tv_vX.Y.Z_macOS_amd64.zip` (Intel) or `go2tv_vX.Y.Z_macOS_arm64.zip` (Apple Silicon), extract, and run the app
- **Linux**: Download `go2tv_vX.Y.Z_linux_amd64.zip` (or appropriate arch), extract, and run `go2tv`
- **Android**: Download `go2tv_vX.Y.Z.apk` for the arm64 build with bundled FFmpeg transcoding

For release downloads, Go2TV is a single executable with no installation required. Just download and run.

Windows releases are not code-signed, so SmartScreen may show "Windows protected your PC" on
first run. Click **More info**, then **Run anyway**.

On Android, opening the downloaded APK asks you to allow installs from that app (your
browser or file manager). Allow **Install unknown apps** for it, then go back and install.

### Optional: FFmpeg for Transcoding

For maximum compatibility with all devices and file formats, install [FFmpeg](https://ffmpeg.org/download.html). Go2TV will automatically use it when needed.
Go2TV needs FFmpeg 4.4 or newer. AirPlay casts of Dolby Vision profile 5 video that is not a ready-to-play MP4 (for example MKV) need FFmpeg 6.1 or newer.
When transcoding is enabled, Go2TV probes available GPU H.264 encoders first and falls back to `libx264` if hardware encoding is unavailable or fails at startup.

- **Linux**: `sudo apt install ffmpeg` or equivalent for your distro
- **macOS**: `brew install ffmpeg`
- **Windows**: `winget install Gyan.FFmpeg`, or download from [ffmpeg.org](https://ffmpeg.org/download.html) and add it to `PATH`
- **Flatpak**: FFmpeg is bundled automatically
- **Android**: FFmpeg is bundled in the default APK. It is arm64-only; source builds target Android API 21 and include MediaCodec, `libx264`, zlib/PNG, and libass for text subtitle burn-in.

If Go2TV can't find FFmpeg, point it at the binary in **Settings → Advanced → ffmpeg Path**
(GUI) or pass `-ffmpeg /path/to/ffmpeg` (CLI).

---

## Usage

### GUI

Select a media file (or drag and drop it onto the main window), pick a device from the list, and click **Play**.

For internet radio, click **Radio…** beside the main media controls. Enter a station name or genre, then press the adjacent search icon or Enter. Choose **Select country** below the search field to filter results, or open **Favorites**. **Popular** clears the search and returns to popular stations in the selected country. **All countries (clear selection)** removes the country filter. Select a station and click **Use station**; choosing a new station stops existing playback, closes the picker, and fills the main URL field. Then choose a device and press the normal **Cast/Play** button. Station icons appear when available and accompany playback artwork. Favorites refresh by UUID, falling back to the saved URL when the directory is unavailable.

Enable the main **Transcode** checkbox when a receiver cannot play the original radio stream. FFmpeg relays stereo AAC audio, including HLS stations. Android bundles FFmpeg; desktop builds need FFmpeg installed. Receivers must support AAC. Direct stations that supply ICY metadata show their current track in the main playback controls; HLS and stations without ICY metadata have no track display.

For torrents, click **Torrent…**, paste a magnet link or open a `.torrent`, and choose
**Use file**. Pick a device and cast immediately. Seeks fetch missing pieces first;
FFmpeg transcoding uses the same seekable source. **Cancel download** stops playback
and removes the temporary cache. Loading another torrent or quitting also removes it.

On Android, the same **Torrent…** flow supports magnets and provider-backed
`.torrent` documents. Torrent files can also be shared or opened from other apps.
Downloads continue in the background until **Cancel download**, even after **Stop**.

For AirPlay, go2tv asks for pairing the first time you cast to a receiver that needs it:
the receiver shows a 4-digit PIN and go2tv asks you to type it, or go2tv asks for the
receiver's AirPlay password when it has one. On a Mac, first accept
the AirPlay request on its screen (see [AirPlay](#airplay)). On desktop, pairings are saved
and shared with the CLI and the Web UI; on Android they stay in the app. To remove one,
open **Settings → AirPlay Pairings** (desktop: **Settings → Connections → AirPlay Pairings → Manage…**).

#### Playlist

The **Playlist** window lets you add, remove, reorder, and select files. Dragging files onto
the main window replaces the playlist; dragging them onto the Playlist window appends them.
**Next**, **Previous**, and **Auto-Play Next File** follow the playlist order.

#### Language

The GUI follows the system language by default, including Spanish and Polish. To override it, open
**Settings → Language** and choose English, Español, Polski, or 中文(简体). Go2TV must be restarted
for the change to take effect.

### CLI

Run `go2tv -h` for all options.

First, find your device's URL. `go2tv -l` keeps scanning and lists each device
with its URL in brackets; press `q` to quit:

``` console
$ go2tv -l
Scanning devices... (q to quit)

• Kitchen speaker Chromecast [http://192.168.1.50:8009]
• Living Room TV DLNA [http://192.168.1.100:8060/]
• Bedroom Apple TV AirPlay [airplay://192.168.1.60:7000] (not paired: go2tv -pair -t airplay://192.168.1.60:7000)
```

Pass that URL to `-t`. The addresses below are examples; use the ones `-l`
shows for your devices. Chromecast URLs normally end in `:8009`; DLNA URLs vary
by TV; AirPlay URLs start with `airplay://` and need the port.

Common commands:

``` console
# List available devices
go2tv -l

# Scan once (about 5 s) and print devices as JSON, for scripts
go2tv -l -json

# Play a local file
go2tv -v movie.mp4 -t http://192.168.1.100:8060/

# Play with subtitles and transcoding
go2tv -v movie.mkv -s movie.srt -tc -t http://192.168.1.100:8060/

# Play a remote file
go2tv -u https://example.com/movie.mp4 -t http://192.168.1.50:8009

# Cast a torrent before download completes (also supported by go2tv-lite)
go2tv -v movie.torrent -torrent-file 0 -t http://192.168.1.100:8060/
go2tv -u 'magnet:?xt=urn:btih:...' -torrent-file 0 -tc -t http://192.168.1.50:8009

# Chromecast compatibility fallback for external captions (requires -tc)
go2tv -v movie.mkv -s movie.srt -tc -burn-subtitles -t http://192.168.1.50:8009

# Stream from another command
yt-dlp -o - "https://youtu.be/..." | go2tv -t http://192.168.1.50:8009

# Transcode with a custom FFmpeg binary
go2tv -tc -ffmpeg /path/to/ffmpeg -v movie.mkv -t http://192.168.1.50:8009

# List a video's audio tracks, then cast with track 2
go2tv -la -v movie.mkv
go2tv -v movie.mkv -a 2 -t http://192.168.1.100:8060/

# Pair with an AirPlay receiver once, then cast to it
go2tv -pair -t airplay://192.168.1.60:7000
go2tv -v movie.mkv -s movie.srt -t airplay://192.168.1.60:7000
```

Non-default audio tracks need FFmpeg. DLNA and Chromecast transcode the video, as
with `-tc`; [AirPlay](#airplay) does not re-encode it for that. In the
interactive screen, `←`/`→` skip back 10 seconds and forward 30 seconds.

Omit `-torrent-file` for torrents containing one media file. For multiple media
files, omitting it lists their indexes. Torrents work in desktop GUI, mobile,
CLI/TUI, and Web UI. Chromecast automatically renders embedded text captions in
MKV/WebM torrents while downloading; external `-s` captions take precedence.
Use `-no-torrent-subtitles` to disable automatic torrent captions. These flags
also work with `go2tv-lite`.

#### AirPlay

AirPlay targets are `airplay://IP:PORT` URLs as `-l` prints them; the port is
required (usually `7000`). `-l -json` lists them with `"url":"airplay://…"`, the
receiver `"id"` and `"paired"`.

Most receivers need a one-time pairing. `go2tv -pair -t airplay://IP:7000` asks
the receiver for a PIN, prompts for the 4 digits it shows, and exits. A cast to
an unpaired receiver from a terminal runs the same prompt first. With no terminal
(for example under a service manager), it fails with a hint to run `-pair`. `-l`
marks receivers that need pairing with `(not paired: …)`; receivers that accept
PIN-less sessions need none, and `-pair` says so instead of asking for a PIN (for
a PTP speaker it also prints why PTP timing failed, if it did).

A receiver with a password (on a Mac, **Require password** in the AirPlay
Receiver settings) asks for that password instead of a PIN, once. Go2TV checks it
with the receiver and saves it with the pairings; if the password changes, it
asks again.

On a Mac, the receiver first shows **"… would like to AirPlay to this Mac"**. It
appears on first use and again after about 15 minutes idle; seeks and the next
item normally reuse the open connection, so it does not return mid-cast. Go2TV
waits and prints `Accept the AirPlay request on <device>`. Click **Accept**
within about 15 seconds, or the cast fails as declined. In **System Settings →
General → AirDrop & Handoff**, set **Allow AirPlay for** to **Anyone on the same
network**.

Pairings are saved in `go2tv/airplay-pairings.json` under the user configuration
directory (`~/.config` on Linux, `~/Library/Application Support` on macOS,
`%AppData%` on Windows), readable only by you (mode 0600). The CLI, go2tv-lite, the
desktop GUI and the Web UI share this file, so one pairing works everywhere. It
holds private keys and receiver passwords in plain text; delete a record (or the
file) to forget a receiver.

Go2TV plays compatible files directly. That covers MP4/MOV/M4V with H.264 or
HEVC, AAC/AC-3/E-AC-3 audio, and MP3/FLAC/M4A audio files. Other containers
such as MKV are remuxed to HLS without re-encoding. Codecs AirPlay cannot play,
such as VP9, Opus or MPEG-4 Part 2, are transcoded. Remuxing, transcoding, images,
stdin input and subtitles need FFmpeg. `-s` subtitles are shown through an HLS
WebVTT track. `-burn-subtitles` burns them into the video, and bitmap subtitles
are always burned. A chosen `-a` audio track is remuxed without re-encoding the
video; its audio is converted only if AirPlay cannot play it. MP3/AAC
radio streams play directly; other station codecs are relayed as AAC with FFmpeg.
If the receiver silently refuses a file that FFmpeg can convert, Go2TV retries
once with a transcode.

HDR10 and HLG video stays HDR when it plays directly or is remuxed. A transcode
keeps HDR as 10-bit HEVC when an NVIDIA (NVENC) GPU is available; otherwise,
and whenever subtitles are shown as a WebVTT track or burned in, Go2TV
tone-maps it to SDR H.264 (FFmpeg's `zscale` filter gives correct colors;
without it colors look washed out). If the receiver does not start HDR
video, Go2TV retries once tone-mapped to SDR.

In the interactive screen, `p` pauses, `←`/`→` seek, `m` mutes and
`PgUp`/`PgDn` change the volume. go2tv-lite prints playback state changes and
exits when the media ends.

AirPlay 2 speakers (HomePod, AirPort Express 2, other AirPlay 2 speakers) play
audio only: Go2TV decodes the file, URL, torrent, radio station or stdin with
FFmpeg (required) and streams it to the speaker. Audio inside video containers
(an AAC-only MP4, say) plays; files with a video stream and images (GIF and
WebP included) are refused.
Pause, resume, seek and volume work; live streams cannot be seeked. Speakers
start, resume and seek about 2 seconds late: that is the buffer Go2TV keeps on
the speaker.

Speakers that only sync time with PTP (Sonos Era, Samsung speakers,
shairport-sync in AirPlay 2 mode) are timed with PTP: Go2TV tries NTP first,
and when the speaker refuses it, or asks for no NTP timing within a few
seconds, connects again with PTP; a speaker that then plays is remembered until
Go2TV quits. Apple speakers always use NTP. For PTP, Go2TV acts as the PTP
clock and needs UDP ports 319 and 320 (IPv4), which only one app on the
computer can use, and the speaker's replies on them (a cast fails with "did not
answer PTP timing" when a firewall drops them):

- Quit apps that hold them, such as shairport-sync's nqptp or OwnTone.
- Linux reserves ports below 1024 for root. Allow Go2TV with
  `sudo setcap cap_net_bind_service=+ep /path/to/go2tv` (redo after each
  update; not possible for the AppImage or Flatpak). The alternative,
  `sudo sysctl net.ipv4.ip_unprivileged_port_start=319`, lets every local
  program use ports 319 to 1023 (443 included), so prefer `setcap`. macOS and
  Windows need neither.
- The Android app does not support PTP speakers.

| Supported | Not supported |
| --- | --- |
| Apple TV (tvOS) | Legacy AirPlay 1-only receivers and speakers (RAOP) |
| Smart TVs with AirPlay 2 | PTP speakers on Android, or reached over IPv6 only |
| Macs with AirPlay Receiver (macOS 12+), with or without a password | Receivers limited to the current user or home members |
| AirPlay 2 speakers, audio only, with FFmpeg: NTP, or PTP (Sonos Era, Samsung, shairport-sync) with UDP 319/320 | Video streams and images on speakers |
| Local files, URLs, torrents, stdin, radio, Cast Desktop (desktop app) | RTMP to AirPlay |

Known AirPlay limitations:

- Receivers report no error for media they cannot play; they just never start
  (or stay paused). Go2TV gives up after about 20 seconds (a minute for media it
  transcodes) with "could not play", and retries once with a transcode, or
  tone-mapped to SDR for HDR video, when FFmpeg can convert the file; the retry
  transcodes, so it waits up to another minute. A local file FFmpeg cannot
  read fails at once with "not a playable media file".
- While a remuxed or transcoded stream is still being produced the receiver reports
  no duration, so Go2TV shows FFmpeg's. Seeking past the produced part restarts
  production at the new position (a short rebuffer, landing on the nearest keyframe).
- AirPlay has no mute flag: mute sets the receiver's lowest level, which stays
  after Go2TV stops. Go2TV reads the receiver's level once a cast plays, so a
  receiver left muted shows as muted; unmute restores the last level (50% if
  unknown). Apple receivers report mute as their lowest level, so that level
  shows as muted on them. Receivers that ignore volume get their volume buttons
  disabled.
- No title or artwork is shown on the receiver (radio song titles still show in Go2TV).
- Subtitles inside MP4 files (mov_text) are never shown; Go2TV needs FFmpeg to send
  subtitles as a WebVTT track.
- Discovery is IPv4 only. Live radio cannot be seeked.

### Web UI (Server Mode)

Run Go2TV as a web server to browse selected media folders and control casting from a
browser. The Web UI has separate device, playlist, and playback state from the desktop GUI.

Open **Torrent…** in the library to paste a magnet or upload a `.torrent` (up to
4 MiB). Choose a media file, click **Use file**, then **Play** to cast while it
downloads. Progress and **Cancel download** are shared across browsers. Cancel
stops torrent playback and removes its queue item and temporary cache. Loading
metadata leaves the current stream intact; choosing another torrent replaces it.
Server shutdown removes torrent caches. FFmpeg transcoding supports input seeks.

Switch the media browser to **Radio** to search Radio Browser stations by name or genre,
filter by country, or open **Favorites** and **Recent**. Press play on a station to cast
it; without a selected renderer, the station waits for **Play**. The player shows the
station logo, a **Live** badge, and the current track when the station announces it.
Stations play outside the playlist. **Transcode next load** re-encodes stations to AAC for
receivers that cannot play the original codec. Favorites and recent stations are shared
by every browser and saved in `go2tv/webui-radio.json` under the user configuration
directory, separately from the desktop GUI's favorites.

AirPlay receivers that need pairing ask for the receiver's PIN, or its AirPlay
password, in the browser before the first cast. Pairings are shared with the CLI and desktop GUI.

From the GUI, open **Settings → Remote Web Session…**, add media folders, choose local or
LAN access, and start the session.

For headless use, pass `-server` and at least one `-media-root`:

``` console
go2tv -server -media-root /path/to/Media
```

Use `-ffmpeg /path/to/ffmpeg` when FFmpeg is not available on `PATH`. CLI,
go2tv-lite, and the Web UI verify and use the supplied binary.

The default URL is `http://127.0.0.1:9666/`. Repeat `-media-root` to expose multiple
directories:

``` console
go2tv -server \
  -media-root /path/to/Movies \
  -media-root /path/to/Music \
  -media-root "/path/to/TV Shows"
```

For LAN access, set a non-loopback `-listen` address and allow each browser origin:

``` console
go2tv -server \
  -listen 0.0.0.0:9666 \
  -allowed-origin http://192.168.1.20:9666 \
  -media-root /path/to/Media
```

> LAN mode uses HTTP without TLS. Use it only on trusted networks.

### Subtitles

Desktop GUI **Automatic** subtitles prefer a matching sidecar: a subtitle file
next to the video with the same name (`.srt`, `.vtt`, `.ass`, then `.ssa`).
Without a sidecar, DLNA leaves embedded subtitles to the TV during direct playback; with transcoding, it burns the first supported local
embedded track. Chromecast selects the first supported embedded text track for
receiver captions, or the first supported text or bitmap track for burn-in.
DLNA serves sidecars and explicitly selected embedded text tracks as SRT without
transcoding. Unreadable automatic tracks never block playback.

**Automatic torrent subtitles** controls embedded torrent text subtitles.
External SRT/VTT/ASS/SSA captions use the Chromecast receiver during direct and
transcoded playback; transcoded seeks shift captions to the new stream start. Enable
**Playback → Burn Chromecast/AirPlay Subtitles (Compatibility Fallback)** for a compatibility fallback requiring
transcoding, including automatic embedded MKV/WebM torrent captions. Desktop GUI
and mobile offer the same fallback in **Settings → Playback** as **Burn Subtitles
(Chromecast/AirPlay)**. AirPlay shows text subtitles as a WebVTT track of an HLS
stream that Go2TV remuxes without re-encoding; subtitles inside MP4 files are not
displayed by AirPlay receivers. AirPlay shows automatic torrent captions only
when burning is on. DLNA burns selected
subtitles and automatic embedded torrent text subtitles during transcoding.
Embedded torrent burning renders captions in short windows as playback advances,
so startup does not require the entire track or video. The current caption window
and its timing lookahead still need verified torrent pieces; missing pieces can
delay playback. External subtitles take priority. Embedded torrent captions use
their original ASS/SSA styles, positioning, animation and attached fonts when
burned during transcoding. Local embedded ASS/SSA tracks are also burned directly
from their container, preserving attached fonts. External ASS/SSA files preserve
their styles and can use font files alongside the subtitle file. Receiver WebVTT
captions retain simplified formatting. Local bitmap subtitles (PGS, DVD, DVB,
XSub) require transcoding and are burned into the video; Chromecast also requires
the burn option. Bitmap captions cannot be served as SRT or WebVTT.
FFmpeg must include `overlay` and `scale2ref` for bitmap burn-in, and `subtitles`,
`overlay`, and `scale2ref` filters and PNG support for embedded torrent burn-in.

### RTMP Streaming (Chromecast only)

Select a Chromecast, enable **RTMP Server**, and click **Play**. Use the displayed URL in
OBS or other streaming software. Requires FFmpeg.

### Cast Desktop

Select a DLNA, Chromecast or AirPlay device, enable **Cast Desktop**, and click **Cast**.
Requires FFmpeg and is not supported on audio-only devices. Over AirPlay this is a
live stream, not Apple's screen mirroring, so it lags the screen by a few seconds.

---

## Supported File Types (GUI)

mp4, avi, mkv, mpeg, mov, webm, m4v, mpv, mp3, flac, wav, jpg, jpeg, png

The CLI accepts any file type.

---

## Companion Project: mcp-beam MCP Server (Powered by Go2TV)

[mcp-beam](https://go2tv.app/mcp-beam/) is a companion MCP server (stdio transport) built on top of Go2TV core packages.

It lets MCP clients discover Chromecast and DLNA/UPnP devices, cast local files or remote
URLs, and stop playback. For direct control, use the Go2TV GUI or CLI.

---

## Troubleshooting

### Device not listed

- Put the computer and the TV/Chromecast on the same network. Guest Wi-Fi, separate
  2.4/5 GHz networks on some routers, and different subnets block discovery.
- Disconnect from any VPN; it can route discovery traffic away from your local network.
- Turn the TV fully on and check that its DLNA/media-sharing setting is enabled
  (the name varies by brand).
- Allow Go2TV through your firewall (see below).
- `go2tv -l` keeps scanning; give slow devices a few seconds to appear.
- AirPlay: only AirPlay 2 receivers and speakers are listed (see [AirPlay](#airplay)). On a Mac, turn on
  **AirPlay Receiver** and allow AirPlay for **Anyone on the same network**.
- Behind an SSDP relay/proxy, using a renderer with several network addresses, or on a
  network with public IP addresses? By default Go2TV only fetches DLNA device descriptions
  from private-network addresses (`10.x`, `172.16–31.x`, `192.168.x`, `169.254.x`,
  `100.64–127.x`) that answered discovery themselves; `go2tv -l` reports how many it
  ignored on exit. Enable **Relaxed Device Discovery** in Settings, or pass
  `-relaxed-discovery` (`-l` and `-server`). Any device on your network can then make
  Go2TV contact other addresses, so leave it off unless a device is missing. `-t` with
  the device URL always works.

### Device listed but playback fails

- Try again with **Transcode** enabled (`-tc` in the CLI). It requires FFmpeg.
- Check the firewall's TCP port range below; the TV fetches media from your computer.
- AirPlay: an unsupported file shows no error on the receiver. Go2TV reports
  "could not play" after about 20 seconds (a minute when transcoding); cast
  again with `-tc`. A Mac must
  accept the AirPlay request each time it asks.

### Firewall Configuration

If you're behind a firewall, allow inbound traffic from devices on your local network:

- `3339-3438/udp` for DLNA/UPnP device discovery
- `3500-4499/tcp` for the local HTTP media server used by DLNA, Chromecast and AirPlay playback
- UDP from AirPlay receivers to random local ports: their clock sync requests, and for speakers their requests to resend lost audio
- `319-320/udp` from PTP speakers (Sonos Era, Samsung, shairport-sync): their PTP clock messages
- UDP *from* source port `5353` (mDNS replies for Chromecast and AirPlay discovery; they arrive on a random local port, so opening port 5353 itself does not help), e.g. `sudo ufw allow proto udp from 192.168.0.0/16 port 5353` or nftables `ip saddr 192.168.0.0/16 udp sport 5353 accept`. Windows and macOS firewalls usually let these replies through already

---

## Notes

**Discovery security**

Before you pick a device, Go2TV only contacts addresses that discovery replies point to:
literal IPv4 addresses (no DNS), never loopback or cloud metadata addresses, and in
the default strict mode only private addresses that answered themselves. Remaining
risks: a LAN device that can forge network packets can still make Go2TV send blind
requests to private addresses your computer can reach (other VLANs, VPN or container
networks); with **Relaxed Device Discovery** on, any LAN device can do so without
forging, also to public addresses that answered themselves; and Chromecast (mDNS)
discovery still makes TCP connection checks to the addresses it is told about.
AirPlay (mDNS) discovery makes no connection checks; Go2TV contacts an AirPlay
receiver only when you pair or cast. IPv6 description URLs are not used.

**Chromecast receiver**

Go2TV uses a custom Chromecast receiver hosted at https://cast-receiver.go2tv.app/. It is not part of this open-source repository and is not currently published. It renders external WebVTT captions and progressive embedded text captions from MKV/WebM torrents, alongside Go2TV branding.

---

## Building from Source

Android builds compile pinned FFmpeg/x264 sources, shared with CI; see
[Android build instructions](BUILDING.md#android-builds).

**Requirements**:

- Go 1.27 or later
- A C compiler and the GUI toolkit headers:
  - **Debian/Ubuntu**: `sudo apt install gcc pkg-config xorg-dev libwayland-dev libxkbcommon-dev libegl-dev libpipewire-0.3-dev`
  - **macOS**: `xcode-select --install`
  - **Windows**: MSYS2 UCRT64 with `mingw-w64-ucrt-x86_64-gcc`, `mingw-w64-ucrt-x86_64-cppwinrt`, and `mingw-w64-ucrt-x86_64-pkg-config`

``` console
git clone https://github.com/alexballas/go2tv
cd go2tv
make build
```

The binary is written to `build/go2tv`. AppImage, Android, and Docker builds are
covered in [BUILDING.md](BUILDING.md).

To try the AirPlay speaker path without a speaker, set `GO2TV_AIRPLAY_FORCE_AUDIO=1`:
every AirPlay receiver (a Mac, say) is then listed and cast to as a speaker.
`go run ./cmd/airplay-cast -addr HOST -transient -audio play FILE` does the same
for one file.

---

## Author

Alexandros Ballas <alex@ballas.org>

## License

MIT

Artifacts that bundle FFmpeg inherit the bundled FFmpeg build's license obligations. Source-built Android APKs and default bundled AppImages use GPL FFmpeg builds. Local Android builds and CI use the same pinned FFmpeg/x264 sources.

Android subtitle rendering is based in part on the work of the FreeType Team.
Portions of this software are copyright © 2026 The FreeType Project
(https://freetype.org). All rights reserved.
