package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	pollInterval  = 2 * time.Second
	errorBackoff  = 30 * time.Second
	alertCooldown = 120 * time.Second
	keepEvents    = 20
)

// event is one motion snapshot. Events live in memory only.
type event struct {
	ID    int64 `json:"id"`
	Time  int64 `json:"time"` // unix seconds
	jpeg  []byte
	thumb []byte
}

type alerter interface {
	sendPhoto(ctx context.Context, caption string, img []byte) error
	sendText(ctx context.Context, text string) error
}

// watcher polls the camera for motion and raises alerts.
type watcher struct {
	motion   func(context.Context) (bool, error)
	snap     func(context.Context) ([]byte, error)
	settling func() bool
	tg       alerter // nil: no Telegram
	pageURL  string

	mu     sync.Mutex
	events []event // oldest first
	camErr string  // last polling error, "" when the camera answers
}

func (w *watcher) run(ctx context.Context) {
	var lastAlert time.Time
	for ctx.Err() == nil {
		wait := pollInterval
		on, err := w.motion(ctx)
		w.setCamErr(err)
		if err != nil {
			wait = errorBackoff
		} else if on && !w.settling() && time.Since(lastAlert) >= alertCooldown {
			lastAlert = time.Now()
			w.alert(ctx, lastAlert)
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
	}
}

func (w *watcher) setCamErr(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	w.mu.Lock()
	changed := (msg == "") != (w.camErr == "")
	w.camErr = msg
	w.mu.Unlock()
	if changed && err != nil {
		log.Printf("motion: camera not answering: %v", err)
	} else if changed {
		log.Print("motion: camera is answering again")
	}
}

func (w *watcher) alert(ctx context.Context, now time.Time) {
	text := "Motion at " + now.Format("15:04:05")
	if w.pageURL != "" {
		text += "\n" + w.pageURL
	}
	img, err := w.snap(ctx)
	if err != nil {
		img = nil
		log.Printf("motion: snapshot failed: %v", err)
	} else {
		w.mu.Lock()
		w.events = append(w.events, event{now.UnixMilli(), now.Unix(), img, thumbnail(img)})
		if len(w.events) > keepEvents {
			w.events = w.events[1:]
		}
		w.mu.Unlock()
	}
	if w.tg == nil {
		return
	}
	if img != nil {
		if err = w.tg.sendPhoto(ctx, text, img); err == nil {
			return
		}
		log.Printf("motion: telegram photo failed, sending text: %v", err)
	}
	if err := w.tg.sendText(ctx, text); err != nil {
		log.Printf("motion: telegram message failed: %v", err)
	}
}

// state returns the events, newest first, and the camera error if any.
func (w *watcher) state() ([]event, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]event, len(w.events))
	for i, e := range w.events {
		out[len(out)-1-i] = e
	}
	return out, w.camErr
}

// thumbnail shrinks a JPEG to about 320 pixels wide by keeping every nth
// pixel. Crude, but the camera's stills are megabytes and the page shows 20.
func thumbnail(src []byte) []byte {
	img, err := jpeg.Decode(bytes.NewReader(src))
	if err != nil {
		return src
	}
	b := img.Bounds()
	n := max(1, b.Dx()/320)
	small := image.NewRGBA(image.Rect(0, 0, b.Dx()/n, b.Dy()/n))
	for y := range small.Rect.Dy() {
		for x := range small.Rect.Dx() {
			small.Set(x, y, img.At(b.Min.X+x*n, b.Min.Y+y*n))
		}
	}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, small, &jpeg.Options{Quality: 70}) != nil {
		return src
	}
	return buf.Bytes()
}

// telegram sends alerts. The bot token is part of every URL, so errors are
// scrubbed like the camera's.
type telegram struct {
	base, chat string // base is "https://api.telegram.org/bot<token>"
	hc         *http.Client
}

func newTelegram(token, chat string) *telegram {
	return &telegram{"https://api.telegram.org/bot" + token, chat, &http.Client{Timeout: 30 * time.Second}}
}

func (t *telegram) sendText(ctx context.Context, text string) error {
	form := url.Values{"chat_id": {t.chat}, "text": {text}}
	return t.post(ctx, "sendMessage", "application/x-www-form-urlencoded", bytes.NewBufferString(form.Encode()))
}

func (t *telegram) sendPhoto(ctx context.Context, caption string, img []byte) error {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("chat_id", t.chat)
	mw.WriteField("caption", caption)
	part, _ := mw.CreateFormFile("photo", "motion.jpg")
	part.Write(img)
	mw.Close()
	return t.post(ctx, "sendPhoto", mw.FormDataContentType(), &body)
}

func (t *telegram) post(ctx context.Context, method, contentType string, body io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, "POST", t.base+"/"+method, body)
	if err != nil {
		return errors.New("bad telegram address")
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := t.hc.Do(req)
	if err != nil {
		return scrub(err)
	}
	defer resp.Body.Close()
	var reply struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply)
	if !reply.OK {
		return fmt.Errorf("telegram: %s: HTTP %d %s", method, resp.StatusCode, reply.Description)
	}
	return nil
}
