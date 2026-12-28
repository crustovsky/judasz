package main

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strconv"
	"time"
)

//go:embed static
var staticFiles embed.FS

// newHandler builds the whole site. live serves /live/, the go2rtc proxy.
// hasSub tells the page that a low bandwidth stream exists.
func newHandler(m *mover, w *watcher, live http.Handler, hasSub bool) http.Handler {
	mux := http.NewServeMux()

	static, _ := fs.Sub(staticFiles, "static")
	files := http.FileServerFS(static)
	mux.HandleFunc("GET /", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(rw, r)
	})

	// Only what the page needs from go2rtc. Its allow_paths setting is the
	// second lock on the API that would reveal the camera password.
	mux.Handle("GET /live/video-rtc.js", live)
	mux.Handle("GET /live/api/ws", live)

	mux.HandleFunc("POST /api/ptz", func(rw http.ResponseWriter, r *http.Request) {
		op, press := r.FormValue("op"), r.FormValue("press")
		if press == "" || (op != "Stop" && !ptzOps[op]) {
			http.Error(rw, "bad request", http.StatusBadRequest)
			return
		}
		// Not tied to the request's lifetime: a Stop sent while the page is
		// closing must still be delivered.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 4*time.Second)
		defer cancel()
		var err error
		if op == "Stop" {
			err = m.release(ctx, press)
		} else {
			err = m.hold(ctx, op, press)
		}
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadGateway)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /api/state", func(rw http.ResponseWriter, r *http.Request) {
		events, camErr := w.state()
		rw.Header().Set("Content-Type", "application/json")
		rw.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(rw).Encode(map[string]any{"events": events, "cameraError": camErr, "sub": hasSub})
	})

	// /api/snap/<id> is the full snapshot, /api/snap/<id>?thumb the small one.
	mux.HandleFunc("GET /api/snap/{id}", func(rw http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		events, _ := w.state()
		for _, e := range events {
			if e.ID == id {
				rw.Header().Set("Content-Type", "image/jpeg")
				rw.Header().Set("Cache-Control", "private, max-age=86400, immutable")
				if r.URL.Query().Has("thumb") {
					rw.Write(e.thumb)
				} else {
					rw.Write(e.jpeg)
				}
				return
			}
		}
		http.NotFound(rw, r)
	})

	return http.NewCrossOriginProtection().Handler(mux)
}
