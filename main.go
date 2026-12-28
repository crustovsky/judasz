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
	"strings"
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
		for _, form := range []string{s, url.QueryEscape(s), esc(s), url.PathEscape(s), url.UserPassword("", s).String()[1:]} {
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
	log.SetOutput(newRedactor(os.Stderr, env("CAM_PASS"), env("TG_TOKEN"), env("TS_AUTHKEY")))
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
		search   []netip.Prefix // where to look for the camera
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
		// The LANs that subnet routers share with the tailnet.
		if lc, err := ts.LocalClient(); err == nil {
			if st, err := lc.Status(ctx); err == nil {
				for _, peer := range st.Peer {
					if peer.PrimaryRoutes != nil {
						search = append(search, peer.PrimaryRoutes.AsSlice()...)
					}
				}
			}
		}
	}

	// CAM_HOST may be the camera's address, a network to search such as
	// 192.168.1.0/24, or empty to search the networks found above.
	camHost := env("CAM_HOST")
	if p, err := netip.ParsePrefix(camHost); err == nil {
		camHost, search = "", []netip.Prefix{p}
	}
	find := func() string {
		found := findCameras(ctx, search, "80", env("CAM_USER"), env("CAM_PASS"))
		if len(found) > 1 {
			log.Printf("several cameras accept this login, using the first: %v", found)
		}
		return append(found, "")[0]
	}
	searched := camHost == ""
	for searched && camHost == "" {
		if len(search) == 0 {
			return errors.New("CAM_HOST is not set and the tailnet shares no network to search")
		}
		if camHost = find(); camHost != "" {
			log.Printf("found the camera at %s", camHost)
			break
		}
		log.Printf("no camera accepts the login in %v, trying again in 30 s. Is it on, with HTTP enabled?", search)
		select {
		case <-time.After(30 * time.Second):
		case <-ctx.Done():
			return nil
		}
	}

	cam := newCamera(camHost, env("CAM_USER"), env("CAM_PASS"))
	streams := map[string]string{"cam": cam.streamURL("main"), "cam_sub": cam.streamURL("sub")}
	if u := env("STREAM_URL"); u != "" {
		streams = map[string]string{"cam": u}
	}
	go2rtcAddr, go2rtcExit, err := startGo2rtc(ctx, stateDir, streams)
	if err != nil {
		return err
	}

	m := newMover(cam.ptz)
	w := &watcher{motion: cam.motion, snap: cam.snap, settling: m.settling, pageURL: pageURL}
	if env("TG_TOKEN") != "" && env("TG_CHAT") != "" {
		w.tg = newTelegram(env("TG_TOKEN"), env("TG_CHAT"))
	} else {
		log.Print("TG_TOKEN or TG_CHAT not set: no Telegram alerts")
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

	srv := &http.Server{
		Handler:           newHandler(m, w, liveProxy(go2rtcAddr), len(streams) > 1),
		ReadHeaderTimeout: 10 * time.Second,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()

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
	return err
}
