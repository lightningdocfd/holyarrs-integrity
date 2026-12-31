<div align="center">

<img src="icon.svg" alt="" width="88">

# Integrity Check

**Find broken video files before movie night does.**

A [HolyArrs](https://github.com/HolyArrs/HolyArrs) plugin that spots damaged downloads and copies, so you know what to get again.

[![CI](https://github.com/lightningdocfd/holyarrs-integrity/actions/workflows/ci.yml/badge.svg)](https://github.com/lightningdocfd/holyarrs-integrity/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/lightningdocfd/holyarrs-integrity)](https://github.com/lightningdocfd/holyarrs-integrity/releases)
![HolyArrs 1.4.16+](https://img.shields.io/badge/HolyArrs-1.4.16%2B-555)
[![MIT](https://img.shields.io/badge/licence-MIT-blue)](LICENSE)

<img src="docs/damaged-files.png" alt="The Damaged files page: two cut-short files, one with replacement releases to choose from" width="600">

<sub>The plugin's own page, run on test files. The titles and releases are invented.</sub>

</div>

- 🔍 **Checks** every video in the folders you approve, then new and changed files every 6 hours
- 🔔 **Tells you** on a Home widget, in an alert and in `report.txt`
- 🔁 **Replaces** a file only when you pick a release and confirm
- 🛡️ **Stops** damaged downloads before import, if you turn that on

The plugin itself never changes, moves or deletes a media file. It reads each file's structure and does not decode pictures, so [some damage gets through](#limits).

## How it works

![Check, notify, replace by hand, confirm](docs/workflow.svg)

The first pass reads your whole library and can take hours. When you replace a file, HolyArrs moves the old one to its holding folder, unless you set it to delete replaced files at once. You can also replace it in HolyArrs, Sonarr or Radarr. To get alerts, turn on a HolyArrs alert that takes plugin messages.

![The Home widget and an alert](docs/widget-and-alert.svg)

Each newly damaged file is alerted once. One found before alerts were on, or while an alert service was down, is not sent again but stays on the widget.

<details>
<summary>Example <code>report.txt</code></summary>

![An example report.txt](docs/report.svg)

</details>

## Install

Needs HolyArrs 1.4.16 or newer on Linux (the Docker image counts).

1. From [Releases](https://github.com/lightningdocfd/holyarrs-integrity/releases), download the zip for your CPU: `amd64`, `arm64` or `armv7`.
2. Unzip it into `<config>/plugins/_dev/integrity/`.
3. In HolyArrs, open Plugins, turn on developer mode and choose **Install from folder**.
4. Approve the `movies` folder (and `tv` if you like): the same folders HolyArrs uses as libraries. Approve the permissions; HolyArrs warns about **Can stop imports**.

To update, replace the files and choose **Reload**. A release that changes the checks reads every file again, starting with the ones last judged damaged.

## Settings

| Setting | Default | |
|---|---|---|
| Home widget detail | short | `short` is one line per file, such as `Film.mkv: cut short`. `full` adds every technical reason. The page and `report.txt` always have the full text. |
| Files checked at once | 2 | 1 to 8. |
| Hours it may run | all | For example `1-7`, in the time zone HolyArrs runs in (its `TZ`, or UTC when that is not set). |
| Check downloads | off | Check finished downloads before import. |
| Rejections per title | 3 | Then damaged downloads wait in Review. 0 never rejects. A show's rejections count for 30 days. |

## What it finds

- Files that are cut off, including MKVs cut cleanly between two blocks
- Holes and overwritten stretches
- Video frames whose internal sizes do not add up
- Video files with no recognised video header

**Containers:** MKV, WebM, MP4 (also fragmented), MOV, AVI, IVF, raw H.264 and HEVC.

**Frames checked:** H.264, HEVC, AV1, VP8, VP9, MPEG-1, MPEG-2, MPEG-4 (XviD, DivX), H.263, VC-1, Motion JPEG, ProRes, DV and DNxHD (frame header only). For WMV and old Microsoft MPEG-4, only blank frames are found. One or two frames that merely look odd are noted, not called damaged (in ProRes, one is enough).

<a id="limits"></a>
<details>
<summary><b>What it misses</b></summary>

- Damaged picture data where the file's layout is intact. Only decoding finds that.
- A cleanly cut MKV that states no overall size, when less than 10 seconds or 2% of its length is missing.
- Holes inside audio, or inside video in codecs whose frames are not checked.
- Overwritten data that stays inside one frame, for most codecs.
- Zero-filled holes inside one VP8, VP9 or AV1 frame are only noted, because the format allows them.
- In raw streams, a cut-off end and most overwritten stretches. Zero-filled holes are found.
- A fragmented MP4 cut exactly between two fragments, unless it declares its length. A blank tail starting there is only noted.

</details>

<details>
<summary><b>Checking downloads before import</b> (off by default)</summary>

Off until you turn on **Check downloads** and give the plugin your `downloads` folder. That folder is never part of the library scan. HolyArrs shows the warning **Can stop imports** for this permission.

- While a download is being checked it shows as **Processing**. One download is checked at a time, whatever the allowed hours.
- A damaged video turns the download down and HolyArrs searches again. After 3 rejections (a setting) of the same title, the next damaged one waits in Review. A clean download of a movie starts its count again; for a show, a clean copy of an episode takes back that episode's rejections, matched by `S01E02`, `1x02` or an air date in the file name. A file of several episodes is taken back once each has had a clean copy. Every show rejection lapses after 30 days.
- A video that looks damaged but changed in the last 10 minutes may still be copying, so it is checked again before it is turned down.
- A file that cannot be judged or read is never a reason to reject. Neither is a download with no video in an approved folder.
- HolyArrs names at most 100 files of a download, subtitles included. The rest of a bigger one is not checked before import, but the next scan of your library checks it.
- After a restart, an unfinished check starts again when HolyArrs next asks.

</details>

<details>
<summary><b>The Damaged files page</b></summary>

Lists the damaged files of the last scan, without any replaced since under the same name. Nothing happens until you press.

1. **Find a new copy** finds the title and searches, without grabbing anything.
2. It offers up to 3 releases that were refused for nothing but your copy already being good enough, most seeders first. Releases HolyArrs scores below zero are left out. Check the name before you confirm: a release can score less than your copy or lack one of its languages. Releases you turned down before, for any episode, are left out. One with the same name as the damaged copy comes last and is labelled. When there are none, it says how many others HolyArrs lists, such as ones of the same quality.
3. **Use this one**, then **Replace the damaged file with this**, sends it to your downloader.

It offers nothing for a file that matches no title, holds several episodes, or already has a download running. The person pressing needs the right to manage the Library.

Approve the same folders HolyArrs uses as Library folders. If the movies folder sits above the movie library, films cannot be replaced; the plugin checks this and warns on the widget and the page.

Before offering or sending a replacement, the page compares HolyArrs' record of the file with the size and time the plugin judged, so a file that has changed since is left alone.

</details>

<details>
<summary><b>Folders and permissions</b></summary>

- Folders: `movies` (and optionally `tv` and `downloads`), read only.
- Permissions:
  - `pages.home-widget`, `alerts.webhooks.send`: the Home widget and messages.
  - `sources.import-check`: answer the check before import (**Can stop imports**).
  - `pages.add`: the Damaged files page.
  - `library.read`, `library.change`, `downloads.releases.change`: used by that page's buttons to find the title, search and choose a release.
- Websites: none.

</details>

<details>
<summary><b>Unreadable files, full disks and missing folders</b></summary>

A file in another format under a video name (for example a transport stream named `.mp4`) is listed as not judged. A file that cannot be read, for example on a dropped network share, is not called damaged.

Videos that are links (symlinks) are skipped, because a plugin can only read the folders you approve. The HolyArrs log names each one.

If the plugin cannot save its results, for example on a full disk, it keeps checking, says so on the widget and tries to save again every 10 minutes. Alerts wait until it can.

If the stored results (`results.jsonl`) cannot be read, for example because of its owner, its mode or a bad sector, alerts wait too. After 6 failed tries at least 10 minutes apart, about an hour, the plugin renames the file to `results.unreadable.jsonl` (with a number if that name is taken), starts a new one and says so on the widget until it restarts. The old file is not deleted. If it cannot be renamed either, alerts keep waiting and the widget says so. A restart starts the count again.

While the data folder is missing, nothing is saved, no try is counted and the widget says so. The plugin also remembers what it has alerted about while it runs, so a folder that drops away does not repeat alerts. If a disk is mounted over an empty mount point while the plugin runs, the stored results on it are read before anything is saved over them. A restart on an empty mount point looks like a first run until then.

</details>

<details>
<summary><b>Build from source</b></summary>

```bash
go test ./...   # the page test also needs node
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o plugin .
```

Copy `plugin` and `holyarrs-plugin.json` into `<config>/plugins/_dev/integrity/`, turn on developer mode and choose **Install from folder**.

`./plugin file...` checks files from the command line and prints one JSON result per line.

</details>

---

MKV parsing uses [mkvgo](https://github.com/gravity-zero/mkvgo). The import check and the Damaged files page adapt code from [holyarrs-music-checks](https://github.com/futureaeons/holyarrs-music-checks). Both are MIT; their notices are in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md), which any copy of the built plugin should carry.
