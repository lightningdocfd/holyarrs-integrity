# Integrity Check

A [HolyArrs](https://github.com/HolyArrs/HolyArrs) plugin that finds damaged video files, so you know which ones to download again.

A download or copy can end early or lose part of a file, and the library still lists it as present. You usually find out halfway through watching. This plugin reads the structure of every video in the folders you approve and tells you which files are broken. It does not decode pictures, and it never changes, moves or deletes a media file.

![Check, notify, replace by hand, confirm](docs/workflow.svg)

## How it fits your workflow

1. **It checks.** On first start it reads your whole library, then new and changed files every 6 hours. The first pass can take hours.
2. **It tells you.** Damaged files appear on a Home widget and in `report.txt`. An alert lists newly found ones. To get alerts, turn on a HolyArrs alert that takes plugin messages.
3. **You replace the file.** In HolyArrs, Sonarr or Radarr, remove the damaged file (keep a recycle bin turned on) and search for a new copy. Removing it first matters: an app that still counts the file as present may skip a copy of the same quality. If the new copy is damaged too, pick a different release.
4. **It confirms.** The next pass checks the new file. Once the damaged one is gone, it leaves the widget and report.

![The Home widget and an alert](docs/widget-and-alert.svg)

![An example report.txt](docs/report.svg)

Alerts are sent once for each newly damaged file. A file found before you turned alerts on is not sent again, but it stays on the widget.

### Automatic replacement (not built)

Today step 3 is always yours. A later version could offer to start the search for you, as an option that is off until you turn it on. It is an idea, not a promise or a date.

## Install

Needs HolyArrs 1.3.0 or newer on Linux (the Docker image counts).

1. From [Releases](https://github.com/lightningdocfd/holyarrs-integrity/releases), download the zip for your CPU: `amd64`, `arm64` or `armv7`.
2. Unzip it into `<config>/plugins/_dev/integrity/`.
3. In HolyArrs, open Plugins, turn on developer mode and choose **Install from folder**.
4. Approve the `movies` folder (and `tv` if you like), the Home widget and Alerts.

To update, replace the files and choose **Reload**. A release that changes the rules checks every file again.

## What it finds

- Files that are cut off, including MKVs cut cleanly between two blocks.
- Holes and overwritten stretches.
- Video frames whose internal sizes do not add up.
- Video files with no recognised video header.

Formats: MKV, WebM, MP4, MOV, AVI, IVF and raw H.264 or HEVC. Fragmented MP4 is included.

Frames are checked for H.264, HEVC, AV1, VP8, VP9, MPEG-1, MPEG-2, MPEG-4 (XviD, DivX), H.263, VC-1, Motion JPEG, ProRes, DV and DNxHD. For DNxHD only the frame header is checked. For WMV and old Microsoft MPEG-4, only blank frames are found.

One or two frames that merely look odd are noted, not called damaged.

## What it misses

- Damaged picture data where the file's layout is intact. Only decoding finds that.
- A cleanly cut MKV that states no overall size, when less than 10 seconds or 2% of its length is missing.
- Holes inside audio, or inside video in codecs whose frames are not checked.
- Overwritten data that stays inside one frame, for most codecs.
- Zero-filled holes inside one VP8, VP9 or AV1 frame are only noted, because the format allows them.
- In raw streams, a cut-off end and most overwritten stretches. Zero-filled holes are found.
- A fragmented MP4 cut exactly between two fragments, unless it declares its length. A blank tail starting there is only noted.

A file in another format under a video name (for example a transport stream named `.mp4`) is listed as not judged. A file that cannot be read, for example on a dropped network share, is not called damaged.

## Settings and access

| Setting | Default | |
|---|---|---|
| Files checked at once | 2 | 1 to 8. |
| Hours it may run | all | For example `1-7`, server time. |

- Folders: `movies` (and optionally `tv`), read only.
- Permissions: add a Home widget, and send messages through your Alerts that take plugin messages.
- Websites: none.

## Build from source

```bash
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o plugin .
```

Copy `plugin` and `holyarrs-plugin.json` into `<config>/plugins/_dev/integrity/`, turn on developer mode and choose **Install from folder**.

`./plugin file...` checks files from the command line and prints one JSON result per line.

MKV parsing uses [mkvgo](https://github.com/gravity-zero/mkvgo) (MIT).
