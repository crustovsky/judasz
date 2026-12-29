package main

import (
	"context"
	"errors"
	"log"
	"sync/atomic"
	"time"
)

const (
	holdTimeout  = 500 * time.Millisecond // stop when the browser's repeats end
	settleTime   = 10 * time.Second       // motion is ignored this long after a move
	shutdownStop = 7 * time.Second        // at shutdown, how long to keep trying to stop

	// A move to a preset. The camera gives no sign of arrival, so these are
	// waits: for the slowest trip, for a short step past the preset, and for
	// the way back from there. Measured on an E1 Zoom.
	presetTravel = 20 * time.Second
	presetNudge  = 600 * time.Millisecond
	presetReturn = 4 * time.Second
)

var ptzOps = map[string]bool{
	"Up": true, "Down": true, "Left": true, "Right": true, "ZoomInc": true, "ZoomDec": true,
}

// zoomPos is the op of a request to zoom to a level. Not a camera PtzCtrl op.
const zoomPos = "ZoomPos"

type ptzRequest struct {
	op    string // "" releases, zoomPos zooms to pos
	pos   int
	press string // identifies one press of a button, from first hold to release

	preset   int    // not 0: go to this preset instead
	approach string // "Left" or "Right": the pan direction to arrive with
	reply    chan error
}

// mover owns all PTZ traffic. One goroutine sends the commands, so they reach
// the camera one at a time and in order. It guarantees that every movement is
// followed by a Stop the camera has acknowledged.
type mover struct {
	ptz      func(ctx context.Context, op string) error
	toPreset func(ctx context.Context, id int) error
	zoom     func(ctx context.Context, pos int) error
	reqs     chan ptzRequest

	busy     atomic.Bool  // moving, or not yet confirmed stopped
	lastUsed atomic.Int64 // unix nanoseconds
	lastPan  atomic.Value // "Left" or "Right": how the camera last turned
}

func newMover(ptz func(ctx context.Context, op string) error, toPreset func(ctx context.Context, id int) error, zoom func(ctx context.Context, pos int) error) *mover {
	m := &mover{ptz: ptz, toPreset: toPreset, zoom: zoom, reqs: make(chan ptzRequest)}
	m.lastPan.Store("Left")
	return m
}

// goTo moves to a preset and returns once the camera is on its way.
//
// The pan gears have slack: the same motor position shows a view about a
// tenth of the picture apart, depending on the direction it was reached
// from. So the move always ends in the direction the preset was saved with:
// go there, step past it, come back.
func (m *mover) goTo(ctx context.Context, id int, approach string) error {
	return m.do(ctx, ptzRequest{preset: id, approach: approach})
}

// zoomTo zooms to a level. The camera ends that move itself, so unlike a
// held button it needs no Stop.
func (m *mover) zoomTo(ctx context.Context, pos int) error {
	return m.do(ctx, ptzRequest{op: zoomPos, pos: pos})
}

// panned is the direction of the last pan, to be stored with a new preset.
func (m *mover) panned() string {
	return m.lastPan.Load().(string)
}

// hold starts or continues moving. The browser repeats it while a button is
// held; when the repeats stop, so does the camera.
func (m *mover) hold(ctx context.Context, op, press string) error {
	return m.do(ctx, ptzRequest{op: op, press: press})
}

// release stops the movement started by the given press.
func (m *mover) release(ctx context.Context, press string) error {
	return m.do(ctx, ptzRequest{press: press})
}

func (m *mover) do(ctx context.Context, r ptzRequest) error {
	r.reply = make(chan error, 1)
	select {
	case m.reqs <- r:
		return <-r.reply
	case <-ctx.Done():
		return errors.New("camera is busy or unreachable")
	}
}

// settling reports whether the camera is moving or has moved recently, which
// makes its motion detection meaningless.
func (m *mover) settling() bool {
	return m.busy.Load() || time.Since(time.Unix(0, m.lastUsed.Load())) < settleTime
}

