# BatchCapture

Records a queue of web videos to MP4 on Windows. Paste your links, press Record, and leave it running.

## Two ways to record

- **Find videos:** detects every embedded Vimeo player on each page. Tick the ones you want and it records them in order.
- **Coordinates:** for pages where that don't have Vimeo. Set the video area once, and it records one video per link.

## Good to know

- Each video needs its own player on the page to be detected.
- Recording happens in real time: an hour of video takes an hour.
- Copy-protected videos can't be recorded.
- Only record videos you have permission to copy.
- Project was made for internal use, make sure that you have permission to screen capture the content.

## Install

Requires Windows and Microsoft Edge.

1. Download `BatchCapture.exe` from the **Releases** page.
2. Get FFmpeg, either way:
   - Run `winget install --id Gyan.FFmpeg.Essentials` in PowerShell, or
   - [Download a Windows build](https://ffmpeg.org/download.html) and put `ffmpeg.exe` next to `BatchCapture.exe`.
3. Open `BatchCapture.exe`. Windows may warn about an unknown publisher because the app isn't signed.


## Build it yourself

Install [Go](https://go.dev/dl) (version in `go.mod` or newer), then run this in the project folder:

```
go build -trimpath -ldflags "-s -w -H windowsgui" -o BatchCapture.exe .
```

## FFmpeg

BatchCapture uses [FFmpeg](https://ffmpeg.org) to save MP4 files. It's a separate project and isn't included.
