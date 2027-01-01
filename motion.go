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
	relook        = 20 * time.Second // a dismissed event is shown to the judge again this often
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
	// silent: delivered without sound or vibration
	sendPhoto(ctx context.Context, caption string, img []byte, buttons [][]button, silent bool) error
	sendText(ctx context.Context, text string, buttons [][]button, silent bool) error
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
	// look judges a snapshot: is it worth an alert, and why. nil: every
	// event is.
	look    func(context.Context, []byte) (bool, string, error)
	tg      alerter // nil: no Telegram
	rec     clips   // nil: no recording
	pageURL string

	mu       sync.Mutex
	events   []event // oldest first
	camErr   string  // last polling error, "" when the camera answers
	paused   bool
	pauseEnd time.Time // zero: until resumed by hand
}

// pause turns motion detection off: no events, clips or alerts. For d, or
// with d zero until resume. It is not kept across a restart, so a forgotten
// pause ends with the next update at the latest.
func (w *watcher) pause(ctx context.Context, d time.Duration) {
	w.mu.Lock()
	w.paused, w.pauseEnd = true, time.Time{}
	if d > 0 {
		w.pauseEnd = time.Now().Add(d)
	}
	text := w.pauseTextLocked()
	w.mu.Unlock()
	log.Printf("motion: detection paused, %s", text)
	w.say(ctx, text)
}

func (w *watcher) resume(ctx context.Context) {
	w.mu.Lock()
	was := w.paused
	w.paused = false
	w.mu.Unlock()
	if was {
		log.Print("motion: detection resumed")
	}
	w.say(ctx, "Motion detection is on")
}

// say puts a pause or a resume into the chat, without a sound, wherever it
// came from: the page, a command or a button. The chat then shows what
// happened and when.
func (w *watcher) say(ctx context.Context, text string) {
	if w.tg == nil {
		return
	}
	if err := w.tg.sendText(ctx, text, pauseButtons, true); err != nil {
		log.Printf("motion: telegram message failed: %v", err)
	}
}

// pauseState reports a pause and when it ends, zero for never. A pause whose
// time is up ends here; ended says so, once.
func (w *watcher) pauseState() (paused bool, until time.Time, ended bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.paused && !w.pauseEnd.IsZero() && !time.Now().Before(w.pauseEnd) {
		w.paused, ended = false, true
		log.Print("motion: the pause is over, detection resumed")
	}
	return w.paused, w.pauseEnd, ended
}

// pauseText says it in words, for Telegram.
func (w *watcher) pauseText() string {
	w.pauseState()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pauseTextLocked()
}

func (w *watcher) pauseTextLocked() string {
	switch {
	case !w.paused:
		return "Motion detection is on"
	case w.pauseEnd.IsZero():
		return "Motion detection is paused until you resume it"
	}
	return "Motion detection is paused until " + w.pauseEnd.Format("15:04")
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
		dismissed                    bool      // the judge saw nothing in this event so far
		lastLook                     time.Time
		clip                         string
		manual                       bool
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
		paused, _, ended := w.pauseState()
		if ended {
			w.say(ctx, "Motion detection is on again")
		}
		if paused {
			on = false
			if inEvent {
				end()
			}
		}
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
				break
			}
			// Sunlight may have started the event and a person may walk in
			// later: keep looking while the motion lasts.
			if dismissed && on && now.Sub(lastLook) >= relook {
				lastLook = now
				if dismissed = w.alert(ctx, now, clip, manual, true); !dismissed {
					lastAlert = now
				}
			}
			if w.rec != nil && now.Sub(lastClip) >= clipRetry {
				// The stream may have dropped. Record the rest of the event
				// as another clip.
				if name, _ := w.rec.active(); name == "" {
					lastClip = now
					w.rec.start(ctx, false)
				}
			}
		case streak >= motionPolls:
			inEvent, started, lastSeen, lastClip = true, now, now, now
			clip, manual, dismissed = "", false, false
			if w.rec != nil {
				if clip = w.rec.start(ctx, false); clip == "" {
					clip, manual = w.rec.active() // a manual recording covers this event
				}
			}
			if now.Sub(lastAlert) >= alertCooldown {
				lastLook = now
				// A dismissed event does not count as an alert: the next
				// event is judged on its own.
				if dismissed = w.alert(ctx, now, clip, manual, false); !dismissed {
					lastAlert = now
				}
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
//
// With a judge, the snapshot is shown to it first. What it dismisses is still
// sent, but silently and with its reason, and alert returns true. again marks
// a later look at an event that was dismissed: it sends nothing unless the
// judge now sees something.
func (w *watcher) alert(ctx context.Context, now time.Time, clip string, kept, again bool) (dismissed bool) {
	img, err := w.snap(ctx)
	if err != nil {
		img = nil
		log.Printf("motion: snapshot failed: %v", err)
	}
	text := "Motion at " + now.Format("15:04:05")
	if img != nil && w.look != nil {
		notify, reason, err := w.look(ctx, img)
		switch {
		case err != nil:
			log.Printf("motion: the AI check failed, alerting anyway: %v", err)
		case !notify:
			dismissed = true
			log.Printf("motion: dismissed by the AI check: %q", reason)
			text = "Probably nothing at " + now.Format("15:04:05") + "\n" + reason
		default:
			text += "\n" + reason
		}
	}
	if dismissed && again {
		return true
	}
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
	if img != nil {
		w.mu.Lock()
		w.events = append(w.events, event{now.UnixMilli(), now.Unix(), img, shrink(img, 320)})
		if len(w.events) > keepEvents {
			w.events = w.events[1:]
		}
		w.mu.Unlock()
	}
	if w.tg == nil {
		return dismissed
	}
	if img != nil {
		if err = w.tg.sendPhoto(ctx, text, img, buttons, dismissed); err == nil {
			return dismissed
		}
		log.Printf("motion: telegram photo failed, sending text: %v", err)
	}
	if err := w.tg.sendText(ctx, text, buttons, dismissed); err != nil {
		log.Printf("motion: telegram message failed: %v", err)
	}
	return dismissed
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

// shrink makes a JPEG about width pixels wide by keeping every nth pixel.
// Crude, but the camera's stills are megabytes and the page shows 20.
func shrink(src []byte, width int) []byte {
	img, err := jpeg.Decode(bytes.NewReader(src))
	if err != nil {
		return src
	}
	b := img.Bounds()
	n := max(1, b.Dx()/width)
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
