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
	"path/filepath"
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
	token   string // changed by a test to imitate a camera restart
	logins  int
	ops     []string
	presets map[int]string // id -> name, as stored in the camera
	zoom    int
	garbage int // this many API replies are not JSON
	logouts int
	motion  bool
	badSnap bool
	still   []byte
}

func (f *fakeCamera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	// Like the real camera, refuse a login in the URL.
	loggedIn := q.Get("token") == f.token && !q.Has("password")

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

	case q.Get("cmd") == "Login" && r.Method == "POST":
		var body []struct {
			Param struct {
				User struct{ UserName, Password string }
			}
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body[0].Param.User.UserName != "admin" || body[0].Param.User.Password != testPass {
			io.WriteString(w, `[{"cmd":"Login","code":1,"error":{"detail":"login failed","rspCode":-7}}]`)
			return
		}
		f.logins++
		fmt.Fprintf(w, `[{"cmd":"Login","code":0,"value":{"Token":{"leaseTime":3600,"name":%q}}}]`, f.token)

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
				Channel   *int
				Op        string
				Speed     int
				ID        int
				PtzPreset *struct {
					ID, Enable int
					Name       string
				}
				ZoomFocus *struct {
					Op  string
					Pos int
				}
			}
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body[0].Cmd != q.Get("cmd") || (body[0].Param.Channel == nil && body[0].Cmd != "GetDevInfo" && body[0].Cmd != "SetPtzPreset" && body[0].Cmd != "StartZoomFocus" && body[0].Cmd != "Logout") {
			io.WriteString(w, `[{"code":1,"error":{"detail":"param error","rspCode":-4}}]`)
			return
		}
		if f.garbage > 0 && body[0].Cmd != "GetDevInfo" {
			f.garbage--
			io.WriteString(w, "<html>oops</html>")
			return
		}
		switch body[0].Cmd {
		case "Logout":
			f.logouts++
			f.token += "x" // the old one is no good any more
			io.WriteString(w, `[{"cmd":"Logout","code":0,"value":{"rspCode":200}}]`)
		case "GetDevInfo":
			io.WriteString(w, `[{"cmd":"GetDevInfo","code":0,"value":{"DevInfo":{"model":"E1 Zoom"}}}]`)
		case "GetPtzPreset":
			var list []string
			for id := 1; id <= maxPresets; id++ {
				name, on := f.presets[id]
				list = append(list, fmt.Sprintf(`{"channel":0,"enable":%d,"id":%d,"name":%q}`, map[bool]int{true: 1}[on], id, name))
			}
			io.WriteString(w, `[{"cmd":"GetPtzPreset","code":0,"value":{"PtzPreset":[`+strings.Join(list, ",")+`]}}]`)
		case "SetPtzPreset":
			p := body[0].Param.PtzPreset
			// Like the real camera: ASCII names only.
			if p == nil || p.ID < 1 || p.ID > maxPresets || strings.ContainsFunc(p.Name, func(r rune) bool { return r > 126 }) {
				io.WriteString(w, `[{"code":1,"error":{"detail":"param error","rspCode":-4}}]`)
				return
			}
			if p.Enable == 1 {
				f.presets[p.ID] = p.Name
			} else {
				delete(f.presets, p.ID)
			}
			io.WriteString(w, `[{"cmd":"SetPtzPreset","code":0,"value":{"rspCode":200}}]`)
		case "GetZoomFocus":
			fmt.Fprintf(w, `[{"cmd":"GetZoomFocus","code":0,"value":{"ZoomFocus":{"channel":0,"focus":{"pos":142},"zoom":{"pos":%d}}}}]`, f.zoom)
		case "StartZoomFocus":
			z := body[0].Param.ZoomFocus
			if z == nil || z.Op != "ZoomPos" || z.Pos < 0 || z.Pos > maxZoom {
				io.WriteString(w, `[{"code":1,"error":{"detail":"param error","rspCode":-4}}]`)
				return
			}
			f.zoom = z.Pos
			f.ops = append(f.ops, "Zoom"+strconv.Itoa(z.Pos))
			io.WriteString(w, `[{"cmd":"StartZoomFocus","code":0,"value":{"rspCode":200}}]`)
		case "PtzCtrl":
			if body[0].Param.Op == "ToPos" {
				if _, ok := f.presets[body[0].Param.ID]; !ok {
					io.WriteString(w, `[{"code":1,"error":{"detail":"param error","rspCode":-4}}]`)
					return
				}
				body[0].Param.Op += strconv.Itoa(body[0].Param.ID)
			}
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

// fakeTelegram records what the bot API receives, and hands out the button
// presses queued with press.
type fakeTelegram struct {
	mu      sync.Mutex
	calls   []string // "sendPhoto chat=42 text=... markup=... jpeg=true"
	updates []string // JSON, waiting for getUpdates
	nextID  int
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method, ok := strings.CutPrefix(r.URL.Path, "/bot"+testToken+"/")
	if !ok || r.Method != "POST" {
		w.WriteHeader(401)
		io.WriteString(w, `{"ok":false,"description":"Unauthorized"}`)
		return
	}
	// Requests come as JSON or as a form with a file.
	params := map[string]any{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		json.NewDecoder(r.Body).Decode(&params)
	} else {
		for _, key := range []string{"chat_id", "caption", "reply_markup"} {
			params[key] = r.FormValue(key)
		}
	}
	if method == "getUpdates" {
		f.mu.Lock()
		updates := f.updates
		f.updates = nil
		f.mu.Unlock()
		if len(updates) == 0 {
			time.Sleep(200 * time.Millisecond) // a short "long poll"
		}
		io.WriteString(w, `{"ok":true,"result":[`+strings.Join(updates, ",")+`]}`)
		return
	}
	markup, _ := params["reply_markup"].(string)
	if m, ok := params["reply_markup"].(map[string]any); ok {
		b, _ := json.Marshal(m)
		markup = string(b)
	}
	call := fmt.Sprintf("%s chat=%v text=%v%v%v markup=%s", method, params["chat_id"], params["caption"], params["text"], params["callback_query_id"], markup)
	call = strings.ReplaceAll(call, "<nil>", "")
	if file, _, err := r.FormFile("photo"); err == nil {
		img, _ := io.ReadAll(file)
		call += fmt.Sprintf(" jpeg=%v", bytes.HasPrefix(img, []byte{0xFF, 0xD8}))
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	io.WriteString(w, `{"ok":true,"result":true}`)
}

// press queues a press of an inline button, as Telegram would deliver it.
func (f *fakeTelegram) press(chat int, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.updates = append(f.updates, fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"press%d","data":%q,"message":{"message_id":7,"chat":{"id":%d},`+
		`"reply_markup":{"inline_keyboard":[[{"text":"Live","url":"https://judasz.example"}],[{"text":"Keep recording","callback_data":%q}]]}}}}`,
		f.nextID, f.nextID, data, chat, data))
}

// say queues a message typed into a chat.
func (f *fakeTelegram) say(chat int, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.updates = append(f.updates, fmt.Sprintf(`{"update_id":%d,"message":{"text":%q,"chat":{"id":%d}}}`, f.nextID, text, chat))
}

// called reports whether a recorded call contains all the given parts.
func (f *fakeTelegram) called(parts ...string) bool { return f.count(parts...) > 0 }

// count is the number of calls that contain all the parts.
func (f *fakeTelegram) count(parts ...string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(call, p) }) {
			n++
		}
	}
	return n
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
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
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
	fake := &fakeCamera{token: "tok&1", presets: map[int]string{1: "from the app"}, still: still.Bytes()}
	camSrv := httptest.NewServer(fake)
	defer camSrv.Close()
	tgFake := &fakeTelegram{}
	tgSrv := httptest.NewServer(tgFake)
	defer tgSrv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cam := newCamera(strings.TrimPrefix(camSrv.URL, "http://"), "admin", testPass)
	tg := &telegram{tgSrv.URL + "/bot" + testToken, "42", http.DefaultClient}

	streams, err := cam.serveStreams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	go2rtcAddr, go2rtcExit, err := startGo2rtc(ctx, t.TempDir(), streams)
	if err != nil {
		t.Fatal(err)
	}

	// Two clips from long ago: cleanup must delete one and spare the kept one.
	clipDir := t.TempDir()
	rec, err := newRecorder(clipDir, "http://"+go2rtcAddr+"/api/stream.mp4?src=cam", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	const oldClip, oldKept = "2020-01-01_00-00-00.mp4", "2020-01-02_00-00-00.mp4"
	os.WriteFile(filepath.Join(clipDir, oldClip), []byte("old"), 0o644)
	os.WriteFile(filepath.Join(clipDir, "keep", oldKept), []byte("old"), 0o644)
	os.WriteFile(filepath.Join(clipDir, "notes.txt"), []byte("not a clip"), 0o644)
	go rec.cleanup(ctx)

	m := newMover(cam.ptz, cam.toPreset, cam.zoomTo)
	go m.run(ctx)
	presets := &presetStore{path: filepath.Join(t.TempDir(), "presets.json"), cam: cam, m: m}
	w := &watcher{motion: cam.motion, snap: cam.snap, tg: tg, rec: rec, pageURL: "https://judasz.example",
		settling: func() bool { return false }} // the real rule is covered by the unit tests
	go w.run(ctx)
	site := httptest.NewServer(newHandler(m, cam.zoom, w, rec, presets, liveProxy(go2rtcAddr), true))
	defer site.Close()
	siteHost := strings.TrimPrefix(site.URL, "http://")

	get := func(path string) (int, []byte) {
		t.Helper()
		resp, err := http.Get(site.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		go tg.listen(ctx, rec.keep, w)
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
		for _, path := range []string{"/api/config", "/api/streams", "/api/frame.jpeg?src=cam"} {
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

	// go2rtc would fetch a URL given as src, and with name=cam put it in
	// place of the camera.
	t.Run("stream takes only its two names", func(t *testing.T) {
		for _, q := range []string{"src=http://127.0.0.1:1/x", "src=http://127.0.0.1:1/x&name=cam", "src=other", ""} {
			conn, err := net.Dial("tcp", siteHost)
			if err != nil {
				t.Fatal(err)
			}
			resp := upgradeWS(t, conn, siteHost, "/live/api/ws?"+q, "http://"+siteHost)
			conn.Close()
			if resp.StatusCode != 400 {
				t.Errorf("WebSocket with %q = %d, want 400", q, resp.StatusCode)
			}
		}
	})

	t.Run("health", func(t *testing.T) {
		if code, body := get("/api/health"); code != 200 || string(body) != "ok\n" {
			t.Errorf("health = %d %q", code, body)
		}
	})

	t.Run("no framing, small bodies", func(t *testing.T) {
		resp, err := http.Get(site.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("headers %v", resp.Header)
		}
		big := "op=Stop&press=" + strings.Repeat("x", 100<<10)
		resp, err = http.Post(site.URL+"/api/ptz", "application/x-www-form-urlencoded", strings.NewReader(big))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("large body = %d, want 400", resp.StatusCode)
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

		// A restarted camera forgets the token: log in again, unnoticed.
		fake.set(func() { fake.token = "tok&2" })
		if _, err := cam.motion(ctx); err != nil {
			t.Errorf("after the token went stale: %v", err)
		}
		if _, err := cam.snap(ctx); err != nil {
			t.Errorf("snap after the token went stale: %v", err)
		}
		fake.set(func() {
			if fake.logins != 2 {
				t.Errorf("%d logins, want 2: the token must be reused", fake.logins)
			}
		})

		// A reply that is not JSON: start over with a new login, unnoticed.
		fake.set(func() { fake.garbage = 1 })
		if _, err := cam.motion(ctx); err != nil {
			t.Errorf("after one unreadable reply: %v", err)
		}
		fake.set(func() {
			if fake.logins != 3 {
				t.Errorf("%d logins, want 3: an unreadable reply calls for a new login", fake.logins)
			}
		})
		// Twice in a row it is an error, which says what came instead.
		fake.set(func() { fake.garbage = 2 })
		if _, err := cam.motion(ctx); err == nil || !strings.Contains(err.Error(), "oops") {
			t.Errorf("after two unreadable replies: %v", err)
		}
		// Logging out gives the session back; the next call logs in again.
		cam.logout(ctx)
		if _, err := cam.motion(ctx); err != nil {
			t.Errorf("after logout: %v", err)
		}
		fake.set(func() {
			if fake.logouts != 1 || fake.logins != 5 {
				t.Errorf("%d logouts, %d logins, want 1 and 5", fake.logouts, fake.logins)
			}
		})

		// Errors must not carry the URL: wrong login, camera gone, bad host.
		wrong := newCamera(cam.host, "admin", testPass+"!")
		_, err := wrong.motion(ctx)
		if err == nil || !strings.Contains(err.Error(), "login failed") {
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
			if body, _ := io.ReadAll(r.Body); strings.Contains(r.URL.RawQuery+string(body), "password") {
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

	type siteState struct {
		Events      []struct{ ID, Time int64 }
		CameraError string
		Sub         bool
		Clips       []clip
		Recording   struct {
			Name   string
			Manual bool
		}
	}
	readState := func() (st siteState) {
		t.Helper()
		_, body := get("/api/state")
		if err := json.Unmarshal(body, &st); err != nil {
			t.Fatalf("state = %s", body)
		}
		noSecrets(t, "/api/state", string(body))
		return st
	}
	post := func(path, op string) int {
		t.Helper()
		resp, err := http.PostForm(site.URL+path, url.Values{"op": {op}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	findClip := func(name string) *clip {
		for _, c := range readState().Clips {
			if c.Name == name {
				return &c
			}
		}
		return nil
	}

	t.Run("presets", func(t *testing.T) {
		preset := func(form url.Values) int {
			resp, err := http.PostForm(site.URL+"/api/preset", form)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			return resp.StatusCode
		}
		saved := func() string {
			_, body := get("/api/state")
			var st struct{ Presets []savedPreset }
			json.Unmarshal(body, &st)
			return fmt.Sprint(st.Presets)
		}
		ptz("Right", "p")
		ptz("Stop", "p")
		// Id 1 belongs to someone else. The name stays here, the camera
		// would refuse it.
		if code := preset(url.Values{"op": {"save"}, "name": {" Stół "}}); code != 204 || saved() != "[{2 Stół Right}]" {
			t.Fatalf("save = %d, presets %s", code, saved())
		}
		fake.set(func() {
			if fake.presets[2] != "judasz" || fake.presets[1] != "from the app" {
				t.Errorf("camera holds %v", fake.presets)
			}
		})
		for _, bad := range []string{"", "  ", strings.Repeat("x", 41), "a\nb"} {
			if code := preset(url.Values{"op": {"save"}, "name": {bad}}); code != 502 {
				t.Errorf("save %q = %d, want 502", bad, code)
			}
		}
		if code := preset(url.Values{"op": {"rename"}, "id": {"2"}, "name": {"Drzwi"}}); code != 204 || saved() != "[{2 Drzwi Right}]" {
			t.Errorf("rename = %d, presets %s", code, saved())
		}
		before := ops()
		if code := preset(url.Values{"op": {"go"}, "id": {"2"}}); code != 204 || ops() != before+" ToPos2" {
			t.Errorf("go = %d, camera got %q", code, ops())
		}
		// A button takes over from the preset move.
		ptz("Up", "q")
		ptz("Stop", "q")
		if ops() != before+" ToPos2 Stop Up Stop" {
			t.Errorf("camera got %q", ops())
		}
		for _, form := range []url.Values{{"op": {"go"}, "id": {"1"}}, {"op": {"go"}}, {"op": {"delete"}, "id": {"9"}}, {"op": {"rename"}, "id": {"9"}, "name": {"x"}}, {"op": {"fly"}}} {
			if code := preset(form); code != 502 {
				t.Errorf("%v = %d, want 502", form, code)
			}
		}
		// What is saved survives a restart.
		again := &presetStore{path: presets.path}
		if err := again.load(); err != nil || fmt.Sprint(again.all()) != "[{2 Drzwi Right}]" {
			t.Errorf("reloaded %v, %v", again.all(), err)
		}
		if code := preset(url.Values{"op": {"delete"}, "id": {"2"}}); code != 204 || saved() != "[]" {
			t.Errorf("delete = %d, presets %s", code, saved())
		}
		fake.set(func() {
			if len(fake.presets) != 1 {
				t.Errorf("camera still holds %v", fake.presets)
			}
		})
	})

	t.Run("zoom slider", func(t *testing.T) {
		zoom := func(pos string) int {
			resp, err := http.PostForm(site.URL+"/api/zoom", url.Values{"pos": {pos}})
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			return resp.StatusCode
		}
		before := ops()
		// It takes over from a held button, which is stopped first.
		ptz("Up", "z")
		if code := zoom("17"); code != 204 || ops() != before+" Up Stop Zoom17" {
			t.Errorf("zoom = %d, camera got %q", code, ops())
		}
		if code, body := get("/api/zoom"); code != 200 || strings.TrimSpace(string(body)) != `{"max":32,"pos":17}` {
			t.Errorf("GET /api/zoom = %d %s", code, body)
		}
		for _, bad := range []string{"", "-1", "33", "x"} {
			if code := zoom(bad); code != 400 {
				t.Errorf("zoom %q = %d, want 400", bad, code)
			}
		}
		ptz("Stop", "z")
		zoom("0")
	})

	t.Run("pausing the motion detection", func(t *testing.T) {
		detect := func(v url.Values) int {
			resp, err := http.PostForm(site.URL+"/api/detect", v)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			return resp.StatusCode
		}
		paused := func() string {
			_, body := get("/api/state")
			var st struct{ Paused *struct{ Until int64 } }
			json.Unmarshal(body, &st)
			if st.Paused == nil {
				return "on"
			}
			if st.Paused.Until == 0 {
				return "paused"
			}
			return "paused for " + time.Until(time.Unix(st.Paused.Until, 0)).Round(time.Minute).String()
		}
		if a, b, c := detect(url.Values{"op": {"pause"}, "minutes": {"0"}}), detect(url.Values{"op": {"pause"}, "minutes": {"x"}}), detect(url.Values{"op": {"x"}}); a != 400 || b != 400 || c != 400 || paused() != "on" {
			t.Fatalf("bad requests = %d, %d, %d, %s", a, b, c, paused())
		}
		if code := detect(url.Values{"op": {"pause"}, "minutes": {"60"}}); code != 204 || paused() != "paused for 1h0m0s" {
			t.Fatalf("pause for an hour = %d, %s", code, paused())
		}
		// The chat is told, with the buttons.
		// Messages about a timed pause: "until 15:04", not "until you resume it".
		timed := func() int {
			all := []string{"sendMessage chat=42 text=Motion detection is paused until ", `"callback_data":"resume"`}
			return tgFake.count(all...) - tgFake.count(append(all, "until you resume it")...)
		}
		isOn := []string{"sendMessage chat=42 text=Motion detection is on", `"callback_data":"pause:60"`}
		if timed() != 1 {
			t.Fatalf("pause from the page, not said in the chat: %q", tgFake.calls)
		}
		// Motion while paused: no event, no clip, no alert.
		fake.set(func() { fake.motion = true })
		time.Sleep(7 * time.Second)
		fake.set(func() { fake.motion = false })
		if tgFake.called("sendPhoto") || readState().Recording.Name != "" {
			t.Fatalf("alert or clip while paused: %q", tgFake.calls)
		}
		if code := detect(url.Values{"op": {"resume"}}); code != 204 || paused() != "on" || tgFake.count(isOn...) != 1 {
			t.Fatalf("resume = %d, %s, %q", code, paused(), tgFake.calls)
		}

		// The same from Telegram: commands, then the buttons under the answer.
		// Each says it once, in a new message.
		tgFake.say(666, "/pause")
		tgFake.say(42, "/pause")
		eventually(t, "answer to /pause", func() bool {
			return tgFake.called("sendMessage chat=42 text=Motion detection is paused until you resume it", `"callback_data":"pause:60"`, `"callback_data":"resume"`)
		})
		if paused() != "paused" {
			t.Fatalf("after /pause: %s", paused())
		}
		tgFake.say(42, "/pause1h@judasz_bot")
		eventually(t, "answer to /pause1h", func() bool {
			return timed() == 2 && paused() == "paused for 1h0m0s"
		})
		tgFake.say(42, "/status")
		eventually(t, "answer to /status", func() bool { return timed() == 3 })
		tgFake.press(666, "resume")
		tgFake.press(42, "resume")
		eventually(t, "resume button", func() bool { return tgFake.count(isOn...) == 2 })
		if tgFake.called("editMessageText") || paused() != "on" || !tgFake.called("answerCallbackQuery", "Not allowedpress") {
			t.Fatalf("after Resume: %s, %q", paused(), tgFake.calls)
		}
		tgFake.say(42, "hello")
		tgFake.say(42, "/status")
		eventually(t, "answer to /status", func() bool { return tgFake.called("sendMessage chat=42 text=Motion detection is on") })
	})

	t.Run("motion alert and recording", func(t *testing.T) {
		fake.set(func() { fake.motion = true })
		defer fake.set(func() { fake.motion = false })
		eventually(t, "telegram photo", func() bool { return tgFake.called("sendPhoto") })
		name := readState().Recording.Name
		if !clipName.MatchString(name) || readState().Recording.Manual {
			t.Fatalf("recording = %+v", readState().Recording)
		}
		if !tgFake.called("sendPhoto chat=42 text=Motion at ", "\nhttps://judasz.example markup=", "jpeg=true",
			`{"text":"Live","url":"https://judasz.example"}`, `{"text":"Clip","url":"https://judasz.example/?clip=`+name+`"}`,
			`{"text":"Keep recording","callback_data":"keep:`+name+`"}`) {
			t.Errorf("telegram got %q", tgFake.calls)
		}

		// A press from another chat is refused, ours keeps the clip.
		tgFake.press(666, "keep:"+name)
		eventually(t, "refusal", func() bool { return tgFake.called("answerCallbackQuery", "Not allowedpress") })
		if findClip(name).Kept {
			t.Fatal("a stranger kept the clip")
		}
		tgFake.press(42, "keep:"+name)
		eventually(t, "kept", func() bool { return tgFake.called("answerCallbackQuery", "Keptpress") })
		if !tgFake.called("editMessageReplyMarkup chat=42", `{"callback_data":"kept","text":"Kept"}`) || !findClip(name).Kept {
			t.Errorf("not shown as kept: %q", tgFake.calls)
		}
		tgFake.press(42, "keep:../../etc/passwd")
		eventually(t, "bad name refused", func() bool { return tgFake.called("answerCallbackQuery", "Not kept: no such clippress") })

		// The event ends ten seconds after the motion does, and so does the clip.
		fake.set(func() { fake.motion = false })
		eventually(t, "end of the clip", func() bool { return readState().Recording.Name == "" })
		// The finished clip is rewritten as an ordinary MP4, where it is: kept.
		kept := filepath.Join(clipDir, "keep", name)
		eventually(t, "rewrite of the clip", func() bool {
			b, _ := os.ReadFile(kept)
			return len(b) > 0 && !bytes.Contains(b, []byte("moof")) && bytes.Contains(b, []byte("stsz"))
		})
		if out, err := exec.Command("ffmpeg", "-v", "error", "-i", kept, "-f", "null", "-").CombinedOutput(); err != nil || len(out) > 0 {
			t.Errorf("ffmpeg on the rewritten clip: %v, %s", err, out)
		}
		if parts, _ := filepath.Glob(filepath.Join(clipDir, "*.part")); len(parts) > 0 {
			t.Errorf("left behind: %v", parts)
		}
		c := findClip(name)
		if age := time.Since(time.Unix(c.Time, 0)); c.Active || c.Size < 10000 || age < 0 || age > time.Minute {
			t.Fatalf("clip = %+v, started %v ago", c, age)
		}
		code, video := get("/api/rec/" + name)
		if code != 200 || int64(len(video)) != c.Size || !bytes.Contains(video[:16], []byte("ftyp")) {
			t.Errorf("GET clip = %d, %d bytes", code, len(video))
		}
		req, _ := http.NewRequest("GET", site.URL+"/api/rec/"+name, nil)
		req.Header.Set("Range", "bytes=100-199") // players seek with ranges
		if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 206 || resp.Header.Get("Content-Type") != "video/mp4" {
			t.Errorf("range request: %v, %v", resp, err)
		}

		// Cleanup: the old clip is gone, the old kept one is not.
		eventually(t, "cleanup", func() bool { return findClip(oldClip) == nil })
		if findClip(oldKept) == nil {
			t.Error("cleanup deleted a kept clip")
		}
		if _, err := os.Stat(filepath.Join(clipDir, "notes.txt")); err != nil {
			t.Error("cleanup deleted a file that is not a clip")
		}

		// Delete, and names that try to leave the folder.
		if code := post("/api/rec/"+name, "delete"); code != 204 || findClip(name) != nil {
			t.Errorf("delete = %d", code)
		}
		for _, bad := range []string{"..%2Fnotes.txt", "notes.txt", "..%2F..%2Fetc%2Fpasswd", name} {
			if code, _ := get("/api/rec/" + bad); code != 404 {
				t.Errorf("GET %s = %d, want 404", bad, code)
			}
			if code := post("/api/rec/"+bad, "delete"); code != 404 {
				t.Errorf("delete %s = %d, want 404", bad, code)
			}
		}
		if _, err := os.Stat(filepath.Join(clipDir, "notes.txt")); err != nil {
			t.Error("a bad name deleted a file outside the clips")
		}
	})

	t.Run("manual recording", func(t *testing.T) {
		if code := post("/api/record", "start"); code != 204 {
			t.Fatalf("start = %d", code)
		}
		st := readState()
		if !st.Recording.Manual || st.Recording.Name == "" {
			t.Fatalf("recording = %+v", st.Recording)
		}
		if code := post("/api/record", "start"); code != 409 {
			t.Errorf("second start = %d, want 409", code)
		}
		if code := post("/api/rec/"+st.Recording.Name, "delete"); code != 404 || findClip(st.Recording.Name) == nil {
			t.Errorf("a clip being recorded was deleted: %d", code)
		}
		eventually(t, "video in the clip", func() bool { return findClip(st.Recording.Name).Size > 10000 })
		if code := post("/api/record", "stop"); code != 204 {
			t.Errorf("stop = %d", code)
		}
		c := findClip(st.Recording.Name)
		if c == nil || c.Active || !c.Kept || readState().Recording.Name != "" {
			t.Errorf("manual clip = %+v, want finished and kept", c)
		}
	})

	t.Run("snapshots", func(t *testing.T) {
		state := readState()
		if len(state.Events) != 1 || state.CameraError != "" || !state.Sub {
			t.Fatalf("state = %+v", state)
		}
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
		if err := tg.sendText(ctx, "hello", nil, false); err != nil {
			t.Error(err)
		}
		gone := &telegram{"http://127.0.0.1:1/bot" + testToken, "42", http.DefaultClient}
		err := gone.sendPhoto(ctx, "x", fake.still, nil, false)
		if err == nil {
			t.Fatal("no error")
		}
		noSecrets(t, "telegram error", err.Error())
		wrong := &telegram{tgSrv.URL + "/botwrong", "42", http.DefaultClient}
		if err := wrong.sendText(ctx, "x", nil, true); err == nil || !strings.Contains(err.Error(), "Unauthorized") {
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
	camSrv := httptest.NewServer(&fakeCamera{token: "tok&1", presets: map[int]string{1: "from the app"}, still: still.Bytes(), motion: true})
	defer camSrv.Close()
	env := map[string]string{
		"LISTEN": addr, "STATE_DIRECTORY": t.TempDir(), "RECORD_DIR": t.TempDir(),
		"CAM_HOST": strings.TrimPrefix(camSrv.URL, "http://"), "CAM_USER": "admin", "CAM_PASS": testPass,
	}
	if err := run(func(key string) string { return env[key] }); err != nil {
		t.Fatal(err)
	}
}
