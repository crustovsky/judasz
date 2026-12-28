# Judasz

Judasz is Polish for a door peephole. Use `judasz` for the repo, binary, image, container and tailnet hostname.

Web app for one Reolink E1 Zoom: live video, pan/tilt/zoom and Telegram motion alerts with a snapshot. Replaces the Reolink app. Used from a phone and a desktop.

Status: passes its tests against a fake camera, a fake Telegram and the real go2rtc. Not yet run against the real camera, see the list at the end.

## Principles

- Less is more. Prefer the smaller solution, the standard library and readable code.
- Ask before adding a dependency. Expected ones: `tsnet` only.
- One camera, one page. No multi-camera support, accounts, database or recording. If those are needed, use Frigate instead.
- No em dashes in code, comments, docs or UI text.
- The repo is meant to become public. Nothing private goes into it: no credentials, real addresses, tailnet names or chat ids. They live in `.env` only.

## Run

```
cp .env.example .env        # fill in, never commit
docker compose up -d --build
docker compose logs -f      # first start: shows the tailnet login link
```

- First start: open the login link from the logs and approve the device. No auth key is involved. The identity is kept in the `state` volume.
- The image is built locally, so image updaters skip it. Update with `git pull && docker compose up -d --build`.

## Develop

```
./fetch-go2rtc.sh           # once: downloads go2rtc.bin, checks its SHA-256
go test ./...               # needs ffmpeg for the integration test
JUDASZ_DEMO=127.0.0.1:8099 go test -run TestDemo -timeout 0   # the page, with a fake camera
```

| File | Content |
|---|---|
| `main.go` | settings, log redaction, tsnet, wiring |
| `camera.go` | Reolink API client |
| `ptz.go` | movement and the guaranteed stop |
| `motion.go` | polling, alerts, snapshots, Telegram |
| `go2rtc.go` | the go2rtc child and the `/live/` proxy |
| `discover.go` | finding the camera without its address |
| `web.go`, `static/` | HTTP handlers and the page |
| `Dockerfile`, `compose.yaml` | the image and how it runs |

## Stack

- Go, `net/http`, one binary, configured by environment variables
- `tsnet`: the app is its own tailnet device, `https://judasz.<tailnet>.ts.net`
- go2rtc 1.11.0: embedded with `go:embed`, extracted to the state directory, run as a child process. The binary is not committed, `fetch-go2rtc.sh` downloads it and pins the checksum
- UI: plain HTML, CSS and JS via `go:embed`. No framework, no build step
- Docker Compose: distroless image, non-root, read-only root filesystem, no capabilities, no published ports

## Network

```
camera -> router on the camera's LAN -> internet
               |
            tailnet (that router shares the LAN as a subnet route)
               |
Docker host -> container (this app) -> tailnet -> phone, desktop
```

- The camera is not a tailnet device. The Docker host reaches its LAN IP through the subnet route, so the host needs `tailscale set --accept-routes`.
- The container uses Docker's default bridge network. Its traffic to the camera is routed by the host over that subnet route. Both the app and go2rtc use this path, not `tsnet`.
- `tsnet` is only how browsers reach the page. It needs no ports, TUN device or privileges.
- Nothing may depend on where the host is or on its LAN IP.
- The router at the camera must advertise the camera's LAN, and the route must be approved in the Tailscale admin console. A router that is merely on the tailnet shares nothing. The LAN's range must differ from the Docker host's own LAN, or the route hijacks the host's local traffic.
- The router at the camera has a weak CPU. Pull video only while someone is watching.

## Hard rules

- Tailnet only. Never publish a port, listen on `0.0.0.0`, use Tailscale Funnel, or use Reolink's UID/P2P service. go2rtc listens on `127.0.0.1` inside the container only.
- The only outside service is Telegram, which receives alert text and snapshots. Never send video.
- The camera password and bot token must never reach the browser, logs, `ps`, the image or git. Camera URLs and Telegram URLs contain them, so never log a raw URL or an unfiltered HTTP error. Two layers enforce this: `scrub` strips the URL from `net/http` errors, and all log output, including go2rtc's, passes through a redactor. go2rtc prints the full stream URL at debug level, so its output must never bypass the log.
- The camera must never be left moving. See PTZ.
- State-changing requests are POST and reject cross-origin calls (`http.CrossOriginProtection`).

## Settings

All in `.env`, which Compose loads. Commit only `.env.example`, with placeholders.

| Variable | Meaning |
|---|---|
| `CAM_HOST` | Optional. Empty: search the networks that subnet routers share with the tailnet. A network such as `192.168.1.0/24`: search it. An address: use it as is |
| `CAM_USER`, `CAM_PASS` | Camera login |
| `STREAM_URL` | Optional. Replaces both default streams (HD and SD), password URL-encoded |
| `PAGE_URL` | Optional. Link included in alerts. Default: the app's own tailnet address |
| `TG_TOKEN`, `TG_CHAT` | Optional. Telegram bot and chat. Without them snapshots only appear on the page |
| `TZ` | Time zone for the time in alerts |
| `LISTEN` | Development only. Serve plain HTTP on this loopback address instead of joining the tailnet. Anything but loopback is refused |

