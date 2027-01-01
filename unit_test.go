package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakePTZ records the commands a mover sends and fails on request.
type fakePTZ struct {
	mu   sync.Mutex
	ops  []string
	fail map[string]int // op -> number of calls that still fail
}

func (f *fakePTZ) ptz(_ context.Context, op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, op)
	if f.fail[op] > 0 {
		f.fail[op]--
		return errors.New("camera says no")
	}
	return nil
}

func (f *fakePTZ) toPreset(ctx context.Context, id int) error {
	return f.ptz(ctx, "ToPos")
}

func (f *fakePTZ) zoomTo(ctx context.Context, pos int) error {
	return f.ptz(ctx, "Zoom"+strconv.Itoa(pos))
}

func (f *fakePTZ) take() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := strings.Join(f.ops, " ")
	f.ops = nil
	return s
}

// moverTest runs fn against a started mover inside a fake clock. The Stop
// that the mover sends at startup is already consumed.
func moverTest(t *testing.T, fail map[string]int, fn func(ctx context.Context, m *mover, cam *fakePTZ, cancel func())) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cam := &fakePTZ{fail: fail}
		m := newMover(cam.ptz, cam.toPreset, cam.zoomTo)
		done := make(chan struct{})
		go func() { m.run(ctx); close(done) }()
		synctest.Wait()
		if got := cam.take(); got != "Stop" {
			t.Fatalf("startup sent %q, want Stop", got)
		}
		fn(ctx, m, cam, cancel)
		cancel()
		<-done
	})
}

func expect(t *testing.T, cam *fakePTZ, want string) {
	t.Helper()
	synctest.Wait()
	if got := cam.take(); got != want {
		t.Fatalf("camera got %q, want %q", got, want)
	}
}

func TestPTZStopsWhenRepeatsEnd(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		for range 10 { // held for 1.5 s
			if err := m.hold(ctx, "Left", "a"); err != nil {
				t.Fatal(err)
			}
			time.Sleep(150 * time.Millisecond)
		}
		expect(t, cam, "Left") // one command, however many repeats
		time.Sleep(holdTimeout - 150*time.Millisecond - time.Millisecond)
		expect(t, cam, "")
		time.Sleep(time.Millisecond)
		expect(t, cam, "Stop")
	})
}

func TestPTZRelease(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		m.hold(ctx, "Up", "a")
		m.release(ctx, "a")
		expect(t, cam, "Up Stop")
		// A repeat that was overtaken by its release must not restart the move.
		m.hold(ctx, "Up", "a")
		time.Sleep(time.Second)
		expect(t, cam, "")
		// A new press works.
		m.hold(ctx, "Up", "b")
		m.release(ctx, "b")
		expect(t, cam, "Up Stop")
	})
}

func TestPTZChangeOfDirectionStopsFirst(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		m.hold(ctx, "Left", "a")
		m.hold(ctx, "ZoomInc", "b")
		m.release(ctx, "b")
		expect(t, cam, "Left Stop ZoomInc Stop")
	})
}

func TestPTZStopsAfterFailedMove(t *testing.T) {
	moverTest(t, map[string]int{"Right": 1}, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		if err := m.hold(ctx, "Right", "a"); err == nil {
			t.Fatal("hold reported success for a failed move")
		}
		expect(t, cam, "Right Stop")
	})
}

func TestPTZRetriesStopUntilConfirmed(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		m.hold(ctx, "Down", "a")
		cam.mu.Lock()
		cam.fail = map[string]int{"Stop": 3}
		cam.mu.Unlock()
		go m.release(ctx, "a")
		time.Sleep(10 * time.Second)
		expect(t, cam, "Down Stop Stop Stop Stop")
		if m.busy.Load() {
			t.Fatal("still busy after a confirmed stop")
		}
	})
}

func TestPTZStopsOnShutdown(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, cancel func()) {
		m.hold(ctx, "Left", "a")
		cancel()
		expect(t, cam, "Left Stop")
	})
}