func (m *mover) run(ctx context.Context) {
	var (
		current  string // op in progress, "" when stopped
		released string // last released press; late repeats of it are dropped
		deadman  = time.NewTimer(holdTimeout)

		// A move to a preset in progress. step 1: travelling there,
		// 2: stepping past it, 3: coming back, 0: none.
		seq struct {
			id       int
			approach string
			step     int
		}
		seqTimer = time.NewTimer(time.Hour)
	)
	// Commands outlive ctx, so that a Stop still goes out during shutdown.
	command := func(op string) error {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return m.ptz(c, op)
	}
	toPreset := func(id int) error {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return m.toPreset(c, id)
	}
	// stop retries until the camera confirms. Requests wait meanwhile and
	// time out in do, which is right: nothing may move before this succeeds.
	stop := func() {
		current, seq.step = "", 0
		begun := time.Now()
		for delay := 250 * time.Millisecond; ; delay = min(2*delay, 5*time.Second) {
			err := command("Stop")
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				// Shutting down: keep trying for as long as Docker waits.
				if time.Since(begun) > shutdownStop {
					return
				}
				time.Sleep(delay)
				continue
			}
			if delay == 250*time.Millisecond {
				log.Printf("ptz: stop failed, retrying: %v", err)
			}
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
		}
		m.busy.Store(false)
		m.lastUsed.Store(time.Now().UnixNano())
	}

	// A previous run may have died in the middle of a move.
	m.busy.Store(true)
	stop()

	for {
		select {
		case <-ctx.Done():
			if current != "" || seq.step != 0 {
				stop() // for a few seconds, see the ctx check in stop
			}
			return

		case <-deadman.C:
			if current != "" && seq.step == 0 {
				stop()
			}

		case <-seqTimer.C:
			id, approach := seq.id, seq.approach
			switch seq.step {
			case 1:
				past := "Right"
				if approach == "Right" {
					past = "Left"
				}
				if err := command(past); err != nil {
					log.Printf("ptz: preset: %v", err)
					stop()
					break
				}
				current, seq.step = past, 2
				seqTimer.Reset(presetNudge)
			case 2:
				stop()
				m.busy.Store(true)
				if err := toPreset(id); err != nil {
					log.Printf("ptz: preset: %v", err)
					stop()
					break
				}
				seq.id, seq.approach, seq.step = id, approach, 3
				seqTimer.Reset(presetReturn)
			case 3:
				seq.step = 0
				m.lastPan.Store(approach)
				m.busy.Store(false)
				m.lastUsed.Store(time.Now().UnixNano())
			}

		case r := <-m.reqs:
			// A button, the zoom slider or another preset takes over from
			// a preset move.
			if seq.step != 0 && (r.preset != 0 || r.op == zoomPos || (r.op != "" && r.press != released)) {
				stop()
			}
			switch {
			case r.op == zoomPos:
				if current != "" {
					stop()
				}
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				err := m.zoom(c, r.pos)
				cancel()
				m.lastUsed.Store(time.Now().UnixNano())
				r.reply <- err
			case r.preset != 0:
				if current != "" {
					stop()
				}
				m.busy.Store(true)
				err := toPreset(r.preset)
				if err != nil {
					// The camera is slow to answer while it focuses. Stop,
					// which also covers a move that began anyway, and try
					// once more.
					stop()
					m.busy.Store(true)
					err = toPreset(r.preset)
				}
				if err != nil {
					stop()
				} else {
					seq.id, seq.approach, seq.step = r.preset, r.approach, 1
					seqTimer.Reset(presetTravel)
				}
				r.reply <- err
			case r.op == "":
				released = r.press
				if current != "" && seq.step == 0 {
					stop()
				}
				r.reply <- nil
			case r.press == released:
				r.reply <- nil // arrived after its own release
			case r.op == current:
				m.lastUsed.Store(time.Now().UnixNano())
				deadman.Reset(holdTimeout)
				r.reply <- nil
			default:
				if current != "" {
					stop()
				}
				m.busy.Store(true)
				err := command(r.op)
				if err != nil {
					stop() // the camera may have started moving anyway
				} else {
					current = r.op
					deadman.Reset(holdTimeout)
					if r.op == "Left" || r.op == "Right" {
						m.lastPan.Store(r.op)
					}
				}
				r.reply <- err
			}
		}
	}
}
