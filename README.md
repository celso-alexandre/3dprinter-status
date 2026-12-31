# 3dprinter-status

A small, read-only status page and API for Anycubic printers that stay on the Anycubic cloud. **LAN Mode stays off, and the phone app keeps working.**

Shows idle, preparing, printing (percent, layer, time left), paused, error and offline. The page is in Portuguese. One Go program; the only dependency is a pure Go SQLite, [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite).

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

It is a SQLite file, `~/.config/anycubic-status/history.db`, mode 0600, with the tables `printer`, `period` and `job`. Nothing is ever deleted from it.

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

On the computer itself, printers that are on have a play button. It plays the camera in place of the drawing, larger, or full screen, one printer or all at once, through Anycubic's cloud and Agora, the video service Anycubic uses, until you stop it. It pauses when the page has been hidden for 5 minutes and comes back with it. The shared address does not offer it, except to one computer you name:

```sh
3dprinter-status -share 192.0.2.10:8377 -camera-for 192.0.2.20
```

That computer must open the page as `http://127.0.0.1:8377/printers`, through a port forward to the shared address: browsers play the camera only there or over HTTPS. Give it a fixed IP address; whoever has that address can open the cameras.

Agora's player (`web/agora.js`, unmodified) runs in a sandboxed frame that cannot reach the page, the API or the session.

## Security

- No code to print, pause, stop or change anything. The only command it can send opens the camera
- The session is kept in `~/.config/anycubic-status/session.json`, mode 0600, and never logged. It can control the printers, so treat it as a password
- The program talks only to `cloud-universe.anycubic.com`; the browser also talks to Agora while a camera is open

## Credits

The sign-in and request facts come from [kobracontrol](https://github.com/bloodf/kobracontrol) and [anycubic-cloud-client](https://github.com/Nino6689/anycubic-cloud-client).

License: GPL-3.0. The Barlow font in `web/font` is under the SIL Open Font License.