func TestPresetArrivesFromTheSavedSide(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		for approach, past := range map[string]string{"Left": "Right", "Right": "Left"} {
			if err := m.goTo(ctx, 3, approach); err != nil {
				t.Fatal(err)
			}
			expect(t, cam, "ToPos")
			time.Sleep(presetTravel - time.Millisecond)
			expect(t, cam, "") // the dead man's timer leaves a preset move alone
			time.Sleep(time.Millisecond)
			expect(t, cam, past)
			time.Sleep(presetNudge)
			expect(t, cam, "Stop ToPos")
			if !m.settling() {
				t.Fatal("not settling on the way back")
			}
			time.Sleep(presetReturn + settleTime - time.Millisecond)
			if !m.settling() || m.panned() != approach {
				t.Fatalf("settling %v, panned %s just before the end", m.settling(), m.panned())
			}
			time.Sleep(time.Millisecond)
			if m.settling() {
				t.Fatal("still settling")
			}
			expect(t, cam, "")
		}
	})
}

func TestPresetGivesWayToAButton(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, cancel func()) {
		// At every stage of the move.
		for _, after := range []time.Duration{time.Second, presetTravel + presetNudge/2, presetTravel + presetNudge + time.Second} {
			m.goTo(ctx, 3, "Left")
			time.Sleep(after)
			cam.take()
			m.hold(ctx, "Up", after.String())
			expect(t, cam, "Stop Up")
			time.Sleep(time.Minute)
			expect(t, cam, "Stop") // the dead man's timer, and nothing more of the preset
			if m.settling() {
				t.Fatal("settling a minute later")
			}
		}
		// A late release of an earlier press does not disturb the move.
		m.goTo(ctx, 3, "Left")
		m.release(ctx, time.Second.String())
		expect(t, cam, "ToPos")
		// Shutdown stops the camera.
		cancel()
		expect(t, cam, "Stop")
	})
}

// At shutdown a failing Stop is retried for a few seconds, not once.
func TestShutdownKeepsStopping(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, cancel func()) {
		m.hold(ctx, "Left", "a")
		cam.take()
		cam.mu.Lock()
		cam.fail = map[string]int{"Stop": 3}
		cam.mu.Unlock()
		cancel()
		time.Sleep(shutdownStop)
		expect(t, cam, "Stop Stop Stop Stop")
	})
}

func TestZoomToALevel(t *testing.T) {
	moverTest(t, map[string]int{"Zoom9": 1}, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		// The camera ends this move itself: no Stop, but motion is ignored
		// while it zooms and focuses.
		time.Sleep(time.Minute)
		if err := m.zoomTo(ctx, 20); err != nil {
			t.Fatal(err)
		}
		expect(t, cam, "Zoom20")
		if !m.settling() {
			t.Fatal("not settling after a zoom")
		}
		time.Sleep(time.Minute)
		expect(t, cam, "")
		// It takes over from a held button and from a move to a preset.
		m.hold(ctx, "Left", "a")
		m.zoomTo(ctx, 5)
		expect(t, cam, "Left Stop Zoom5")
		m.goTo(ctx, 3, "Left")
		m.zoomTo(ctx, 6)
		time.Sleep(time.Minute)
		expect(t, cam, "ToPos Stop Zoom6")
		if err := m.zoomTo(ctx, 9); err == nil {
			t.Fatal("no error")
		}
		cam.take()
	})
}

func TestPresetFailures(t *testing.T) {
	moverTest(t, map[string]int{"ToPos": 3, "Right": 1}, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		if err := m.goTo(ctx, 3, "Left"); err == nil {
			t.Fatal("no error")
		}
		expect(t, cam, "ToPos Stop ToPos Stop")
		if err := m.goTo(ctx, 3, "Left"); err != nil {
			t.Fatal(err) // the second attempt got through
		}
		time.Sleep(presetTravel)
		expect(t, cam, "ToPos Stop ToPos Right Stop") // the step failed: stop, and leave it there
		time.Sleep(time.Minute)
		expect(t, cam, "")
		if m.settling() {
			t.Fatal("settling a minute later")
		}
	})
}

func TestPanDirectionIsRemembered(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		for _, op := range []string{"Right", "Up", "ZoomInc", "Left", "Down"} {
			m.hold(ctx, op, op)
			m.release(ctx, op)
		}
		if m.panned() != "Left" {
			t.Fatalf("panned %s", m.panned())
		}
	})
}

