package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"time"
)

//go:embed static
var staticFiles embed.FS

// newHandler builds the whole site. live serves /live/, the go2rtc proxy.
// zoom reads the camera's zoom level. hasSub tells the page that a low bandwidth stream exists. rec is nil when
// recording is off.
func newHandler(m *mover, zoom func(context.Context) (int, error), w *watcher, rec *recorder, presets *presetStore, live http.Handler, hasSub bool) http.Handler {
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

	// The zoom level: GET reads it from the camera, POST with pos sets it.
	mux.HandleFunc("GET /api/zoom", func(rw http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		pos, err := zoom(ctx)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadGateway)
			return
		}
		rw.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(rw).Encode(map[string]int{"pos": pos, "max": maxZoom})
	})
	mux.HandleFunc("POST /api/zoom", func(rw http.ResponseWriter, r *http.Request) {
		pos, err := strconv.Atoi(r.FormValue("pos"))
		if err != nil || pos < 0 || pos > maxZoom {
			http.Error(rw, "bad request", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		if err := m.zoomTo(ctx, pos); err != nil {
			http.Error(rw, err.Error(), http.StatusBadGateway)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /api/state", func(rw http.ResponseWriter, r *http.Request) {
		events, camErr := w.state()
		rw.Header().Set("Content-Type", "application/json")
		rw.Header().Set("Cache-Control", "no-store")
		state := map[string]any{"events": events, "cameraError": camErr, "sub": hasSub, "presets": presets.all()}
		if paused, until, _ := w.pauseState(); paused {
			state["paused"] = map[string]any{"until": max(0, until.Unix())} // 0: until resumed
		}
		if rec != nil {
			name, manual := rec.active()
			state["clips"] = rec.list()
			state["recording"] = map[string]any{"name": name, "manual": manual}
		}
		json.NewEncoder(rw).Encode(state)
	})

	// For a monitor: 200 while the camera answers, 503 with the reason when
	// it does not.
	mux.HandleFunc("GET /api/health", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Cache-Control", "no-store")
		if _, camErr := w.state(); camErr != "" {
			http.Error(rw, "camera is not answering: "+camErr, http.StatusServiceUnavailable)
			return
		}
		io.WriteString(rw, "ok\n")
	})

	// Motion detection: op=pause, with minutes or without for "until
	// resumed", and op=resume.
	mux.HandleFunc("POST /api/detect", func(rw http.ResponseWriter, r *http.Request) {
		minutes, err := strconv.Atoi(r.FormValue("minutes"))
		switch op := r.FormValue("op"); {
		case op == "resume":
			w.resume(r.Context())
		case op == "pause" && r.FormValue("minutes") == "":
			w.pause(r.Context(), 0)
		case op == "pause" && err == nil && minutes > 0 && minutes <= 24*60:
			w.pause(r.Context(), time.Duration(minutes)*time.Minute)
		default:
			http.Error(rw, "bad request", http.StatusBadRequest)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})

	// Presets: op=save with a name, op=go, op=rename with a name, op=delete.
	mux.HandleFunc("POST /api/preset", func(rw http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		id, _ := strconv.Atoi(r.FormValue("id"))
		var err error
		switch r.FormValue("op") {
		case "save":
			err = presets.add(ctx, r.FormValue("name"))
		case "go":
			err = presets.goTo(ctx, id)
		case "rename":
			err = presets.rename(id, r.FormValue("name"))
		case "delete":
			err = presets.remove(ctx, id)
		default:
			err = errors.New("bad request")
		}
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadGateway)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})

	// The page reports a failed stream here, with what its video element
	// knows. The server cannot see that side otherwise.
	mux.HandleFunc("POST /api/report", func(rw http.ResponseWriter, r *http.Request) {
		text, _ := io.ReadAll(io.LimitReader(r.Body, 1500))
		log.Printf("page: %q", text)
		rw.WriteHeader(http.StatusNoContent)
	})

	if rec != nil {
		// Manual recording: op=start or op=stop.
		mux.HandleFunc("POST /api/record", func(rw http.ResponseWriter, r *http.Request) {
			switch r.FormValue("op") {
			case "start":
				// Not the request's context: the clip outlives the request.
				if rec.start(context.WithoutCancel(r.Context()), true) == "" {
					http.Error(rw, "a clip is being recorded already", http.StatusConflict)
					return
				}
			case "stop":
				rec.stop(true)
			default:
				http.Error(rw, "bad request", http.StatusBadRequest)
				return
			}
			rw.WriteHeader(http.StatusNoContent)
		})

		// A clip: GET plays it, POST with op=keep or op=delete changes it.
		mux.HandleFunc("GET /api/rec/{name}", func(rw http.ResponseWriter, r *http.Request) {
			path := rec.path(r.PathValue("name"))
			if path == "" {
				http.NotFound(rw, r)
				return
			}
			rw.Header().Set("Content-Type", "video/mp4")
			http.ServeFile(rw, r, path)
		})
		mux.HandleFunc("POST /api/rec/{name}", func(rw http.ResponseWriter, r *http.Request) {
			var err error
			switch r.FormValue("op") {
			case "keep":
				err = rec.keep(r.PathValue("name"))
			case "delete":
				err = rec.remove(r.PathValue("name"))
			default:
				http.Error(rw, "bad request", http.StatusBadRequest)
				return
			}
			if err != nil {
				http.Error(rw, err.Error(), http.StatusNotFound)
				return
			}
			rw.WriteHeader(http.StatusNoContent)
		})
	}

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

	// Small request bodies only, and no other site may show the page in a
	// frame, where it could trick someone into pressing its buttons.
	site := http.MaxBytesHandler(mux, 64<<10)
	return http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("X-Frame-Options", "DENY")
		rw.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		site.ServeHTTP(rw, r)
	}))
}
