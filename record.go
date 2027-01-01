package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	clipLayout   = "2006-01-02_15-04-05" // local time; also the clip's identity
	manualMaxLen = 30 * time.Minute      // a forgotten manual recording ends here
)

var clipName = regexp.MustCompile(`^\d{4}-\d\d-\d\d_\d\d-\d\d-\d\d\.mp4$`)

// clip is one recording on disk.
type clip struct {
	Name   string `json:"name"`
	Time   int64  `json:"time"` // unix seconds of the start
	Size   int64  `json:"size"`
	Kept   bool   `json:"kept"`
	Active bool   `json:"active"` // still being written
}

// recorder writes clips into dir and kept ones into dir/keep. The files are
// the whole state: no index, no database. One clip is recorded at a time.
type recorder struct {
	dir    string
	source string        // go2rtc's MP4 stream of the camera
	maxAge time.Duration // clips outside keep are deleted after this

	mu     sync.Mutex
	name   string // clip being recorded, "" when idle
	manual bool
	stopIt context.CancelFunc
	done   chan struct{}
}

func newRecorder(dir, source string, maxAge time.Duration) (*recorder, error) {
	if err := os.MkdirAll(filepath.Join(dir, "keep"), 0o755); err != nil {
		return nil, err
	}
	return &recorder{dir: dir, source: source, maxAge: maxAge}, nil
}

// start begins a clip and returns its name, or "" if one is being recorded
// already. A manual clip is kept from the start: someone asked for it.
func (r *recorder) start(ctx context.Context, manual bool) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.name != "" {
		return ""
	}
	name := time.Now().Format(clipLayout) + ".mp4"
	path := filepath.Join(r.dir, name)
	if manual {
		path = filepath.Join(r.dir, "keep", name)
	}
	file, err := os.Create(path)
	if err != nil {
		log.Printf("record: %v", err)
		return ""
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.name, r.manual, r.stopIt, r.done = name, manual, cancel, done
	if manual {
		time.AfterFunc(manualMaxLen, cancel)
	}

	go func() {
		n, err := r.copyStream(ctx, file)
		file.Close()
		r.mu.Lock()
		r.name, r.stopIt = "", nil
		if n == 0 {
			// Nothing came from the camera. The clip may have been moved to
			// keep meanwhile, so try both places.
			os.Remove(filepath.Join(r.dir, name))
			os.Remove(filepath.Join(r.dir, "keep", name))
			log.Printf("record: no video for %s: %v", name, err)
		}
		r.mu.Unlock()
		close(done)
		if n > 0 {
			r.finish(name)
		}
	}()
	return name
}

func (r *recorder) copyStream(ctx context.Context, file *os.File) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", r.source, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, scrub(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, errors.New(resp.Status)
	}
	return io.Copy(file, resp.Body) // ends when ctx is cancelled
}

// finish rewrites a clip that has ended as an ordinary MP4, which starts
// playing at once and can be seeked everywhere: see defragment. Until it is
// done, and if it fails, the clip stays as it was recorded, which plays too.
func (r *recorder) finish(name string) (changed bool) {
	src := r.path(name)
	if src == "" {
		return false
	}
	part := filepath.Join(r.dir, name+".part")
	changed, err := defragment(src, part)
	if err != nil {
		log.Printf("record: %s stays as recorded: %v", name, err)
	}
	if !changed {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Meanwhile it may have been kept, which moves it, or deleted.
	if dst := r.path(name); dst == "" || name == r.name || os.Rename(part, dst) != nil {
		os.Remove(part)
		return false
	}
	return true
}

// stop ends the clip in progress, if it was started the same way: a motion
// event ending does not cut a manual recording short. It returns once the
// recording has ended; the rewrite by finish follows.
func (r *recorder) stop(manual bool) {
	r.mu.Lock()
	if r.name == "" || r.manual != manual {
		r.mu.Unlock()
		return
	}
	r.stopIt()
	done := r.done
	r.mu.Unlock()
	<-done
}

// active returns the clip being recorded, if any.
func (r *recorder) active() (name string, manual bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.name, r.manual
}

// keep protects a clip from cleanup. It works on a clip that is still being
// recorded: the open file follows the rename.
func (r *recorder) keep(name string) error {
	if !clipName.MatchString(name) {
		return errors.New("no such clip")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := filepath.Join(r.dir, "keep", name)
	if _, err := os.Stat(kept); err == nil {
		return nil
	}
	if os.Rename(filepath.Join(r.dir, name), kept) != nil {
		return errors.New("no such clip, it may have been cleaned up")
	}
	return nil
}

// remove deletes a clip, kept or not.
func (r *recorder) remove(name string) error {
	if !clipName.MatchString(name) {
		return errors.New("no such clip")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if name == r.name {
		return errors.New("this clip is still being recorded")
	}
	err1 := os.Remove(filepath.Join(r.dir, name))
	err2 := os.Remove(filepath.Join(r.dir, "keep", name))
	if err1 != nil && err2 != nil {
		return errors.New("no such clip")
	}
	return nil
}

// path returns where a clip is stored, or "" if it does not exist.
func (r *recorder) path(name string) string {
	if !clipName.MatchString(name) {
		return ""
	}
	for _, p := range []string{filepath.Join(r.dir, name), filepath.Join(r.dir, "keep", name)} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// list returns all clips, newest first.
func (r *recorder) list() []clip {
	active, _ := r.active()
	clips := []clip{}
	for _, sub := range []string{"", "keep"} {
		entries, _ := os.ReadDir(filepath.Join(r.dir, sub))
		for _, e := range entries {
			info, err := e.Info()
			// The suffix must go first: in a layout, the 4 of ".mp4" means minutes.
			started, err2 := time.ParseInLocation(clipLayout, strings.TrimSuffix(e.Name(), ".mp4"), time.Local)
			if err != nil || err2 != nil || !clipName.MatchString(e.Name()) {
				continue // not ours
			}
			clips = append(clips, clip{e.Name(), started.Unix(), info.Size(), sub == "keep", e.Name() == active})
		}
	}
	slices.SortFunc(clips, func(a, b clip) int { return int(b.Time - a.Time) })
	return clips
}

// cleanup deletes clips older than maxAge, except kept ones, once an hour.
// At the start it finishes what a stop of the program left behind, and clips
// from before finish existed.
func (r *recorder) cleanup(ctx context.Context) {
	parts, _ := filepath.Glob(filepath.Join(r.dir, "*.part"))
	for _, p := range parts {
		os.Remove(p)
	}
	n := 0
	for _, c := range r.list() {
		if !c.Active && ctx.Err() == nil && r.finish(c.Name) {
			n++
		}
	}
	if n > 0 {
		log.Printf("record: rewrote %d clips as ordinary MP4 files", n)
	}
	for {
		for _, c := range r.list() {
			if !c.Kept && !c.Active && time.Since(time.Unix(c.Time, 0)) > r.maxAge {
				if os.Remove(filepath.Join(r.dir, c.Name)) == nil {
					log.Printf("record: cleaned up %s", c.Name)
				}
			}
		}
		select {
		case <-time.After(time.Hour):
		case <-ctx.Done():
			return
		}
	}
}