func TestPTZSettling(t *testing.T) {
	moverTest(t, nil, func(ctx context.Context, m *mover, cam *fakePTZ, _ func()) {
		time.Sleep(settleTime)
		if m.settling() {
			t.Fatal("settling while idle")
		}
		m.hold(ctx, "Left", "a")
		m.release(ctx, "a")
		time.Sleep(settleTime - time.Second)
		if !m.settling() {
			t.Fatal("not settling 9 s after a move")
		}
		time.Sleep(time.Second)
		if m.settling() {
			t.Fatal("still settling 10 s after a move")
		}
	})
}

// fakeAlerts is a camera, a Telegram and a recorder for the watcher.
type fakeAlerts struct {
	mu                        sync.Mutex
	motionOn, settling        bool
	motionErr, snapErr, tgErr error
	polls                     []time.Duration // since start
	sent                      []string        // "photo@120s" or "text@120s", "silent photo@2s"
	captions                  []string        // of the photos
	buttons                   [][][]button    // of each message sent
	clips                     []string        // "start@0s", "stop@30s"
	manualClip                string          // a manual recording in progress
	begin                     time.Time
	nothing                   bool  // what the judge says
	lookErr                   error // or that it fails
	looks                     int
}

func (f *fakeAlerts) look(context.Context, []byte) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.looks++
	if f.nothing {
		return false, "Empty room", f.lookErr
	}
	return true, "A person", f.lookErr
}

func quiet(silent bool) string {
	if silent {
		return "silent "
	}
	return ""
}

func (f *fakeAlerts) start(_ context.Context, manual bool) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.manualClip != "" {
		return ""
	}
	f.clips = append(f.clips, "start@"+f.since().String())
	return fmt.Sprintf("clip%d.mp4", len(f.clips))
}

func (f *fakeAlerts) stop(manual bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := len(f.clips); n > 0 && strings.HasPrefix(f.clips[n-1], "start") {
		f.clips = append(f.clips, "stop@"+f.since().String())
	}
}

func (f *fakeAlerts) active() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := len(f.clips); f.manualClip == "" && n > 0 && strings.HasPrefix(f.clips[n-1], "start") {
		return fmt.Sprintf("clip%d.mp4", n), false
	}
	return f.manualClip, f.manualClip != ""
}

func (f *fakeAlerts) since() time.Duration { return time.Since(f.begin).Round(time.Second) }

func (f *fakeAlerts) motion(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.polls = append(f.polls, f.since())
	return f.motionOn, f.motionErr
}

func (f *fakeAlerts) snap(context.Context) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []byte{0xFF, 0xD8, 1}, f.snapErr
}

func (f *fakeAlerts) sendPhoto(_ context.Context, caption string, _ []byte, buttons [][]button, silent bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tgErr != nil {
		return f.tgErr
	}
	f.buttons = append(f.buttons, buttons)
	f.sent = append(f.sent, quiet(silent)+"photo@"+f.since().String())
	f.captions = append(f.captions, caption)
	return nil
}

func (f *fakeAlerts) sendText(_ context.Context, text string, buttons [][]button, silent bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buttons = append(f.buttons, buttons)
	f.sent = append(f.sent, quiet(silent)+"text@"+f.since().String())
	return nil
}

func (f *fakeAlerts) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// watcherTest starts a watcher inside a fake clock. setup prepares the fakes
// before the first poll, which happens at 0s.
func watcherTest(t *testing.T, setup func(f *fakeAlerts), fn func(f *fakeAlerts, w *watcher)) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f := &fakeAlerts{begin: time.Now()}
		w := &watcher{motion: f.motion, snap: f.snap, tg: f, rec: f, pageURL: "https://judasz.example",
			settling: func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.settling }}
		setup(f)
		go w.run(ctx)
		fn(f, w)
	})
}

func (f *fakeAlerts) expectSent(t *testing.T, want ...string) {
	t.Helper()
	synctest.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.sent, want) {
		t.Fatalf("sent %v, want %v", f.sent, want)
	}
}

