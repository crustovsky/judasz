# Judasz

Judasz is Polish for a door peephole. It is a small web app for one Reolink pan/tilt/zoom camera, reachable only over your [Tailscale](https://tailscale.com) network:

- live video with sound, in HD or a low bandwidth SD stream
- pan, tilt and zoom with press-and-hold buttons, plus a zoom slider
- saved camera positions with names
- motion alerts on Telegram with a snapshot and buttons: Live, Clip, Keep recording
- a pause for when you work in view of the camera: an hour or until resumed, from the page or with `/pause1h`, `/pause` and `/resume` in the bot's chat
- optionally, Claude looks at the snapshot first, and an alert for sunlight or a shadow arrives without a sound
- one video clip per motion event, as plain MP4 files in a folder, deleted after a few days unless kept
- manual recording, a list of clips and a player
- works on a phone and a desktop, installable as an app (PWA)

It is one Go program in one container. No cloud account, no database, no ports opened to the internet. The outside services are Telegram and, for the AI check, Anthropic's API. Both are optional and get a snapshot, never video.

## Status

Built for and tested with a single camera: a Reolink E1 Zoom on firmware `v3.0.0.1107`. Other Reolink models with the same HTTP API will probably work, but nobody has tried. Cameras from other makers will only show video (through `STREAM_URL`), not the controls or alerts.

This is a personal project. Expect rough edges.

## Who can use it: read this first

**Judasz has no login.** Anyone who can reach it on your tailnet can watch the camera, move it, and play or delete recordings. Your tailnet is the gate. If you share your tailnet with other people, limit who can reach the `judasz` device with [Tailscale access controls](https://tailscale.com/kb/1018/acls).

It never listens on your LAN or the internet, and it does not use Tailscale Funnel or Reolink's cloud service.

## What you need

- A Tailscale network with [HTTPS certificates](https://tailscale.com/kb/1153/enabling-https) and MagicDNS enabled.
- A machine with Docker and Docker Compose that is on the tailnet.
- The camera, with **HTTP** and **RTMP** switched on in its server settings (under the advanced network settings in the Reolink app or desktop client).
- A way for the Docker machine to reach the camera:
  - they are on the same LAN, or
  - a [subnet router](https://tailscale.com/kb/1019/subnets) at the camera shares the camera's LAN with the tailnet. The route must be approved in the Tailscale admin console, and the Docker machine must run `tailscale set --accept-routes`. The camera's LAN range must differ from the Docker machine's own.
- For alerts: a Telegram bot (from [@BotFather](https://t.me/BotFather)) and the id of your chat with it. Do not share the bot with another program.
- For the AI check: a Claude API key in `ANTHROPIC_API_KEY`. Each motion event then sends one shrunk snapshot to Anthropic's API, and again every 20 seconds while an event that was judged as nothing goes on. If the check fails, the alert is sent as usual.

## Install

```
git clone https://github.com/crustovsky/judasz
cd judasz
cp .env.example .env        # fill in the camera login, and Telegram if wanted
docker compose pull          # the published image, for x86-64 and arm64
docker compose up -d
docker compose logs -f
```

To build the image yourself instead of pulling it, run `docker compose up -d --build`.

On the first start the logs show a login link. Open it and approve the device; it joins your tailnet as `judasz`. Then open `https://judasz.<your-tailnet>.ts.net`.

If `CAM_HOST` is empty, Judasz searches the networks your subnet routers share and finds the camera by itself. If the camera is on the Docker machine's own LAN, put its address or network in `CAM_HOST`.

The search sends the camera login, over plain HTTP, to any device on those networks that answers like a Reolink camera. If the camera has a fixed address, putting it in `CAM_HOST` avoids that.

The arm64 image (Raspberry Pi and the like) is built the same way as the x86-64 one, but has not been run on real hardware yet.

Recordings go to `./recordings`, or to the folder in `RECORD_DIR`. The folder must exist and belong to the user the container runs as.

To update: `git pull && docker compose pull && docker compose up -d`.

## Settings

All settings are in `.env`. See [.env.example](.env.example) for the full list with comments. Keep that file private: it holds the camera password and the bot token.

## Good to know

- `GET /api/health` answers 200 while the camera responds and 503 when it does not, for an uptime monitor on your tailnet.
- Video is pulled from the camera only while someone is watching or a clip is being recorded, so a small router at the camera is not loaded around the clock.
- Motion detection is the camera's own. Set its sensitivity in the camera's settings. Judasz starts an event when the camera reports motion on two checks in a row, two seconds apart, and ignores motion while the camera is being moved.
- A clip starts a few seconds into the event. There is no pre-roll.
- The camera's pan gears have slack, so a saved position is always approached from the side it was saved from. A move takes about 25 seconds to settle. If the camera is panned hard into its end stop it loses count, and all positions are off until it is powered off and on.
- iPhones need iOS 17.1 or later for live video.

## Development

```
./fetch-go2rtc.sh           # once: downloads go2rtc and checks its SHA-256
go test ./...               # needs ffmpeg
JUDASZ_DEMO=127.0.0.1:8099 go test -run TestDemo -timeout 0   # the page with a fake camera
```

The design, the rules it follows and what has been verified on real hardware are in [CLAUDE.md](CLAUDE.md), which also serves as the instructions for the AI assistant the project was built with.

## Built on

- [go2rtc](https://github.com/AlexxIT/go2rtc) (MIT) for streaming
- [tsnet](https://tailscale.com/kb/1244/tsnet) (BSD-3-Clause) for the tailnet connection

Their licences are in [licenses/](licenses) and in the image.

## License

[MIT](LICENSE)
