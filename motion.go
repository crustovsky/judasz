package main

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"log"
	"sync"
	"time"
)

const (
	pollInterval  = 2 * time.Second
	motionPolls   = 2 // polls in a row that must show motion to start an event
	errorBackoff  = 30 * time.Second
	alertCooldown = 120 * time.Second
	eventQuiet    = 10 * time.Second // an event ends after this long without motion
	eventMaxLen   = 5 * time.Minute  // or here; lasting motion starts a new event
	clipRetry     = 10 * time.Second // a clip that ended early is started again this often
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
	sendPhoto(ctx context.Context, caption string, img []byte, buttons [][]button) error
	sendText(ctx context.Context, text string, buttons [][]button) error
}

// clips is the recorder, as the watcher sees it.
type clips interface {
	start(ctx context.Context, manual bool) string
	stop(manual bool)
	active() (name string, manual bool)
}

// watcher polls the camera for motion and raises alerts.
type watcher struct {
	motion   func(context.Context) (bool, error)
	snap     func(context.Context) ([]byte, error)
	settling func() bool
	tg       alerter // nil: no Telegram
	rec      clips   // nil: no recording
	pageURL  string

	mu     sync.Mutex
	events []event // oldest first
	camErr string  // last polling error, "" when the camera answers
}

// run polls for motion. Motion starts an event: one clip, and an alert unless
// one went out in the last two minutes. The event lasts until the motion has
// been gone for a while.
func (w *watcher) run(ctx context.Context) {
	var (
		inEvent                      bool
		streak                       int // polls in a row with motion that counts
		started, lastSeen, lastAlert time.Time
		lastClip                     time.Time // when recording was last started
	)
	end := func() {
		inEvent = false
		if w.rec != nil {
			w.rec.stop(false)
		}
	}
	defer end()
	for ctx.Err() == nil {
		wait := pollInterval
		on, err := w.motion(ctx)
		w.setCamErr(err)
		now := time.Now()
		// One poll with motion is often a flicker: a light, the infrared
		// switching, a reflection.
		if err == nil && on && !w.settling() {
			streak++
		} else {
			streak = 0
		}
		switch {
		case err != nil:
			wait = errorBackoff
			end()
		case inEvent:
			if on {
				lastSeen = now
			}
			if now.Sub(lastSeen) >= eventQuiet || now.Sub(started) >= eventMaxLen {
				end()
			} else if w.rec != nil && now.Sub(lastClip) >= clipRetry {
				// The stream may have dropped. Record the rest of the event
				// as another clip.
				if name, _ := w.rec.active(); name == "" {
					lastClip = now
					w.rec.start(ctx, false)
				}
			}
		case streak >= motionPolls:
			inEvent, started, lastSeen, lastClip = true, now, now, now
			var clip string
			manual := false
			if w.rec != nil {
				if clip = w.rec.start(ctx, false); clip == "" {
					clip, manual = w.rec.active() // a manual recording covers this event
				}
			}
			if now.Sub(lastAlert) >= alertCooldown {
				lastAlert = now
				w.alert(ctx, now, clip, manual)
			}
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

// alert sends the snapshot with the page's address, which Telegram turns into
// a link, and buttons: open the live page, open the clip, keep the clip.
func (w *watcher) alert(ctx context.Context, now time.Time, clip string, kept bool) {
	text := "Motion at " + now.Format("15:04:05")
	var buttons [][]button
	if w.pageURL != "" {
		text += "\n" + w.pageURL
		buttons = [][]button{{{Text: "Live", URL: w.pageURL}}}
		if clip != "" {
			buttons[0] = append(buttons[0], button{Text: "Clip", URL: w.pageURL + "/api/rec/" + clip})
		}
	}
	if clip != "" && !kept {
		buttons = append(buttons, []button{{Text: "Keep recording", Data: "keep:" + clip}})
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
		if err = w.tg.sendPhoto(ctx, text, img, buttons); err == nil {
			return
		}
		log.Printf("motion: telegram photo failed, sending text: %v", err)
	}
	if err := w.tg.sendText(ctx, text, buttons); err != nil {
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