// Motion that never ends is cut into events of five minutes, each with its
// own clip and alert.
func TestLastingMotion(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn = true }, func(f *fakeAlerts, w *watcher) {
		time.Sleep(11 * time.Minute)
		f.expectSent(t, "photo@2s", "photo@5m4s", "photo@10m6s")
		if want := []string{"start@2s", "stop@5m2s", "start@5m4s", "stop@10m4s", "start@10m6s"}; !slices.Equal(f.clips, want) {
			t.Fatalf("clips %v, want %v", f.clips, want)
		}
		if events, _ := w.state(); len(events) != 3 || events[0].Time < events[2].Time {
			t.Fatalf("events = %v, want 3, newest first", events)
		}
	})
}

func TestNoAlertWithoutMotion(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) {}, func(f *fakeAlerts, w *watcher) {
		time.Sleep(10 * time.Minute)
		f.expectSent(t)
		if n := len(f.polls); n != 301 {
			t.Fatalf("%d polls in 10 minutes, want 301", n)
		}
	})
}

// Motion seen by one poll only is a flicker, not an event.
func TestNoAlertForAFlicker(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn = true }, func(f *fakeAlerts, w *watcher) {
		for range 5 {
			time.Sleep(time.Second)
			f.set(func() { f.motionOn = false })
			time.Sleep(3 * time.Second)
			f.set(func() { f.motionOn = true })
		}
		f.set(func() { f.motionOn = false })
		time.Sleep(time.Minute)
		f.expectSent(t)
		if len(f.clips) != 0 {
			t.Fatalf("clips %v, want none", f.clips)
		}
	})
}

func TestNoAlertWhileCameraMoves(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn, f.settling = true, true }, func(f *fakeAlerts, w *watcher) {
		time.Sleep(61 * time.Second)
		f.expectSent(t)
		f.set(func() { f.settling = false })
		time.Sleep(4 * time.Second)
		f.expectSent(t, "photo@1m4s")
	})
}

func TestPollBacksOffAfterError(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionErr = errors.New("down") }, func(f *fakeAlerts, w *watcher) {
		time.Sleep(61 * time.Second)
		synctest.Wait()
		f.mu.Lock()
		polls := slices.Clone(f.polls)
		f.mu.Unlock()
		if want := []time.Duration{0, 30 * time.Second, 60 * time.Second}; !slices.Equal(polls, want) {
			t.Fatalf("polls at %v, want %v", polls, want)
		}
		if _, camErr := w.state(); camErr != "down" {
			t.Fatalf("camera error = %q", camErr)
		}
	})
}

func TestAlertFallsBackToText(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn, f.snapErr = true, errors.New("no jpeg") }, func(f *fakeAlerts, w *watcher) {
		time.Sleep(3 * time.Second)
		f.expectSent(t, "text@2s")
		if events, _ := w.state(); len(events) != 0 {
			t.Fatal("an event without a snapshot was stored")
		}
		f.set(func() { f.snapErr, f.tgErr = nil, errors.New("telegram down") })
		time.Sleep(6 * time.Minute)
		f.expectSent(t, "text@2s", "text@5m4s")
		if events, _ := w.state(); len(events) != 1 {
			t.Fatal("the snapshot was not kept for the page")
		}
	})
}

func TestEventsAreCapped(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn = true }, func(f *fakeAlerts, w *watcher) {
		time.Sleep(3 * time.Hour)
		if events, _ := w.state(); len(events) != keepEvents {
			t.Fatalf("%d events kept, want %d", len(events), keepEvents)
		}
	})
}

