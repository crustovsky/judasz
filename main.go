// Judasz: a web page for one Reolink camera. See CLAUDE.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"tailscale.com/tsnet"
)

// redactor replaces secrets in everything that gets logged, including the
// output of go2rtc. It is the safety net behind scrub.
type redactor struct {
	w io.Writer
	r *strings.Replacer
}

func newRedactor(w io.Writer, secrets ...string) redactor {
	var pairs []string
	for _, s := range secrets {
		for _, form := range []string{s, url.QueryEscape(s), strings.ReplaceAll(url.QueryEscape(s), "+", "%20"), url.PathEscape(s), url.UserPassword("", s).String()[1:]} {
			if form != "" {
				pairs = append(pairs, form, "[redacted]")
			}
		}
	}
	return redactor{w, strings.NewReplacer(pairs...)}
}

func (r redactor) Write(p []byte) (int, error) {
	_, err := r.r.WriteString(r.w, string(p))
	return len(p), err
}

func main() {
	env := os.Getenv
	log.SetFlags(0) // `docker compose logs -t` adds the time
	secrets := []string{env("CAM_PASS"), env("TG_TOKEN"), env("ANTHROPIC_API_KEY")}
	// A STREAM_URL may carry another password: hide it as written and decoded.
	if raw := env("STREAM_URL"); raw != "" {
		if _, rest, ok := strings.Cut(raw, "://"); ok {
			if at := strings.LastIndex(rest, "@"); at >= 0 {
				if _, p, ok := strings.Cut(rest[:at], ":"); ok {
					secrets = append(secrets, p)
					if dec, err := url.PathUnescape(p); err == nil {
						secrets = append(secrets, dec)
					}
				}
			}
		}
	}
	log.SetOutput(newRedactor(os.Stderr, secrets...))
	if err := run(env); err != nil {
		log.Fatal("judasz: ", err)
	}
}

