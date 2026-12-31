# 3dprinter-status

A small, read-only status page and API for Anycubic printers that stay on the Anycubic cloud. **LAN Mode stays off, and the phone app keeps working.**

Shows idle, preparing, printing (percent, layer, time left), paused, error and offline. The page is in Portuguese. One Go program, nothing else to install. It is built with a pure Go SQLite, [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite), and, for RTSP cameras, [gortsplib](https://github.com/bluenviron/gortsplib) and [pion/webrtc](https://github.com/pion/webrtc).

> **Unofficial.** Anycubic has no public API. This uses the same cloud requests as their slicer, including the fixed client id and signing values every copy of it carries. Anycubic can change or block this at any time, and it may be against their terms. Not affiliated with Anycubic.

Read correctly from four real Kobra X. How errors look while they happen is not confirmed yet.

## Use

```sh
go install github.com/celso-alexandre/3dprinter-status@latest
3dprinter-status
```

Open http://127.0.0.1:8377/printers and follow the sign-in steps. You sign in on Anycubic's own page; this program never sees your password. A sign-in lasts about 90 days, and may end the slicer's session on the same account.

## API

`GET /api/printers`

```json
{
  "signed_in": true,
  "read_at": 1790000000,
  "printers": [
    {
      "printer": "Kobra X",
      "model": 20030,
      "state": "printing",
      "file": "benchy.gcode",
      "percent": 43,
      "minutes_left": 97,
      "layer": 88,
      "layers": 205,
      "raw": { "device_status": 1, "is_printing": 2, "print_status": 1, "pause": 0, "job_state": "printing" }
    }
  ]
}
```

- `state`: `offline`, `idle`, `preparing`, `printing`, `paused`, `error`, `busy` (working, no cloud job) or `unclear`
- `outcome`: how the last job ended: `finished`, `stopped` or `failed`
- `reason`, `reason_id`: what the cloud says about an error
- `alerts`: errors, pauses longer than 2 minutes, finished and failed prints of the last 48 hours, oldest first, kept in memory. Cancelled prints are not listed. `solved` is set once the printer moves on: an error or pause ends, or another print starts after a finished or failed one. Losing the connection does not count. The page and its pop-ups show each one until it is solved or closed on that device
- `failure`: set when the last read failed; `printers` then holds the older reading from `read_at`

Poll as often as you like: Anycubic is asked about every 30 seconds, day and night, however many clients there are.

## History

Every state change is recorded, with its reason, from the first run on. The page at `/history` shows, per printer, how long it printed, how long it stood in error, how many errors and why, and how prints ended.

- `GET /api/history?days=30`: totals per printer: `seconds` in each state, `errors`, `causes` and `prints`
- `GET /api/changes?days=30`: every period, oldest first: printer, state, start, end, file and reason

Times are exact to about 30 seconds. When this program or the cloud does not answer for more than 3 minutes, that time is left out, not guessed. An error that survives a lost connection or a restart counts once.

It is a SQLite file, `~/.config/anycubic-status/history.db`, mode 0600, with the tables `printer`, `period` and `job`, plus `camera` for the RTSP cameras and `session` for the sign-in. No history is ever deleted from it.

## Claude and other MCP clients

`/mcp` is a read-only MCP server with two tools, `printers_status` and `printers_history`:

```sh
claude mcp add --transport http --scope user printers http://127.0.0.1:8377/mcp
```

## Sharing on your network

It listens on `127.0.0.1` only. To share the page, the API and the MCP server, add an address of this computer:

```sh
3dprinter-status -share 192.0.2.10:8377
```

Anyone on that network can then read printer names, file names, progress and history. The shared address is read-only: signing in works only on the computer itself. Never open it to the internet.

## Install as an app

The page can be installed from the browser. Browsers offer this only on `127.0.0.1` or over HTTPS; over plain HTTP, phones can still add a shortcut to the home screen.

## Camera

On the computer itself, printers that are on have a play button. It plays the camera in place of the drawing, larger, or full screen, one printer or all at once, through Anycubic's cloud and Agora, the video service Anycubic uses, until you stop it. It pauses when the page has been hidden for 5 minutes and comes back with it. Anycubic lets only one viewer watch each printer at a time: opening the camera on another computer, or possibly in Anycubic's app or slicer, stops it here. The shared address does not offer it, except to one computer you name:

```sh
3dprinter-status -share 192.0.2.10:8377 -camera-for 192.0.2.20
```

That computer must open the page as `http://127.0.0.1:8377/printers`, through a port forward to the shared address: browsers play the camera only there or over HTTPS. Give it a fixed IP address; whoever has that address can open the cameras.

Agora's player (`web/agora.js`, unmodified) runs in a sandboxed frame that cannot reach the page, the API or the session.

## Other cameras (RTSP)

Most network cameras can show your printers from another angle. On the computer itself, choose "Adicionar câmera", give it a name and its RTSP address, and show it either as a general camera or under one printer. Up to 16.

Browsers cannot play RTSP, so this program reads the camera and passes the same video on over WebRTC, without converting it. Each camera is read once, however many people watch, and only while someone does, plus one minute. There is no sound. A viewer that falls behind skips frames instead of lagging, and a camera that was playing and stops is tried again every 10 seconds. Each browser remembers which cameras were open.

In the camera's own settings:

- Choose **H.264**. H.265 is not supported; the second stream of an H.265 camera often is H.264
- Set the key frame (I-frame) interval to 1 second: the picture can only start on a key frame
- Turn B-frames off, if it has them

The same computers can watch as for the printer cameras: this one, and the one named with `-camera-for`. Only this one can add, change or remove them. The program reaches the camera over TCP, usually port 554. The video leaves on UDP port 8377, or the port given to `-share`; the computer named with `-camera-for` must reach that port directly, since a TCP port forward does not carry it.

- `POST /api/cameras`: add or change one: `name`, `address`, `printer` (0 for none) and, to change, `id`
- `DELETE /api/cameras/{id}`
- `POST /api/cameras/{id}/watch`: takes a WebRTC `offer`, gives the `answer`

## Security

- No code to print, pause, stop or change anything. The only command it can send opens the camera
- The Anycubic session and the RTSP addresses, with their passwords, are kept in the same SQLite file as the history, encrypted with AES-256-GCM. They are never logged or sent to a page. The session can control the printers
- The random key is in `~/.config/anycubic-status/key`, mode 0600, made on the first run. A copy of the database alone gives nothing away, but whoever has both files can read everything: keep them apart in backups. Without the key, sign in and type the camera addresses again
- A `session.json` from an older version is moved into the database and deleted on the first run
- The program talks only to `cloud-universe.anycubic.com` and the RTSP cameras you add; the browser also talks to Agora while a camera is open

## Credits

The sign-in and request facts come from [kobracontrol](https://github.com/bloodf/kobracontrol) and [anycubic-cloud-client](https://github.com/Nino6689/anycubic-cloud-client).

License: GPL-3.0. The Barlow font in `web/font` is under the SIL Open Font License.