// One clip per event, from the first motion until it has been gone for ten
// seconds. Alerts are rarer than events; the clip is recorded all the same.
func TestEventRecordsUntilMotionEnds(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn = true }, func(f *fakeAlerts, w *watcher) {
		time.Sleep(21 * time.Second)
		f.set(func() { f.motionOn = false }) // last seen at 20s
		time.Sleep(20 * time.Second)
		f.set(func() { f.motionOn = true }) // seen again at 42s and 44s, inside the cooldown
		time.Sleep(4 * time.Second)
		f.set(func() { f.motionOn = false }) // last seen at 44s
		time.Sleep(30 * time.Second)
		f.expectSent(t, "photo@2s")
		if want := []string{"start@2s", "stop@30s", "start@44s", "stop@54s"}; !slices.Equal(f.clips, want) {
			t.Fatalf("clips %v, want %v", f.clips, want)
		}
		want := [][]button{
			{{Text: "Live", URL: "https://judasz.example"}, {Text: "Clip", URL: "https://judasz.example/?clip=clip1.mp4"}},
			{{Text: "Keep recording", Data: "keep:clip1.mp4"}},
		}
		if !reflect.DeepEqual(f.buttons[0], want) {
			t.Fatalf("buttons %v, want %v", f.buttons[0], want)
		}
	})
}

// A clip that ends early, as when the stream drops, is followed by another
// for the rest of the event.
func TestClipIsResumed(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn = true }, func(f *fakeAlerts, w *watcher) {
		time.Sleep(5 * time.Second)
		f.set(func() { f.clips = append(f.clips, "died@5s") })
		time.Sleep(20 * time.Second)
		f.set(func() { f.motionOn = false }) // last seen at 24s
		time.Sleep(20 * time.Second)
		if want := []string{"start@2s", "died@5s", "start@12s", "stop@34s"}; !slices.Equal(f.clips, want) {
			t.Fatalf("clips %v, want %v", f.clips, want)
		}
		f.expectSent(t, "photo@2s")
	})
}

// During a manual recording, which is kept anyway, the alert links to it and
// offers no Keep button. The event must not end the manual recording.
func TestAlertDuringManualRecording(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn, f.manualClip = true, "manual.mp4" }, func(f *fakeAlerts, w *watcher) {
		time.Sleep(3 * time.Second)
		f.expectSent(t, "photo@2s")
		want := [][]button{{{Text: "Live", URL: "https://judasz.example"}, {Text: "Clip", URL: "https://judasz.example/?clip=manual.mp4"}}}
		if !reflect.DeepEqual(f.buttons[0], want) || len(f.clips) != 0 {
			t.Fatalf("buttons %v, clips %v", f.buttons[0], f.clips)
		}
	})
}

func TestRedactor(t *testing.T) {
	const pass, token = "p&s$ {x}", "123:AAtoken"
	var out bytes.Buffer
	w := newRedactor(&out, pass, token, "")
	for _, line := range []string{
		"plain " + pass,
		"query password=p%26s%24+%7Bx%7D&x=1",
		"query password=p%26s%24%20%7Bx%7D&x=1",
		"rtsp://admin:p&s$%20%7Bx%7D@10.0.0.1/",
		"https://api.telegram.org/bot" + token + "/sendPhoto",
	} {
		w.Write([]byte(line + "\n"))
	}
	got := out.String()
	if strings.Count(got, "[redacted]") != 5 || strings.Contains(got, "s$") || strings.Contains(got, "s%24") || strings.Contains(got, "AAtoken") {
		t.Fatalf("not redacted:\n%s", got)
	}
}

// What the judge dismisses is sent silently, once. While the motion lasts it
// looks again, and alerts aloud when it sees something.
func TestDismissedEventIsSilent(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn, f.nothing = true, true }, func(f *fakeAlerts, w *watcher) {
		w.look = f.look
		time.Sleep(time.Minute)
		f.expectSent(t, "silent photo@2s")
		if f.looks != 3 || !strings.HasPrefix(f.captions[0], "Probably nothing at ") || !strings.Contains(f.captions[0], "\nEmpty room\n") {
			t.Fatalf("%d looks, caption %q", f.looks, f.captions[0])
		}
		f.set(func() { f.nothing = false })
		time.Sleep(20 * time.Second)
		f.expectSent(t, "silent photo@2s", "photo@1m2s")
		if !strings.Contains(f.captions[1], "\nA person\n") {
			t.Fatalf("caption %q", f.captions[1])
		}
		// Alerted: no more looks in this event.
		time.Sleep(time.Minute)
		if f.looks != 4 {
			t.Fatalf("%d looks, want 4", f.looks)
		}
		f.expectSent(t, "silent photo@2s", "photo@1m2s")
	})
}