func run(env func(string) string) error {
	if env("CAM_USER") == "" || env("CAM_PASS") == "" {
		return errors.New("CAM_USER and CAM_PASS must be set")
	}
	stateDir := env("STATE_DIRECTORY") // set in the Dockerfile
	if stateDir == "" {
		stateDir = "state"
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Join the tailnet before anything else: the page's own address is the
	// default link in alerts, and the tailnet knows where to look for the
	// camera.
	var (
		listener net.Listener
		err      error
		// Where to look for the camera. Asked again on every search: a
		// route may be approved while we wait.
		networks = func() []netip.Prefix { return nil }
		route    = func(addr string) string { return "local" }
	)
	pageURL := env("PAGE_URL")
	if addr := env("LISTEN"); addr != "" {
		// Development, or behind `tailscale serve`: plain HTTP on loopback.
		host, _, _ := net.SplitHostPort(addr)
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return errors.New("LISTEN must be a loopback address such as 127.0.0.1:8099")
		}
		if listener, err = net.Listen("tcp", addr); err != nil {
			return err
		}
		log.Printf("listening on http://%s (loopback only, not on the tailnet)", addr)
	} else {
		ts := &tsnet.Server{Hostname: "judasz", Dir: filepath.Join(stateDir, "tsnet")}
		defer ts.Close()
		if _, err := ts.Up(ctx); err != nil {
			return err
		}
		if listener, err = ts.ListenTLS("tcp", ":443"); err != nil {
			return err
		}
		if domains := ts.CertDomains(); len(domains) > 0 {
			if pageURL == "" {
				pageURL = "https://" + domains[0]
			}
			log.Printf("listening on https://%s", domains[0])
			// Plain http://judasz typed into a browser lands on the real page.
			if plain, err := ts.Listen("tcp", ":80"); err == nil {
				go http.Serve(plain, http.RedirectHandler("https://"+domains[0], http.StatusFound))
			}
		}
		// How a viewer's device reaches this one. A relayed connection is
		// slow, and the usual reason for video that will not start.
		route = func(addr string) string {
			ap, err := netip.ParseAddrPort(addr)
			lc, err2 := ts.LocalClient()
			if err != nil || err2 != nil {
				return ""
			}
			st, err := lc.Status(ctx)
			if err != nil {
				return ""
			}
			for _, peer := range st.Peer {
				if slices.Contains(peer.TailscaleIPs, ap.Addr()) {
					if peer.CurAddr != "" {
						return peer.HostName + ", direct"
					}
					return peer.HostName + ", relayed via " + peer.Relay
				}
			}
			return ""
		}
		// The LANs that subnet routers share with the tailnet.
		networks = func() (shared []netip.Prefix) {
			lc, err := ts.LocalClient()
			if err != nil {
				return nil
			}
			st, err := lc.Status(ctx)
			if err != nil {
				return nil
			}
			for _, peer := range st.Peer {
				if peer.PrimaryRoutes == nil {
					continue
				}
				// Home LANs only. The list also holds single tailnet
				// addresses and exit routes, which are not ours to scan.
				for _, p := range peer.PrimaryRoutes.All() {
					if p.Addr().IsPrivate() && p.Bits() >= 22 && p.Bits() <= 30 {
						shared = append(shared, p)
					}
				}
			}
			return shared
		}
	}

	// Serve from the start. Until the camera is known, the page says so.
	var status atomic.Value
	status.Store("Judasz is starting.")
	var site atomic.Pointer[http.Handler]
	waiting := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Refresh", "10")
		http.Error(w, status.Load().(string), http.StatusServiceUnavailable)
	}))
	site.Store(&waiting)
	srv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*site.Load()).ServeHTTP(w, r) }),
		ReadHeaderTimeout: 10 * time.Second,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	defer srv.Close()

	// CAM_HOST may be the camera's address, a network to search such as
	// 192.168.1.0/24, or empty to search the networks found above.
	camHost := env("CAM_HOST")
	if p, err := netip.ParsePrefix(camHost); err == nil {
		camHost, networks = "", func() []netip.Prefix { return []netip.Prefix{p} }
	}
	find := func() string {
		found := findCameras(ctx, networks(), "80", env("CAM_USER"), env("CAM_PASS"))
		if len(found) > 1 {
			log.Printf("several cameras accept this login, using the first: %v", found)
		}
		return append(found, "")[0]
	}
	searched := camHost == ""
	for searched && camHost == "" {
		if camHost = find(); camHost != "" {
			log.Printf("found the camera at %s", camHost)
			break
		}
		msg := fmt.Sprintf("Looking for the camera. No host in %v accepts the camera login. "+
			"Is the camera on, with HTTP enabled, and its network shared with the tailnet?", networks())
		if msg != status.Load() {
			log.Print(msg)
		}
		status.Store(msg)
		select {
		case <-time.After(30 * time.Second):
		case err := <-failed:
			return err
		case <-ctx.Done():
			return nil
		}
	}

	cam := newCamera(camHost, env("CAM_USER"), env("CAM_PASS"))
	streams, err := cam.serveStreams(ctx)
	if err != nil {
		return err
	}
	if u := env("STREAM_URL"); u != "" {
		streams = map[string]string{"cam": u}
	}
	go2rtcAddr, go2rtcExit, err := startGo2rtc(ctx, stateDir, streams)
	if err != nil {
		return err
	}

	m := newMover(cam.ptz, cam.toPreset, cam.zoomTo)
	presets := &presetStore{path: filepath.Join(stateDir, "presets.json"), cam: cam, m: m}
	if err := presets.load(); err != nil {
		return fmt.Errorf("presets: %w", err)
	}
	w := &watcher{motion: cam.motion, snap: cam.snap, settling: m.settling, pageURL: pageURL}

	// Recording is on when there is a place to put the clips.
	var rec *recorder
	if dir := env("RECORD_DIR"); dir != "" {
		days, err := strconv.Atoi(env("RECORD_DAYS"))
		if err != nil || days < 1 {
			days = 7
		}
		rec, err = newRecorder(dir, "http://"+go2rtcAddr+"/api/stream.mp4?src=cam", time.Duration(days)*24*time.Hour)
		if err != nil {
			return fmt.Errorf("RECORD_DIR is not writable: %w", err)
		}
		w.rec = rec
		go rec.cleanup(ctx)
		log.Printf("recording motion to %s, clips are deleted after %d days unless kept", dir, days)
	}

	if env("TG_TOKEN") != "" && env("TG_CHAT") != "" {
		tg := newTelegram(env("TG_TOKEN"), env("TG_CHAT"))
		w.tg = tg
		var keep func(string) error
		if rec != nil {
			keep = rec.keep
		}
		go tg.listen(ctx, keep, w)
	} else {
		log.Print("TG_TOKEN or TG_CHAT not set: no Telegram alerts")
	}
	if key := env("ANTHROPIC_API_KEY"); key != "" {
		j := newJudge(key, env("AI_MODEL"))
		w.look = j.look
		log.Printf("motion snapshots are checked by %s before an alert makes a sound", j.model)
	}
	moverDone := make(chan struct{})
	go func() { m.run(ctx); close(moverDone) }()
	go w.run(ctx)

	// A camera that was found by searching may get a new address from DHCP.
	// When it stops answering, search again, and restart if it has moved.
	moved := make(chan string, 1)
	go func() {
		for silent := 0; searched; {
			select {
			case <-time.After(time.Minute):
			case <-ctx.Done():
				return
			}
			if _, camErr := w.state(); camErr == "" {
				silent = 0
			} else if silent++; silent%5 == 0 {
				if now := find(); now != "" && now != camHost {
					moved <- now
					return
				}
			}
		}
	}()

	site0 := newHandler(m, cam.zoom, w, rec, presets, liveProxy(go2rtcAddr), len(streams) > 1)
	var ready http.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/live/api/ws" {
			site0.ServeHTTP(rw, r)
			return
		}
		start, src := time.Now(), r.URL.Query().Get("src")
		log.Printf("viewer on %q (%s)", src, route(r.RemoteAddr))
		site0.ServeHTTP(rw, r)
		log.Printf("viewer on %q left after %s (%s)", src, time.Since(start).Round(time.Second), route(r.RemoteAddr))
	})
	site.Store(&ready)

	select {
	case <-ctx.Done():
		err = nil
	case err = <-failed:
	case addr := <-moved:
		err = fmt.Errorf("the camera moved to %s, restarting", addr)
	case e := <-go2rtcExit:
		if ctx.Err() == nil {
			// Docker restarts the container, and go2rtc with it.
			err = errors.Join(errors.New("go2rtc exited"), e)
		}
	}
	cancel()
	srv.Close()
	<-moverDone // the camera has been told to stop
	bye, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	cam.logout(bye)
	return err
}
