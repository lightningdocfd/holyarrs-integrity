# Integrity Check

A [HolyArrs](https://github.com/HolyArrs/HolyArrs) plugin that finds damaged video files. It reads their structure without decoding pictures. It never changes or deletes a media file.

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
- A cleanly cut MKV missing less than 10 seconds or 2% of its length.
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

It checks new and changed files every 6 hours. Damaged files show on the Home widget, in an alert, and in `report.txt` in the plugin's data folder.

## Build and try it

```bash
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o plugin .
```

Copy `plugin` and `holyarrs-plugin.json` into `<config>/plugins/_dev/integrity/`, turn on developer mode and choose **Install from folder**.

`./plugin file...` checks files from the command line and prints one JSON result per line.

MKV parsing uses [mkvgo](https://github.com/gravity-zero/mkvgo) (MIT).