// A dismissed event does not use up the two minutes between alerts.
func TestDismissedEventDoesNotDelayTheNext(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn, f.nothing = true, true }, func(f *fakeAlerts, w *watcher) {
		w.look = f.look
		time.Sleep(5 * time.Second)
		f.set(func() { f.motionOn = false })
		time.Sleep(20 * time.Second)
		f.set(func() { f.motionOn, f.nothing = true, false })
		time.Sleep(10 * time.Second)
		f.expectSent(t, "silent photo@2s", "photo@28s")
	})
}

// A judge that fails must not cost an alert.
func TestFailedAICheckAlerts(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn, f.nothing, f.lookErr = true, true, errors.New("HTTP 529") }, func(f *fakeAlerts, w *watcher) {
		w.look = f.look
		time.Sleep(time.Minute)
		f.expectSent(t, "photo@2s")
		if f.looks != 1 {
			t.Fatalf("%d looks, want 1", f.looks)
		}
	})
}

func TestJudge(t *testing.T) {
	reply, status := "", 200
	var got struct {
		Model    string
		Messages []struct {
			Content []struct {
				Type   string
				Source struct {
					Type, Data string
					MediaType  string `json:"media_type"`
				}
			}
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "sk-test" || r.Header.Get("Anthropic-Version") == "" {
			t.Errorf("headers %v", r.Header)
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	defer srv.Close()
	j := newJudge("sk-test", "")
	j.url = srv.URL

	answer := func(stop, text string) string {
		b, _ := json.Marshal(map[string]any{"stop_reason": stop, "content": []map[string]string{
			{"type": "thinking", "thinking": ""}, {"type": "text", "text": text}}})
		return string(b)
	}
	reply = answer("end_turn", `{"reason":"Empty room","notify":false}`)
	notify, reason, err := j.look(t.Context(), []byte{0xFF, 0xD8, 1})
	if err != nil || notify || reason != "Empty room" {
		t.Fatalf("look = %v, %q, %v", notify, reason, err)
	}
	img := got.Messages[0].Content[0]
	if got.Model != judgeModel || img.Type != "image" || img.Source.MediaType != "image/jpeg" || img.Source.Data != "/9gB" {
		t.Fatalf("request = %+v", got)
	}
	reply = answer("end_turn", `{"reason":"A cat","notify":true}`)
	if notify, _, err := j.look(t.Context(), nil); err != nil || !notify {
		t.Fatalf("look = %v, %v", notify, err)
	}
	for name, bad := range map[string]string{
		"refusal":  answer("refusal", ""),
		"not json": answer("end_turn", "I see nothing"),
		"no field": answer("end_turn", `{"reason":"x"}`),
	} {
		reply = bad
		if _, _, err := j.look(t.Context(), nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	reply, status = `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`, 401
	if _, _, err := j.look(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "401 authentication_error") {
		t.Errorf("err = %v", err)
	}
	j.url = "http://127.0.0.1:1/v1/messages?key=sk-test"
	if _, _, err := j.look(t.Context(), nil); err == nil || strings.Contains(err.Error(), "sk-test") {
		t.Errorf("err = %v", err)
	}
}

// While paused, motion starts nothing. Every pause and resume is said in the
// chat, silently. A timed pause ends by itself; motion that is still there
// then starts an event.
func TestPause(t *testing.T) {
	watcherTest(t, func(f *fakeAlerts) { f.motionOn = true }, func(f *fakeAlerts, w *watcher) {
		time.Sleep(10 * time.Second)
		f.expectSent(t, "photo@2s")
		w.pause(t.Context(), time.Hour)
		time.Sleep(3 * time.Second)
		if want := []string{"start@2s", "stop@12s"}; !slices.Equal(f.clips, want) {
			t.Fatalf("clips %v, want %v: the pause ends the event", f.clips, want)
		}
		if got := w.pauseText(); !strings.HasPrefix(got, "Motion detection is paused until ") {
			t.Fatal(got)
		}
		time.Sleep(time.Hour)
		f.expectSent(t, "photo@2s", "silent text@10s", "silent text@1h0m10s", "photo@1h0m12s")

		w.pause(t.Context(), 0)
		time.Sleep(24 * time.Hour)
		f.expectSent(t, "photo@2s", "silent text@10s", "silent text@1h0m10s", "photo@1h0m12s", "silent text@1h0m13s")
		if got := w.pauseText(); got != "Motion detection is paused until you resume it" {
			t.Fatal(got)
		}
		w.resume(t.Context())
		time.Sleep(5 * time.Second)
		if n := len(f.sent); n != 7 || f.sent[5] != "silent text@25h0m13s" || w.pauseText() != "Motion detection is on" {
			t.Fatalf("sent %v after resume", f.sent)
		}
	})
}

// A fragmented MP4 made by hand, the way go2rtc writes one and a few ways it
// does not, becomes an ordinary one with every sample in the index and in
// place.
func TestDefragment(t *testing.T) {
	u32 := func(v ...uint32) (b []byte) {
		for _, x := range v {
			b = be.AppendUint32(b, x)
		}
		return b
	}
	trak := func(id, timescale uint32) []byte {
		return box("trak",
			box("tkhd", u32(3, 0, 0, id, 0, 0), make([]byte, 60)),
			box("mdia",
				box("mdhd", u32(0, 0, 0, timescale, 0, 0)),
				box("minf", box("stbl", box("stsd", u32(0, 0)), box("stts", u32(0, 0))))))
	}
	file := slices.Concat(
		box("ftyp", []byte("isom")),
		box("moov",
			box("mvhd", u32(0, 0, 0, 1000, 0), make([]byte, 80)),
			trak(1, 90000), trak(2, 16000),
			box("mvex", box("trex", u32(0, 1, 1, 0, 0, 0)), box("trex", u32(0, 2, 1, 1024, 0, 0x02000000)))),
	)
	// piece adds a moof with one track's run, and its samples.
	piece := func(trafs []byte, samples string) {
		file = slices.Concat(file, box("moof", box("mfhd", u32(0, 1)), trafs), box("mdat", []byte(samples)))
	}
	// The place of the samples, counted from the moof: its size and the
	// header of the data box.
	at := func(traf int) uint32 { return uint32(8 + 16 + traf + 8) }
	// Track 1 as go2rtc does it: one sample, everything in the tfhd.
	piece(box("traf",
		box("tfhd", u32(0x020038, 1, 3000, 3, 0x02000000)), box("tfdt", u32(0, 0)),
		box("trun", u32(1, 1, at(8+28+16+20)))), "KEY")
	// Track 2: defaults from the header, two samples in a run.
	piece(box("traf",
		box("tfhd", u32(0x020000, 2)), box("tfdt", u32(0, 0)),
		box("trun", u32(0x201, 2, at(8+16+16+28), 2, 4))), "aabbbb")
	// Track 1 again, after a gap of 6000, with all the fields a run can have:
	// first sample's flags aside, then duration, size, flags and shift each.
	piece(box("traf",
		box("tfhd", u32(0x020000, 1)), box("tfdt", u32(1<<24, 0, 9000)),
		box("trun", u32(0xf01, 2, at(8+16+20+52), 3000, 2, 0x01010000, 0, 1500, 4, 0x01010000, 100))), "p1p2p2")
	// The recording stopped in the middle of this one.
	piece(box("traf",
		box("tfhd", u32(0x020038, 1, 3000, 400, 0x01010000)), box("tfdt", u32(0, 13500)),
		box("trun", u32(1, 1, at(8+28+16+20)))), "cut off")

	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.mp4"), filepath.Join(dir, "dst.mp4")
	os.WriteFile(src, file, 0o644)
	if changed, err := defragment(src, dst); !changed || err != nil {
		t.Fatalf("defragment = %v, %v", changed, err)
	}
	out, _ := os.ReadFile(dst)

	// Read it back: the tables of each track, and the samples they point to.
	type track struct {
		tables  map[string][]uint32
		chunks  []uint64
		samples []string
	}
	var (
		tracks []*track
		top    []string
		walk   func(b []byte) error
	)
	walk = func(b []byte) error {
		return boxes(b, func(typ string, b []byte) error {
			switch typ {
			case "moov", "mdia", "minf", "stbl":
				return walk(b)
			case "trak":
				tracks = append(tracks, &track{tables: map[string][]uint32{}})
				return walk(b)
			case "mvex":
				t.Error("the new file still says that pieces follow")
			case "mvhd", "tkhd", "mdhd", "stts", "ctts", "stss", "stsc", "stsz":
				var row []uint32
				for ; len(b) >= 4; b = b[4:] {
					row = append(row, be.Uint32(b))
				}
				if len(tracks) == 0 {
					tracks = append(tracks, &track{tables: map[string][]uint32{}}) // the movie's own
				}
				tracks[len(tracks)-1].tables[typ] = row
			case "co64":
				for b = b[8:]; len(b) >= 8; b = b[8:] {
					tracks[len(tracks)-1].chunks = append(tracks[len(tracks)-1].chunks, be.Uint64(b))
				}
			}
			return nil
		})
	}
	if err := boxes(out[:bytes.Index(out, []byte("mdat"))-4], func(typ string, b []byte) error {
		top = append(top, typ)
		if typ == "moov" {
			return walk(b)
		}
		return nil
	}); err != nil || !slices.Equal(top, []string{"ftyp", "moov"}) || len(tracks) != 3 {
		t.Fatalf("boxes %v, %d tracks, %v", top, len(tracks)-1, err)
	}
	for _, tr := range tracks[1:] {
		// stsc rows: first chunk, samples in each, description.
		sizes, rows, chunk := tr.tables["stsz"][3:], tr.tables["stsc"][2:], 0
		for len(sizes) > 0 {
			for len(rows) > 3 && int(rows[3]) == chunk+1 {
				rows = rows[3:]
			}
			pos := tr.chunks[chunk]
			for range rows[1] {
				tr.samples = append(tr.samples, string(out[pos:pos+uint64(sizes[0])]))
				pos, sizes = pos+uint64(sizes[0]), sizes[1:]
			}
			chunk++
		}
	}
	movie, video, audio := tracks[0], tracks[1], tracks[2]
	for _, c := range []struct {
		what      string
		got, want any
	}{
		{"video samples", video.samples, []string{"KEY", "p1", "p2p2"}},
		{"audio samples", audio.samples, []string{"aa", "bbbb"}},
		// Count, then (samples, duration): the gap makes the first one longer.
		{"video stts", video.tables["stts"][1:], []uint32{3, 1, 9000, 1, 3000, 1, 1500}},
		{"audio stts", audio.tables["stts"][1:], []uint32{1, 2, 1024}},
		{"video ctts", video.tables["ctts"][1:], []uint32{2, 2, 0, 1, 100}},
		{"video stss", video.tables["stss"][1:], []uint32{1, 1}},
		{"audio stss", audio.tables["stss"], []uint32(nil)},
		{"video stsc", video.tables["stsc"][1:], []uint32{2, 1, 1, 1, 2, 2, 1}},
		{"audio stsc", audio.tables["stsc"][1:], []uint32{1, 1, 2, 1}},
		// 13500 of 90000 and 2048 of 16000, and the longer in thousandths.
		{"video length", video.tables["mdhd"][4], uint32(13500)},
		{"audio length", audio.tables["mdhd"][4], uint32(2048)},
		{"video length in the movie", video.tables["tkhd"][5], uint32(150)},
		{"movie length", movie.tables["mvhd"][4], uint32(150)},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s = %v, want %v", c.what, c.got, c.want)
		}
	}

	// An ordinary file is left alone, and so is one that is no MP4.
	if changed, err := defragment(dst, src+".2"); changed || err != nil {
		t.Errorf("defragment of an ordinary MP4 = %v, %v", changed, err)
	}
	os.WriteFile(src, []byte("not a video at all"), 0o644)
	changed, err := defragment(src, src+".2")
	if _, statErr := os.Stat(src + ".2"); changed || statErr == nil {
		t.Errorf("defragment of text = %v, %v, file written: %v", changed, err, statErr == nil)
	}
}
