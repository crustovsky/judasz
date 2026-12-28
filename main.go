// Judasz: a web page for one Reolink camera. See CLAUDE.md.
package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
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
	if env("CAM_HOST") == "" || env("CAM_USER") == "" || env("CAM_PASS") == "" {
		return errors.New("CAM_HOST, CAM_USER and CAM_PASS must be set")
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

	cam := newCamera(env("CAM_HOST"), env("CAM_USER"), env("CAM_PASS"))
	streams := map[string]string{"cam": cam.streamURL("main"), "cam_sub": cam.streamURL("sub")}
	if u := env("STREAM_URL"); u != "" {
		streams = map[string]string{"cam": u}
	}
	go2rtcAddr, go2rtcExit, err := startGo2rtc(ctx, stateDir, streams)
	if err != nil {
		return err
	}

	// Join the tailnet before anything else: the page's own address is the
	// default link in alerts.
	var listener net.Listener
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
