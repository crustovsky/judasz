# Judasz

Judasz is Polish for a door peephole. Use `judasz` for the repo, binary, image, container and tailnet hostname.

Web app for one Reolink E1 Zoom: live video, pan/tilt/zoom, Telegram motion alerts with a snapshot, an optional AI check of that snapshot, and a clip of every motion event. Replaces the Reolink app. Used from a phone and a desktop.

Status: runs against the real camera. Some things are still unconfirmed, see the list at the end.

`README.md` is for people who want to run it. This file is for working on it: the rules, the facts learned about the camera and go2rtc, and what is verified.

## Principles

- Less is more. Prefer the smaller solution, the standard library and readable code.
- Ask before adding a dependency. Expected ones: `tsnet` only.
- One camera, one page, simple rules. No accounts, database, detection zones or timeline. A second or third camera may come later; do not build for it now.
- Recording stays simple: one clip per motion event, plain files in a folder, kept or cleaned up. Frigate is the heavy alternative and is not wanted here.
- No frontend framework. The page is a video, some buttons and two lists.
- No em dashes in code, comments, docs or UI text.
- The repo is meant to become public. Nothing private goes into it: no credentials, real addresses, tailnet names or chat ids. They live in `.env` only.

## Run

```
cp .env.example .env        # fill in, never commit
docker compose up -d --build
docker compose logs -f      # first start: shows the tailnet login link
```

- First start: open the login link from the logs and approve the device. No auth key is involved. The identity is kept in the `state` volume.
- Clips go to `./recordings` on the host, or to `RECORD_DIR`. The folder must exist and belong to the user the container runs as.
- `docker compose up -d --build` builds the image here. A version tag (`v*`) makes GitHub build it and push it to `ghcr.io`, which `docker compose pull` fetches. `.github/workflows/test.yml` runs the tests on every push.

## Develop

```
./fetch-go2rtc.sh           # once: downloads go2rtc.bin, checks its SHA-256
go test ./...               # needs ffmpeg for the integration test
JUDASZ_DEMO=127.0.0.1:8099 go test -run TestDemo -timeout 0   # the page, with a fake camera
```

Changes reach `main` only through a pull request whose `test` run has passed; direct pushes are refused. No approval is needed, so the owner can merge their own. A release is a `v*` tag on `main`, pushed directly: tags cannot be moved or deleted afterwards.

| File | Content |
|---|---|
| `main.go` | settings, log redaction, tsnet, wiring |
| `camera.go` | Reolink API client |
| `ptz.go` | movement, the guaranteed stop, moves to a saved position |
| `presets.go` | saved positions and their names |
| `motion.go` | polling, motion events, alerts, snapshots |
| `record.go` | clips: recording, keeping, cleanup |
| `defrag.go` | rewrites a finished clip as an ordinary MP4 |
| `telegram.go` | sending alerts, receiving button presses |
| `judge.go` | the AI check: asks Claude whether a snapshot is worth an alert |
| `go2rtc.go` | the go2rtc child and the `/live/` proxy |
| `discover.go` | finding the camera without its address |
| `web.go`, `static/` | HTTP handlers and the page |
| `Dockerfile`, `compose.yaml` | the image and how it runs |

## Stack

- Go, `net/http`, one binary, configured by environment variables
- `tsnet`: the app is its own tailnet device, `https://judasz.<tailnet>.ts.net`
- go2rtc 1.11.0: embedded with `go:embed`, extracted to the state directory, run as a child process. The binary is not committed, `fetch-go2rtc.sh` downloads it and pins the checksum
- UI: plain HTML, CSS and JS via `go:embed`. No framework, no build step
- Docker Compose: distroless image, runs as the host user, read-only root filesystem, no capabilities, no published ports

## Network

```
camera -> router on the camera's LAN -> internet
               |
            tailnet (that router shares the LAN as a subnet route)
               |
Docker host -> container (this app) -> tailnet -> phone, desktop
```