Compose expands `$` in unquoted values. Values with special characters go in single quotes.

## Finding the camera

- Without an address in `CAM_HOST`, scan the shared networks on port 80 at start. Only private IPv4 ranges from /22 to /30: the tailnet's route list also holds single tailnet addresses and exit routes, which must not be scanned.
- Send the password only to hosts that first answer an API request without login the way a Reolink does (a JSON array with a `code`). Never to every web server found.
- The camera is the host where `GetDevInfo` succeeds with the login. With several, use the first and log them all.
- Nothing found: retry every 30 s, asking the tailnet for its shared networks each time. Meanwhile the page says what it is waiting for.
- If a found camera stops answering for 5 minutes, search again. If it has a new address, exit and let Docker restart the container, because go2rtc's config holds the old one.

## Camera API

POST to `http://CAM_HOST/cgi-bin/api.cgi?cmd=CMD&user=..&password=..` with URL-encoded values and a JSON array body:

```json
[{"cmd": "PtzCtrl", "action": 0, "param": {"channel": 0, "op": "Left", "speed": 32}}]
```

The reply is an array. Success is `code == 0` in the first item, not just HTTP 200.

- `PtzCtrl`: `Up`, `Down`, `Left`, `Right`, `ZoomInc`, `ZoomDec`, `Stop`. Movement continues until `Stop`.
- `GetMdState`: `value.state` is 1 during motion.
- `Snap`: GET with `channel=0` and a random `rs`. Returns a JPEG, or JSON on error, so check for the `FF D8` header.

Streams:

- Default: `http://CAM_HOST/flv?port=1935&app=bcs&stream=channel0_main.bcs&user=..&password=..`
- Low bandwidth: `channel0_sub.bcs`
- Fallback: `rtsp://USER:PASS@CAM_IP:554/h264Preview_01_main`

HTTP, RTMP and RTSP must be enabled in the camera's server settings.

## go2rtc

- Pass the config as JSON over stdin with `-config /dev/stdin`.
- Do not pass inline YAML. go2rtc takes it for a file path, ignores it and listens on all interfaces.
- Do not use `${VAR}` in the config. It is not expanded.
- Set `api.allow_paths` to `["/", "/api/ws"]`. This blocks `/api/config` and `/api/streams`, which expose the camera password.
- Set `webrtc.listen` and `rtsp.listen` to `""`. By default go2rtc serves every stream over RTSP on `*:8554`, all interfaces, no login. We use MSE over WebSocket: it works through HTTPS and keeps the camera's AAC audio.
- The API listens on a free loopback port chosen at start.
- Proxy only `/live/video-rtc.js` and `/live/api/ws`, with the prefix stripped and the `Host` header kept. go2rtc rejects a WebSocket whose `Origin` differs from `Host`, which is wanted, and breaks if the proxy rewrites `Host`.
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

**Motion alerts**
- Poll `GetMdState` every 2 s. After an error, wait 30 s.
- At most one alert per 120 s. Continuous motion gives one alert every 120 s.
- Ignore motion while the camera is being moved and for 10 s afterwards.
- Send a photo with the time and `PAGE_URL`. If the snapshot or photo fails, send text only.

**UI**
- Video first, with large touch controls below it. Dark theme, fullscreen button, installable as a PWA.
- A strip of the last 20 motion snapshots, held in memory only. The strip loads small thumbnails, the full picture opens on tap.
- Show clearly when the stream or a command has failed.

## Testing

- Unit test the alert timing and the PTZ stop logic with a fake clock (`testing/synctest`).
- Integration test against a fake camera (`httptest`) that serves the API, a JPEG and a test stream from ffmpeg. Never use the real camera or Telegram in automated tests.
- Include a password with special characters, such as `p&s$ {x}`.
- Check that go2rtc's ports are bound to `127.0.0.1` and that `/live/api/config` returns 404.

## Not yet verified on real hardware

Update this list as each one is confirmed:

- [x] First `tsnet` login by link, HTTPS certificate, the page at `https://judasz.<tailnet>.ts.net`, in the container
- [ ] The camera's LAN is shared with the tailnet and reachable from the Docker host
- [ ] Finding the camera: a real Reolink answers a request without login as the search expects
- [ ] HTTP-FLV stream plays, with sound
- [ ] PTZ and zoom commands, and that zoom speed 32 is usable when held
- [ ] `GetMdState` and `Snap`
- [ ] The camera accepts concurrent requests (a snapshot during a PTZ command)
- [ ] Telegram photo delivery
- [ ] Playback on the phone. iPhones need iOS 17.1 or later for MSE
- [ ] The router at the camera keeps up with the main stream
