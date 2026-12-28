package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A password that breaks naive URL building, shell quoting and go2rtc's
// ${VAR} expansion.
const (
	testPass  = "p&s$ {x}"
	testToken = "123456:AAtesttoken"
)

// fakeCamera imitates the Reolink API, with a test picture from ffmpeg as
// the stream.
type fakeCamera struct {
	mu      sync.Mutex
	ops     []string
	motion  bool
	badSnap bool
	still   []byte
}

func (f *fakeCamera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	loggedIn := q.Get("user") == "admin" && q.Get("password") == testPass
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case r.URL.Path == "/flv" && loggedIn && q.Get("app") == "bcs" && strings.HasPrefix(q.Get("stream"), "channel0_"):
		f.mu.Unlock()
		defer f.mu.Lock()
		cmd := exec.CommandContext(r.Context(), "ffmpeg", "-loglevel", "error", "-re",
			"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10", "-f", "lavfi", "-i", "sine",
			"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-g", "10", "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-f", "flv", "-")
		w.Header().Set("Content-Type", "video/x-flv")
		cmd.Stdout = w
		cmd.Run()

	case r.URL.Path != "/cgi-bin/api.cgi":
		http.NotFound(w, r)

	case !loggedIn:
		io.WriteString(w, `[{"cmd":"`+q.Get("cmd")+`","code":1,"error":{"detail":"please login first","rspCode":-6}}]`)

	case q.Get("cmd") == "Snap" && r.Method == "GET" && q.Get("channel") == "0" && q.Get("rs") != "":
		if f.badSnap {
			io.WriteString(w, `[{"cmd":"Snap","code":1,"error":{"detail":"snap failed","rspCode":-1}}]`)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(f.still)

	case r.Method == "POST":
		var body []struct {
			Cmd   string
			Param struct {
				Channel *int
				Op      string
				Speed   int
			}
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body[0].Cmd != q.Get("cmd") || (body[0].Param.Channel == nil && body[0].Cmd != "GetDevInfo") {
			io.WriteString(w, `[{"code":1,"error":{"detail":"param error","rspCode":-4}}]`)
			return
		}
		switch body[0].Cmd {
		case "GetDevInfo":
			io.WriteString(w, `[{"cmd":"GetDevInfo","code":0,"value":{"DevInfo":{"model":"E1 Zoom"}}}]`)
		case "PtzCtrl":
			f.ops = append(f.ops, body[0].Param.Op)
			io.WriteString(w, `[{"cmd":"PtzCtrl","code":0,"value":{"rspCode":200}}]`)
		case "GetMdState":
			state := 0
			if f.motion {
				state = 1
			}
			fmt.Fprintf(w, `[{"cmd":"GetMdState","code":0,"value":{"state":%d}}]`, state)
		default:
			io.WriteString(w, `[{"code":1,"error":{"detail":"not support","rspCode":-9}}]`)
		}

	default:
		http.Error(w, "bad request", 400)
	}
}

func (f *fakeCamera) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// fakeTelegram records what the bot API receives.
type fakeTelegram struct {
	mu    sync.Mutex
	calls []string // "sendPhoto chat caption photoBytes"
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method, ok := strings.CutPrefix(r.URL.Path, "/bot"+testToken+"/")
	if !ok || r.Method != "POST" {
		w.WriteHeader(401)
		io.WriteString(w, `{"ok":false,"description":"Unauthorized"}`)
		return
	}
	call := method + " " + r.FormValue("chat_id") + " " + r.FormValue("caption") + r.FormValue("text")
	if file, _, err := r.FormFile("photo"); err == nil {
		img, _ := io.ReadAll(file)
		call += fmt.Sprintf(" jpeg=%v", bytes.HasPrefix(img, []byte{0xFF, 0xD8}))
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	io.WriteString(w, `{"ok":true}`)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func noSecrets(t *testing.T, where, text string) {
	t.Helper()
	for _, secret := range []string{testPass, "s$", "s%24", "%7Bx", "AAtesttoken"} {
		if strings.Contains(text, secret) {
			t.Errorf("%s contains %q:\n%s", where, secret, text)
		}
	}
}

func TestIntegration(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	var logs syncBuffer
	log.SetOutput(newRedactor(io.MultiWriter(&logs, os.Stderr), testPass, testToken))
	defer log.SetOutput(os.Stderr)

	var still bytes.Buffer
	jpeg.Encode(&still, image.NewGray(image.Rect(0, 0, 2560, 1920)), nil)
	fake := &fakeCamera{still: still.Bytes()}
	camSrv := httptest.NewServer(fake)
	defer camSrv.Close()
	tgFake := &fakeTelegram{}
	tgSrv := httptest.NewServer(tgFake)
	defer tgSrv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cam := newCamera(strings.TrimPrefix(camSrv.URL, "http://"), "admin", testPass)
	tg := &telegram{tgSrv.URL + "/bot" + testToken, "42", http.DefaultClient}

	go2rtcAddr, go2rtcExit, err := startGo2rtc(ctx, t.TempDir(),
		map[string]string{"cam": cam.streamURL("main"), "cam_sub": cam.streamURL("sub")})
	if err != nil {
		t.Fatal(err)
	}

	m := newMover(cam.ptz)
	go m.run(ctx)
	w := &watcher{motion: cam.motion, snap: cam.snap, tg: tg, pageURL: "https://judasz.example",
		settling: func() bool { return false }} // the real rule is covered by the unit tests
	go w.run(ctx)
	site := httptest.NewServer(newHandler(m, w, liveProxy(go2rtcAddr), true))
	defer site.Close()
	siteHost := strings.TrimPrefix(site.URL, "http://")

	get := func(path string) (int, []byte) {
		t.Helper()
		resp, err := http.Get(site.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, body
	}
	ptz := func(op, press string, header ...string) int {
		t.Helper()
		req, _ := http.NewRequest("POST", site.URL+"/api/ptz", strings.NewReader(url.Values{"op": {op}, "press": {press}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if len(header) == 2 {
			req.Header.Set(header[0], header[1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	ops := func() string {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return strings.Join(fake.ops, " ")
	}

	t.Run("go2rtc listens on loopback only", func(t *testing.T) {
		out, err := exec.Command("ss", "-Hlntup").Output()
		if err != nil {
			t.Skip("ss is not available")
		}
		found := 0
		for line := range strings.Lines(string(out)) {
			pid := regexp.MustCompile(`"go2rtc",pid=(\d+)`).FindStringSubmatch(line)
			if pid == nil {
				continue
			}
			stat, _ := os.ReadFile("/proc/" + pid[1] + "/stat")
			if fields := strings.Fields(string(stat)); len(fields) < 4 || fields[3] != strconv.Itoa(os.Getpid()) {
				continue // someone else's go2rtc
			}
			found++
			if local := strings.Fields(line)[4]; !strings.HasPrefix(local, "127.0.0.1:") {
				t.Errorf("go2rtc listens on %s", local)
			}
		}
		if found != 1 {
			t.Errorf("go2rtc has %d listening sockets, want exactly the API", found)
		}
	})

	t.Run("go2rtc API is closed", func(t *testing.T) {
		for _, path := range []string{"/live/api/config", "/live/api/streams", "/live/api/streams?src=cam", "/live/api", "/live/stream.html", "/live/", "/live/api/stream.mp4?src=cam"} {
			if code, body := get(path); code != 404 {
				t.Errorf("GET %s = %d, want 404", path, code)
			} else {
				noSecrets(t, path, string(body))
			}
		}
		// Not through our proxy either, for other programs on this machine.
		for _, path := range []string{"/api/config", "/api/streams", "/api/stream.mp4?src=cam"} {
			resp, err := http.Get("http://" + go2rtcAddr + path)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 404 {
				t.Errorf("go2rtc itself serves %s: %d", path, resp.StatusCode)
			}
		}
	})

	t.Run("page", func(t *testing.T) {
		for path, want := range map[string]string{
			"/": "<judasz-video", "/app.js": "VideoRTC", "/style.css": "#pad", "/manifest.webmanifest": "Judasz",
			"/icon-192.png": "PNG", "/live/video-rtc.js": "class VideoRTC",
		} {
			if code, body := get(path); code != 200 || !bytes.Contains(body, []byte(want)) {
				t.Errorf("GET %s = %d, missing %q", path, code, want)
			}
		}
	})

	for _, src := range []string{"cam", "cam_sub"} {
		t.Run("stream "+src, func(t *testing.T) {
			conn := dialWS(t, siteHost, "/live/api/ws?src="+src, "http://"+siteHost)
			defer conn.Close()
			writeWSText(conn, `{"type":"mse","value":"avc1.640029,avc1.64002A,avc1.640033,mp4a.40.2,mp4a.40.5"}`)
			var codecs string
			var video int
			conn.SetDeadline(time.Now().Add(15 * time.Second))
			for video < 20000 {
				binary, payload, err := readWSFrame(conn)
				if err != nil {
					t.Fatalf("after %d bytes of video: %v", video, err)
				}
				if !binary {
					var msg struct{ Type, Value string }
					json.Unmarshal(payload, &msg)
					if msg.Type == "error" {
						t.Fatalf("go2rtc: %s", msg.Value)
					}
					codecs = msg.Value
					continue
				}
				if video == 0 && !bytes.Contains(payload[:min(len(payload), 16)], []byte("ftyp")) {
					t.Fatal("stream does not start with an MP4 header")
				}
				video += len(payload)
			}
			if !strings.Contains(codecs, "avc1") || !strings.Contains(codecs, "mp4a") {
				t.Errorf("codecs = %q, want H.264 video and AAC audio", codecs)
			}
		})
	}

	t.Run("stream rejects other origins", func(t *testing.T) {
		conn, err := net.Dial("tcp", siteHost)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		resp := upgradeWS(t, conn, siteHost, "/live/api/ws?src=cam", "https://evil.example")
		if resp.StatusCode != 403 {
			t.Errorf("cross-origin WebSocket = %d, want 403", resp.StatusCode)
		}
	})

	t.Run("camera client", func(t *testing.T) {
		if on, err := cam.motion(ctx); err != nil || on {
			t.Errorf("motion = %v, %v", on, err)
		}
		if img, err := cam.snap(ctx); err != nil || len(img) != len(fake.still) {
			t.Errorf("snap = %d bytes, %v", len(img), err)
		}
		fake.set(func() { fake.badSnap = true })
		if _, err := cam.snap(ctx); err == nil {
			t.Error("a JSON error was accepted as a snapshot")
		}
		fake.set(func() { fake.badSnap = false })

		// Errors must not carry the URL: wrong login, camera gone, bad host.
		wrong := newCamera(cam.host, "admin", testPass+"!")
		_, err := wrong.motion(ctx)
		if err == nil || !strings.Contains(err.Error(), "please login first") {
			t.Errorf("code 1 with HTTP 200 was not an error: %v", err)
		}
		for _, host := range []string{"127.0.0.1:1", "bad host"} {
			gone := newCamera(host, "admin", testPass)
			_, err1 := gone.motion(ctx)
			_, err2 := gone.snap(ctx)
			err3 := gone.ptz(ctx, "Stop")
			if err1 == nil || err2 == nil || err3 == nil {
				t.Fatalf("no error from %q", host)
			}
			noSecrets(t, "camera error", fmt.Sprint(err1, err2, err3))
		}
	})

	t.Run("camera is found without its address", func(t *testing.T) {
		// A web server that is not a camera must never be sent the password.
		var leaked atomic.Bool
		other, _ := net.Listen("tcp", "127.0.0.2:0")
		defer other.Close()
		go http.Serve(other, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("password") {
				leaked.Store(true)
			}
			io.WriteString(w, "<html>a router</html>")
		}))
		_, port, _ := net.SplitHostPort(cam.host)
		lan := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/29"), netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("fd7a::/48")}
		if found := findCameras(ctx, lan, port, "admin", testPass); !slices.Equal(found, []string{cam.host}) {
			t.Errorf("found %v, want [%s]", found, cam.host)
		}
		if found := findCameras(ctx, lan, port, "admin", "wrong"); len(found) != 0 {
			t.Errorf("found %v with a wrong password", found)
		}
		_, otherPort, _ := net.SplitHostPort(other.Addr().String())
		if found := findCameras(ctx, lan, otherPort, "admin", testPass); len(found) != 0 || leaked.Load() {
			t.Errorf("found %v on a plain web server, password sent: %v", found, leaked.Load())
		}
	})

	t.Run("ptz", func(t *testing.T) {
		eventually(t, "startup stop", func() bool { return ops() == "Stop" })
		if code := ptz("Left", "a"); code != 204 {
			t.Fatalf("hold = %d", code)
		}
		// No release: the server must stop by itself.
		eventually(t, "stop after the repeats ended", func() bool { return ops() == "Stop Left Stop" })
		ptz("ZoomInc", "b")
		if code := ptz("Stop", "b"); code != 204 || ops() != "Stop Left Stop ZoomInc Stop" {
			t.Errorf("release = %d, camera got %q", code, ops())
		}

		before := ops()
		if code := ptz("Left", "c", "Sec-Fetch-Site", "cross-site"); code != 403 {
			t.Errorf("cross-site POST = %d, want 403", code)
		}
		if code := ptz("Left", "c", "Origin", "https://evil.example"); code != 403 {
			t.Errorf("cross-origin POST = %d, want 403", code)
		}
		if code := ptz("Sideways", "c"); code != 400 {
			t.Errorf("unknown op = %d, want 400", code)
		}
		if code := ptz("Left", ""); code != 400 {
			t.Errorf("missing press = %d, want 400", code)
		}
		if code, _ := get("/api/ptz?op=Left&press=c"); code != 404 {
			t.Errorf("GET = %d, want 404", code)
		}
		if ops() != before {
			t.Errorf("a rejected request moved the camera: %q", ops())
		}
	})

	t.Run("motion alert", func(t *testing.T) {
		fake.set(func() { fake.motion = true })
		defer fake.set(func() { fake.motion = false })
		eventually(t, "telegram photo", func() bool {
			tgFake.mu.Lock()
			defer tgFake.mu.Unlock()
			return len(tgFake.calls) > 0
		})
		call := tgFake.calls[0]
		if !strings.HasPrefix(call, "sendPhoto 42 Motion at ") || !strings.HasSuffix(call, "\nhttps://judasz.example jpeg=true") {
			t.Errorf("telegram got %q", call)
		}

		_, body := get("/api/state")
		var state struct {
			Events      []struct{ ID, Time int64 }
			CameraError string
			Sub         bool
		}
		if err := json.Unmarshal(body, &state); err != nil || len(state.Events) != 1 || state.CameraError != "" || !state.Sub {
			t.Fatalf("state = %s", body)
		}
		noSecrets(t, "/api/state", string(body))
		path := fmt.Sprintf("/api/snap/%d", state.Events[0].ID)
		if code, img := get(path); code != 200 || !bytes.Equal(img, fake.still) {
			t.Errorf("GET %s = %d, %d bytes", path, code, len(img))
		}
		_, small := get(path + "?thumb")
		if cfg, err := jpeg.DecodeConfig(bytes.NewReader(small)); err != nil || cfg.Width != 320 || cfg.Height != 240 {
			t.Errorf("thumbnail = %+v, %v", cfg, err)
		}
		if code, _ := get("/api/snap/1"); code != 404 {
			t.Errorf("unknown snapshot = %d", code)
		}
	})

	t.Run("telegram errors hide the token", func(t *testing.T) {
		if err := tg.sendText(ctx, "hello"); err != nil {
			t.Error(err)
		}
		gone := &telegram{"http://127.0.0.1:1/bot" + testToken, "42", http.DefaultClient}
		err := gone.sendPhoto(ctx, "x", fake.still)
		if err == nil {
			t.Fatal("no error")
		}
		noSecrets(t, "telegram error", err.Error())
		wrong := &telegram{tgSrv.URL + "/botwrong", "42", http.DefaultClient}
		if err := wrong.sendText(ctx, "x"); err == nil || !strings.Contains(err.Error(), "Unauthorized") {
			t.Errorf("rejected message was not an error: %v", err)
		}
	})

	t.Run("stream failure is reported without the password", func(t *testing.T) {
		camSrv.CloseClientConnections()
		camSrv.Close()
		conn := dialWS(t, siteHost, "/live/api/ws?src=cam", "http://"+siteHost)
		defer conn.Close()
		writeWSText(conn, `{"type":"mse","value":"avc1.640029,mp4a.40.2"}`)
		conn.SetDeadline(time.Now().Add(15 * time.Second))
		_, payload, err := readWSFrame(conn)
		if err != nil || !bytes.Contains(payload, []byte(`"error"`)) {
			t.Fatalf("got %q, %v, want an error message", payload, err)
		}
		noSecrets(t, "stream error", string(payload))
		eventually(t, "camera error on the page", func() bool {
			_, body := get("/api/state")
			noSecrets(t, "/api/state", string(body))
			return bytes.Contains(body, []byte(`"cameraError":"dial tcp`))
		})
	})

	cancel()
	<-go2rtcExit
	if !strings.Contains(logs.String(), "go2rtc: ") {
		t.Error("go2rtc output did not reach the log")
	}
	noSecrets(t, "log", logs.String())
}

// A WebSocket client, just enough to talk to go2rtc. The standard library
// has none.

func upgradeWS(t *testing.T, conn net.Conn, host, path, origin string) *http.Response {
	t.Helper()
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", path, host, origin)
	// Reading byte by byte keeps frames that follow the header in the socket.
	var head []byte
	for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		b := make([]byte, 1)
		if _, err := conn.Read(b); err != nil {
			t.Fatalf("WebSocket handshake: %v", err)
		}
		head = append(head, b...)
	}
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(head)), nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func dialWS(t *testing.T, host, path, origin string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	if resp := upgradeWS(t, conn, host, path, origin); resp.StatusCode != 101 {
		t.Fatalf("WebSocket upgrade = %d", resp.StatusCode)
	}
	return conn
}

func writeWSText(conn net.Conn, text string) {
	frame := []byte{0x81, 0x80 | byte(len(text)), 0, 0, 0, 0} // masked with a zero key; text under 126 bytes
	conn.Write(append(frame, text...))
}

func readWSFrame(conn net.Conn) (isBinary bool, payload []byte, err error) {
	head := make([]byte, 2)
	if _, err = io.ReadFull(conn, head); err != nil {
		return
	}
	size := uint64(head[1] & 0x7F)
	switch size {
	case 126:
		ext := make([]byte, 2)
		_, err = io.ReadFull(conn, ext)
		size = uint64(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		_, err = io.ReadFull(conn, ext)
		size = binary.BigEndian.Uint64(ext)
	}
	if err != nil {
		return
	}
	payload = make([]byte, size)
	_, err = io.ReadFull(conn, payload)
	return head[0]&0x0F == 2, payload, err
}

// TestDemo runs the real program against the fake camera, to look at the
// page without the hardware:
//
//	JUDASZ_DEMO=127.0.0.1:8099 go test -run TestDemo -timeout 0
//
// The fake reports motion all the time, so a snapshot appears every 2 minutes.
func TestDemo(t *testing.T) {
	addr := os.Getenv("JUDASZ_DEMO")
	if addr == "" {
		t.Skip("JUDASZ_DEMO is not set")
	}
	var still bytes.Buffer
	jpeg.Encode(&still, image.NewGray(image.Rect(0, 0, 2560, 1920)), nil)
	camSrv := httptest.NewServer(&fakeCamera{still: still.Bytes(), motion: true})
	defer camSrv.Close()
	env := map[string]string{
		"LISTEN": addr, "STATE_DIRECTORY": t.TempDir(),
		"CAM_HOST": strings.TrimPrefix(camSrv.URL, "http://"), "CAM_USER": "admin", "CAM_PASS": testPass,
	}
	if err := run(func(key string) string { return env[key] }); err != nil {
		t.Fatal(err)
	}
}