- The camera is not a tailnet device. The Docker host reaches its LAN IP through the subnet route, so the host needs `tailscale set --accept-routes`.
- The container uses Docker's default bridge network. Its traffic to the camera is routed by the host over that subnet route. This path is used, not `tsnet`.
- `tsnet` is only how browsers reach the page. It needs no ports, TUN device or privileges.
- Nothing may depend on where the host is or on its LAN IP.
- The router at the camera must advertise the camera's LAN, and the route must be approved in the Tailscale admin console. A router that is merely on the tailnet shares nothing. The LAN's range must differ from the Docker host's own LAN, or the route hijacks the host's local traffic.
- The same goes for any other subnet router on the tailnet: if one advertises the Docker host's own LAN and the host accepts routes, traffic from the container to devices on that LAN goes into the host's tunnel instead of onto the LAN. Seen: a clip reached a phone on the same WiFi at 27 kB/s, every packet split in two (the tunnel's MTU is 1280), against 18 MB/s once fixed. It looked like a slow player. The fix is on the host, a rule that sends its own LAN to the main routing table before Tailscale's: `ip rule add to <LAN range> priority 2500 lookup main`, made permanent in the host's network configuration. Then restart the container, which keeps the old connection state otherwise. To check: `ip route get <a LAN device>` on the host must name the LAN interface, not `tailscale0`.
- The router at the camera has a weak CPU. Pull video only while someone is watching or a clip is being recorded. Never around the clock.

## Hard rules

- Tailnet only. Never publish a port, listen on `0.0.0.0`, use Tailscale Funnel, or use Reolink's UID/P2P service. go2rtc listens on `127.0.0.1` inside the container only.
- The outside services are Telegram, which receives alert text and snapshots, and Anthropic's API, which receives a shrunk snapshot when `ANTHROPIC_API_KEY` is set. Nothing else, and never video: alerts link to the clip on the tailnet. Button presses are fetched by long polling, an outgoing request. No webhook.
- The camera password, bot token and API key must never reach the browser, logs, `ps`, the image or git. A `STREAM_URL` and Telegram URLs contain them, and so do stream URLs with the session token, so never log a raw URL or an unfiltered HTTP error. Two layers enforce this: `scrub` strips the URL from `net/http` errors, and all log output, including go2rtc's, passes through a redactor. go2rtc prints the full stream URL at debug level, so its output must never bypass the log.
- The camera must never be left moving. See PTZ.
- State-changing requests are POST and reject cross-origin calls (`http.CrossOriginProtection`). Request bodies are capped, and the page forbids being shown in a frame.
- Requests to the camera never follow redirects, which would carry the login elsewhere.

## Settings

All in `.env`, which Compose loads. Commit only `.env.example`, with placeholders.

| Variable | Meaning |
|---|---|
| `CAM_HOST` | Optional. Empty: search the networks that subnet routers share with the tailnet. A network such as `192.168.1.0/24`: search it. An address: use it as is |
| `CAM_USER`, `CAM_PASS` | Camera login |
| `STREAM_URL` | Optional. A stream URL given to go2rtc as is, password URL-encoded. Replaces both default streams (HD and SD) |
| `PAGE_URL` | Optional. Link included in alerts. Default: the app's own tailnet address |
| `TG_TOKEN`, `TG_CHAT` | Optional. Telegram bot and chat. Without them snapshots only appear on the page |
| `ANTHROPIC_API_KEY` | Optional. Turns on the AI check of motion snapshots |
| `AI_MODEL` | Optional. Model for the AI check, default `claude-haiku-5-5` |
| `TZ` | Time zone for the time in alerts and in clip names |
| `RECORD_DIR` | Optional. Host folder for clips, default `./recordings`. Compose mounts it at `/recordings` and tells the app that path. Outside Docker it is the folder itself, and without it recording is off |
| `RECORD_DAYS` | Optional. Clips that are not kept are deleted after this many days. Default 7 |
| `PUID`, `PGID` | Optional. User the container runs as, default 1000. Read by Compose only |
| `LISTEN` | Development only. Serve plain HTTP on this loopback address instead of joining the tailnet. Anything but loopback is refused |

Compose expands `$` in unquoted values. Values with special characters go in single quotes.

## Finding the camera

- Without an address in `CAM_HOST`, scan the shared networks on port 80 at start. Only private IPv4 ranges from /22 to /30: the tailnet's route list also holds single tailnet addresses and exit routes, which must not be scanned.
- Send the password only to hosts that first answer an API request without login the way a Reolink does (a JSON array with a `code`). Never to every web server found.
- The camera is the host where `GetDevInfo` succeeds with the login. With several, use the first and log them all.
- Nothing found: retry every 30 s, asking the tailnet for its shared networks each time. Meanwhile the page says what it is waiting for.
- If a found camera stops answering for 5 minutes, search again. If it has a new address, exit and let Docker restart the container, which is the simplest way to start over.

## Camera API

POST to `http://CAM_HOST/cgi-bin/api.cgi?cmd=CMD&token=..` with a JSON array body:

```json
[{"cmd": "PtzCtrl", "action": 0, "param": {"channel": 0, "op": "Left", "speed": 32}}]
```

The reply is an array. Success is `code == 0` in the first item, not just HTTP 200.

- `Login`: sent without a token, with `{"User": {"Version": "0", "userName": .., "password": ..}}` as `param`. Returns `Token.name` and `Token.leaseTime` (3600 s). Reuse the token and log in again when a reply has `rspCode` -6. Renew it at half the lease in the background while the old one stays in use, so that no request, a `Stop` least of all, waits for a login.
- The camera holds about 30 sessions at a time and keeps each for an hour, then answers `Login` with `max session` (`rspCode` -5). Measured. So log out at shutdown, and do not retry a failed renewal on every request.
- Seen twice in one night: right after a login renewal every reply was unreadable (not JSON) for half an hour, until the next renewal. Not reproduced since, cause unknown. On an unreadable reply, log in again on a new connection and retry once; the error text carries the first bytes of what the camera sent.
- Never put the password in a URL. The camera supports `user=..&password=..` but rejects passwords with characters such as `%` and `&` that way, however they are encoded. Seen on the real camera.
- `PtzCtrl`: `Up`, `Down`, `Left`, `Right`, `ZoomInc`, `ZoomDec`, `Stop`. Movement continues until `Stop`.
- `GetPtzPreset`, `SetPtzPreset`, and `PtzCtrl` with `op` `ToPos` and an `id`: 64 presets holding pan, tilt and zoom. Setting a preset again, even just to rename it, overwrites its position with the current view. Names are ASCII only. The camera does not report its position or when a move has ended, and has no calibration command (`PtzCheck` is not supported); it calibrates when it powers on.
- `GetZoomFocus` returns the zoom level, 0 (wide) to 32. `StartZoomFocus` with `{"ZoomFocus": {"channel": 0, "op": "ZoomPos", "pos": N}}` zooms to a level: the camera gets there within about a second, stops by itself and then focuses for a few seconds.
- `GetMdState`: `value.state` is 1 during motion.
- `Snap`: GET with `channel=0`, a random `rs` and the token. Returns a JPEG, or JSON on error, so check for the `FF D8` header.

Streams:

- `http://CAM_HOST/flv?port=1935&app=bcs&stream=channel0_main.bcs&token=..`, HTTP-FLV. Low bandwidth: `channel0_sub.bcs`.
- The camera checks the token only when a stream starts. A running stream outlives its token.
- go2rtc's config is fixed at start and a token is not, so go2rtc does not connect to the camera. The app serves both streams on a loopback port and fetches them from the camera with a fresh token. go2rtc never learns the password.
- `STREAM_URL` bypasses this and gives go2rtc a URL directly, for example `rtsp://USER:PASS@CAM_IP:554/h264Preview_01_main`. RTSP works with any password, URL-encoded.

HTTP and RTMP must be enabled in the camera's server settings.

## go2rtc

- Pass the config as JSON over stdin with `-config /dev/stdin`.
- Do not pass inline YAML. go2rtc takes it for a file path, ignores it and listens on all interfaces.
- Do not use `${VAR}` in the config. It is not expanded.
- Set `api.allow_paths` to `["/", "/api/ws", "/api/stream.mp4"]`. This blocks `/api/config` and `/api/streams`, which expose the camera password. `stream.mp4` is what the recorder reads, on loopback. It is not proxied.
- Set `webrtc.listen` and `rtsp.listen` to `""`. By default go2rtc serves every stream over RTSP on `*:8554`, all interfaces, no login. We use MSE over WebSocket: it works through HTTPS and keeps the camera's AAC audio.
- Set `webrtc.ice_servers` to an empty list. The default is a public STUN server, an outside service. Not yet checked with a hand-made WebRTC offer that this is enough.
- The API listens on a free loopback port chosen at start.
- Proxy only `/live/video-rtc.js` and `/live/api/ws`, with the prefix stripped and the `Host` header kept. go2rtc rejects a WebSocket whose `Origin` differs from `Host`, which is wanted, and breaks if the proxy rewrites `Host`.
- On `/live/api/ws` pass only `src=cam` or `src=cam_sub` and drop every other parameter. go2rtc takes a URL as `src` and fetches it, and with `name=cam` puts it in place of the camera's stream. Seen on 1.11.0.
- The page does not use go2rtc's `stream.html`. `static/app.js` extends the `VideoRTC` element from `video-rtc.js`, which is how it can report a failed or frozen stream.
- Two streams are configured: `cam` (main) and `cam_sub` (low bandwidth). The page switches with the HD/SD button. go2rtc pulls a stream only while a viewer is connected.
- If go2rtc exits, exit too and let Docker restart the container.

All of this was checked against go2rtc 1.11.0. Check again when changing the version.

## Behaviour

**PTZ**
- Press and hold to move, release to stop.
- The browser repeats the request while held. The server sends `Stop` on release, or when the repeats stop arriving for about 500 ms.
- Always attempt `Stop`, even if the move command failed. Retry `Stop` until the camera confirms it, and refuse new moves until then. Also send `Stop` at start and at shutdown.
- Send PTZ commands one at a time, from one goroutine. Motion polling and snapshots run beside them, so a slow snapshot never delays a `Stop`.
- Every press of a button has an id, sent with its repeats and its release. A repeat that arrives after its own release is dropped, otherwise the camera would start again and run until the timeout.
- Arrow keys and `+`/`-` work on desktop.
- The zoom slider sends a level when it is let go. That move ends by itself, so it needs no `Stop`, but it goes through the same goroutine, takes over from a held button or a move to a position, and counts as movement for motion events. The slider follows the camera's real level, read every few seconds.

**Positions**
- A position is a camera preset plus a name. The camera holds the view, `presets.json` in the state directory holds the name and the pan direction the view was reached with. Presets made elsewhere, such as in the Reolink app, are left alone and not listed.
- The pan gears have slack: the same preset shows a view about a tenth of the picture apart depending on the side it is approached from. Measured on the real camera. So a move to a position always ends in the direction it was saved with: go to the preset, wait 20 s (the slowest trip, there is no arrival signal), step 0.6 s past it, go again. Arriving this way was exact in every test, to the pixel at 640 wide.
- A long pan into the end stop makes the camera lose count, and every position is then off by the same amount until it is powered off and on.
- A button press during the move takes over. Motion is ignored during the move and for 10 s after, as with any movement.
- Save, rename and delete are on the page. Renaming touches only the file.

**Motion events and alerts**
- Poll `GetMdState` every 2 s. After an error, wait 30 s.
- Motion on two polls in a row starts an event. One poll alone is usually a flicker: a light, the infrared switching, a reflection. The event ends when there has been no motion for 10 s, or after 5 minutes. Lasting motion then starts the next event.
- Motion while the camera is being moved, and for 10 s afterwards, does not start an event.
- Every event is recorded. An alert is sent for it unless one went out in the last 120 s.
- The alert is a photo with the time and `PAGE_URL` as text, so it is a link. If the snapshot or photo fails, send text only.
- Buttons under the alert: Live (the page), Clip (the page with that clip in its player, `?clip=NAME`), Keep recording.

**Pausing**
- For working in front of the camera: motion detection can be paused for an hour or until resumed. While paused there are no events, clips or alerts; a running event ends. Manual recording and the motion polling, which is also the health check, go on.
- From the page (the Motion section) and from Telegram: `/pause1h`, `/pause`, `/resume`, `/status`, and the buttons under the bot's answer. Commands and presses count only from `TG_CHAT`.
- Every pause and resume puts one silent line with the pause buttons into the chat, wherever it came from: the page, a command or a button. The chat then shows what happened and when. A press of a button sends a new line, it does not rewrite the old one.
- A timed pause ends by itself, also with a silent line. The pause is held in memory only, so a restart ends it: a forgotten pause must not outlive an update.

**AI check**
- The camera's motion detection fires on sunlight through a gap, shadows and the like. With an API key, the alert's snapshot, shrunk to about 1280 wide, goes to Claude with a fixed question: is this worth an alert (a person, an animal, fire, damage, anything out of place), and why in one sentence.
- Worth it: the usual alert, with the reason in the text. Not worth it: the same message with "Probably nothing" and the reason, sent silently (`disable_notification`), so nothing is lost and a wrong call can be seen afterwards. The clip is recorded either way.
- A dismissed event does not count towards the 120 s between alerts. While its motion lasts, the judge looks again every 20 s, and the first look that finds something sends a normal alert. Otherwise a person walking in during a sunlight event would go unnoticed.
- Any failure (network, HTTP error, refusal, an answer that is not the JSON asked for) means alert as usual. The prompt tells the model to alert when unsure.
- One request with `net/http`, no SDK: `POST /v1/messages` with `output_config.format` (a JSON schema with `reason` and `notify`) and `effort: low`. Thinking is on by default on the model, so the answer is the last `text` block.
- The polling loop waits for the answer, up to 30 s.

**Recording**
- One clip per event, copied from go2rtc's `stream.mp4` into a file: main stream, H.264 with AAC, no transcoding. Named by its start time, `2006-01-02_15-04-05.mp4`. The name is the clip's identity everywhere.
- go2rtc's stream is a fragmented MP4: one piece per frame, no index, no length in the header. Chrome plays that as it arrives, but an iPhone reads through the whole file first, which took ages for a 50 MB clip. So when a clip ends it is rewritten as an ordinary MP4 with the index in front (`defrag.go`, standard library only, no ffmpeg in the image): the same samples, not re-encoded, 0.13 s for 50 MB. Checked with ffmpeg on a real clip: identical packets and timing. The rewrite goes to `NAME.part` and replaces the clip by a rename, also when the clip was kept meanwhile. At start, leftovers of a stopped program and older clips are rewritten too. A clip still being recorded, or whose rewrite failed, plays as before.
- If the clip ends before the event does, as when the stream drops, the rest of the event is recorded as another clip. Retried at most every 10 s.
- The clip starts a few seconds into the event, after the motion is noticed and the stream connects. There is no pre-roll, because that needs video around the clock.
- Clips in `RECORD_DIR` are deleted after `RECORD_DAYS`. Kept clips are moved to `RECORD_DIR/keep` and stay until deleted by hand or from the page. The files are the whole state.
- Keep works from the alert's button and from the page, also while the clip is still being recorded.
- The Record button on the page makes a manual clip. It is kept from the start and ends on Stop or after 30 minutes. One clip at a time: motion during a manual clip sends an alert that links to it.
- Telegram presses and commands are accepted only from `TG_CHAT`. The bot must not be shared with another program that reads its updates.
- Clip names from requests are checked against the name pattern before touching the disk.

**UI**
- Video first, with large touch controls below it. Dark theme, fullscreen button, installable as a PWA.
- A strip of the last 20 motion snapshots, held in memory only. The strip loads small thumbnails, the full picture opens on tap.
- The zoom slider stands upright next to the zoom buttons, zoomed in at the top. On a phone held sideways it lies under them.
- A list of saved positions: tap to go, Rename, Delete, and Save this view.
- A list of clips with Play, Keep and Delete, and a player.
- Show clearly when the stream or a command has failed. Errors are red. Plain messages, such as "Moving to ..." or a switch to SD, use the accent colour.
- `GET /api/health` is for a monitor: 200 while the motion polling reaches the camera, 503 with the reason when it does not. While the camera is still being searched for, every path answers 503.
- A device that falls more than 8 s behind the live picture cannot decode HD fast enough. The page switches it to SD and says so.
- When the picture stops, the page connects again at once, without waiting for the old connection to close, which can take a minute when its data has stopped flowing. HD that stops twice in a row is more than the connection carries: the page goes on in SD and says so.
- Measured: everything from the camera's site through the tailnet shares about 5 Mbit/s. One HD stream needs 3.5 to 4, so a second pull of HD, or any other upload from that site, makes HD stall. SD needs 0.25.

## Testing

- Unit test the alert timing and the PTZ stop logic with a fake clock (`testing/synctest`).
- Integration test against a fake camera (`httptest`) that serves the API, a JPEG and a test stream from ffmpeg. Never use the real camera or Telegram in automated tests.
- Include a password with special characters, such as `p&s$ {x}`. The fake camera refuses a login in the URL, like the real one.
- Check that go2rtc's ports are bound to `127.0.0.1` and that `/live/api/config` returns 404.

## Not yet verified on real hardware

Update this list as each one is confirmed:

- [x] First `tsnet` login by link, HTTPS certificate, the page at `https://judasz.<tailnet>.ts.net`, in the container
- [x] The camera's LAN is shared with the tailnet and reachable from the Docker host
- [x] Finding the camera: a real Reolink answers a request without login as the search expects
- [ ] HTTP-FLV stream: plays in a desktop browser, picture after about 2 s. Sound not yet listened to
- [x] PTZ and zoom commands, from the page, including the zoom slider
- [x] Saved positions: save, go, rename, delete, and arriving from the saved side
- [x] `GetMdState` and `Snap`
- [ ] The camera accepts concurrent requests (a snapshot during a PTZ command)
- [x] Telegram photo delivery and the Live, Clip and Keep buttons with the real Telegram
- [ ] The AI check against the real API: the request is accepted and a torch through the door gap was dismissed. A real person alerting, and the cost per day, not yet confirmed
- [ ] Pausing from the real Telegram: commands, the menu and the buttons
- [x] Rewritten clips play on the iPhone in Telegram's browser. Safari itself not tried
- [ ] Recording from the real camera: clip plays, with sound, on the phone and the desktop (a clip is written and ffprobe reads it)
- [ ] How much load a recording puts on the router at the camera. Clips are about 0.5 MB per second
- [ ] Playback on the phone. iPhones need iOS 17.1 or later for MSE
- [ ] The router at the camera keeps up with the main stream
