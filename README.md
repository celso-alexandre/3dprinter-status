# 3dprinter-status

A small status page and API for Anycubic printers that stay on the Anycubic cloud, and for Bambu Lab printers on your network. **LAN Mode stays off, and the phone apps keep working.** It never starts, pauses or stops a print.

Shows idle, preparing, printing (percent, layer, time left), paused, error and offline. The page is in Portuguese. One Go program, nothing else to install. It is built with a pure Go SQLite, [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite), and, for RTSP cameras, [gortsplib](https://github.com/bluenviron/gortsplib) and [pion/webrtc](https://github.com/pion/webrtc).

> **Unofficial.** Anycubic has no public API. This uses the same cloud requests as their slicer, including the fixed client id and signing values every copy of it carries. Anycubic can change or block this at any time, and it may be against their terms. Not affiliated with Anycubic.

Read correctly from four real Kobra X. How errors look while they happen is not confirmed yet.

## Use

```sh
go install github.com/celso-alexandre/3dprinter-status@latest
3dprinter-status
```

Open http://127.0.0.1:8377/printers and follow the sign-in steps. You sign in on Anycubic's own page; this program never sees your password. A sign-in lasts about 90 days, and may end the slicer's session on the same account.

## Bambu Lab

Made for the A1 mini, A1 and P1 series, and read straight from the printer over your network, not from Bambu's cloud. On the computer itself, choose "Adicionar Bambu Lab" and type the IP address and access code shown on the printer's screen, under network settings. No Anycubic account is needed. Give the printer a fixed IP address.

- **Status, alerts and history** work as for the others. `brand` is `bambu`, and `reason` is Bambu's own code, such as `0700-8011`
- **Camera**: separate pictures, not smooth video, for the same computers as below
- **Files**: see below

The access code is encrypted like the camera addresses. The printer's certificate is remembered when you add it, and another device at that address is refused. The program needs to reach the printer on TCP ports 8883 (status), 6000 (camera), and 990 and the high ports the printer picks (files). X1 and H2 cameras are not supported.

## Files on the printers

"Arquivos" shows what is in a printer's own memory, Anycubic or Bambu Lab, and deletes print files and videos, one by one or all at once. It works on this computer and on those named with `-camera-for`. Only files the printer itself lists can be deleted, and only while it is on and free. No printer tells how big its memory is: type the size once to see how full it is. A USB stick in an Anycubic printer is not shown.

Anycubic printers answer over a message channel that needs the certificate every copy of Anycubic's slicer carries. It is not part of this program. Put their authority, the client certificate and its key, as PEM, in one file, `~/.config/anycubic-status/anycubic-channel.pem`. The program connects only while listing or deleting. Anycubic allows one connection per account there, so an open slicer loses its live status for a moment.

## Docker

```sh
mkdir -p -m 700 ~/.config/anycubic-status
cp .env.example .env   # set your user id, and sharing if you want it
docker compose up -d --build
```

With rootless podman, use `podman-compose`, set `PRINTERS_USER=0:0`, and run `systemctl --user enable podman-restart` and `loginctl enable-linger` so it starts with the computer.

It uses the host's network, so it needs Linux, and port 8377 must be free. Sign-in, history and cameras stay in `~/.config/anycubic-status`, outside the container. To move to another computer, stop the program first, then copy that whole folder, `key` included. Never run two copies on the same sign-in.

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

It is a SQLite file, `~/.config/anycubic-status/history.db`, mode 0600, with the tables `printer`, `period` and `job`, plus `camera` for the RTSP cameras, `bambu` for the Bambu Lab printers and `session` for the sign-in. No history is ever deleted from it.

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

Anyone on that network can then read printer names, file names, progress and history. The shared address is read-only, except for the computers named with `-camera-for`, which can delete files from the printers: signing in and adding printers work only on the computer itself. Never open it to the internet.

## Install as an app

The page can be installed from the browser. Browsers offer this only on `127.0.0.1`, over HTTPS, or at an address they are told to trust (see Camera); over plain HTTP, phones can still add a shortcut to the home screen.

## Camera

On the computer itself, printers that are on have a play button. It plays the camera in place of the drawing, larger, or full screen, one printer or all at once, through Anycubic's cloud and Agora, the video service Anycubic uses, until you stop it. It pauses when the page has been hidden for 5 minutes and comes back with it. Anycubic lets only one viewer watch each printer at a time: opening the camera on another computer, or possibly in Anycubic's app or slicer, stops it here. The shared address does not offer it, except to the computers you name:

```sh
3dprinter-status -share 192.0.2.10:8377 -camera-for 192.0.2.20,192.0.2.21
```

Browsers play the camera, and show notifications, only on `127.0.0.1` or over HTTPS. Those computers can open the shared address itself if Chrome is told to trust it, with this policy in `/etc/opt/chrome/policies/managed/printers.json`:

```json
{ "OverrideSecurityRestrictionsOnInsecureOrigin": ["http://192.0.2.10:8377"] }
```

Or they can open `http://127.0.0.1:8377/printers` through a port forward to the shared address. Give them fixed IP addresses; whoever has such an address can open the cameras.

Agora's player (`web/agora.js`, unmodified) runs in a sandboxed frame that cannot reach the page, the API or the session.

## Other cameras (RTSP)

Most network cameras can show your printers from another angle. On the computer itself, choose "Adicionar câmera", give it a name and its RTSP address, and show it either as a general camera or under one printer. Up to 16.

Browsers cannot play RTSP, so this program reads the camera and passes the same video on over WebRTC, without converting it. Each camera is read once, however many people watch, and only while someone does, plus one minute. There is no sound. A viewer that falls behind skips frames instead of lagging, and a camera that was playing and stops is tried again every 10 seconds. Each browser remembers which cameras were open.

In the camera's own settings:

- Choose **H.264**. H.265 is not supported; the second stream of an H.265 camera often is H.264
- Set the key frame (I-frame) interval to 1 second: the picture can only start on a key frame
- Turn B-frames off, if it has them

The same computers can watch as for the printer cameras: this one, and those named with `-camera-for`. Only this one can add, change or remove them. The program reaches the camera over TCP, usually port 554. The video leaves on UDP port 8377, or the port given to `-share`; the computers named with `-camera-for` must reach that port directly, since a TCP port forward does not carry it.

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
