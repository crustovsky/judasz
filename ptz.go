package main

import (
	"context"
	"errors"
	"log"
	"sync/atomic"
	"time"
)

const (
	holdTimeout = 500 * time.Millisecond // stop when the browser's repeats end
	settleTime  = 10 * time.Second       // motion is ignored this long after a move
)

var ptzOps = map[string]bool{
	"Up": true, "Down": true, "Left": true, "Right": true, "ZoomInc": true, "ZoomDec": true,
}

type ptzRequest struct {
	op    string // "" releases
	press string // identifies one press of a button, from first hold to release
	reply chan error
}

// mover owns all PTZ traffic. One goroutine sends the commands, so they reach
// the camera one at a time and in order. It guarantees that every movement is
// followed by a Stop the camera has acknowledged.
type mover struct {
	ptz  func(ctx context.Context, op string) error
	reqs chan ptzRequest

	busy     atomic.Bool  // moving, or not yet confirmed stopped
	lastUsed atomic.Int64 // unix nanoseconds
}

func newMover(ptz func(ctx context.Context, op string) error) *mover {
	return &mover{ptz: ptz, reqs: make(chan ptzRequest)}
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
	)
	// Commands outlive ctx, so that a Stop still goes out during shutdown.
	command := func(op string) error {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return m.ptz(c, op)
	}
	// stop retries until the camera confirms. Requests wait meanwhile and
	// time out in do, which is right: nothing may move before this succeeds.
	stop := func() {
		current = ""
		for delay := 250 * time.Millisecond; ; delay = min(2*delay, 5*time.Second) {
			err := command("Stop")
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return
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
			if current != "" {
				stop() // one attempt, see the ctx check in stop
			}
			return

		case <-deadman.C:
			if current != "" {
				stop()
			}

		case r := <-m.reqs:
			switch {
			case r.op == "":
				released = r.press
				if current != "" {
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
				}
				r.reply <- err
			}
		}
	}
}
