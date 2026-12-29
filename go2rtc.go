package main

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Fetched by fetch-go2rtc.sh, not committed.
//
//go:embed go2rtc.bin
var go2rtcBin []byte

// startGo2rtc runs go2rtc as a child on a loopback port and returns that
// address. The channel yields once, when the child exits.
func startGo2rtc(ctx context.Context, dir string, streams map[string]string) (string, <-chan error, error) {
	bin := filepath.Join(dir, "go2rtc")
	if old, _ := os.ReadFile(bin); !bytes.Equal(old, go2rtcBin) {
		// Rename into place: a running copy cannot be overwritten.
		if err := os.WriteFile(bin+".new", go2rtcBin, 0o700); err != nil {
			return "", nil, err
		}
		if err := os.Rename(bin+".new", bin); err != nil {
			return "", nil, err
		}
	}

	// Ask the kernel for a free port, then hand it to go2rtc.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	addr := l.Addr().String()
	l.Close()

	// The config can hold a password (STREAM_URL), so it travels over stdin, not
	// argv. Every listener go2rtc opens by default is pinned or disabled:
	// RTSP would otherwise serve the camera on all interfaces without a login.
	// stream.mp4 is what the recorder reads, on loopback, past the proxy.
	config, _ := json.Marshal(map[string]any{
		"api":     map[string]any{"listen": addr, "allow_paths": []string{"/", "/api/ws", "/api/stream.mp4"}},
		"rtsp":    map[string]any{"listen": ""},
		"webrtc":  map[string]any{"listen": "", "ice_servers": []any{}}, // no STUN server: nothing but Telegram is contacted
		"streams": streams,
	})
	cmd := exec.CommandContext(ctx, bin, "-config", "/dev/stdin")
	cmd.Dir = dir
	cmd.Env = []string{} // no secrets in the child's environment
	cmd.Stdin = bytes.NewReader(config)
	cmd.WaitDelay = 3 * time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	exited := make(chan error, 1)
	go func() {
		// Line by line through log, whose output is redacted.
		sc := bufio.NewScanner(out)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			log.Print("go2rtc: ", sc.Text())
		}
		io.Copy(io.Discard, out) // after a line too long to log, keep the pipe from filling up
		exited <- cmd.Wait()
	}()

	for range 50 {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return addr, exited, nil
		}
		select {
		case err := <-exited:
			return "", nil, errors.Join(errors.New("go2rtc exited at start"), err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "", nil, errors.New("go2rtc did not start listening")
}

// liveProxy forwards the player script and the stream WebSocket to go2rtc.
// The inbound Host header is kept, so go2rtc's same-origin check on the
// WebSocket keeps working behind the proxy.
//
// Only the two stream names pass. go2rtc would also take a URL as src and
// fetch it, and with a name parameter even put it in place of a stream.
func liveProxy(addr string) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: addr})
			r.Out.Host = r.In.Host
			r.Out.URL.RawQuery = ""
			if src := r.In.URL.Query().Get("src"); src != "" {
				r.Out.URL.RawQuery = "src=" + src
			}
		},
	}
	return http.StripPrefix("/live", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if src := r.URL.Query().Get("src"); r.URL.Path == "/api/ws" && src != "cam" && src != "cam_sub" {
			http.Error(w, "unknown stream", http.StatusBadRequest)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
}
