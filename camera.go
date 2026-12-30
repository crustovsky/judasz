package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// camera talks to the Reolink HTTP API. The password is sent once, in the
// body of a Login request, and every other request carries the session token
// that comes back. The camera refuses some passwords when they are put in the
// URL, so they never are. Token URLs are secret too: errors leave this file
// only after passing through scrub.
type camera struct {
	host, user, pass string
	hc               *http.Client

	mu       sync.Mutex
	token    string
	renewAt  time.Time // get a new token from here on
	tokenEnd time.Time // the token is no good from here on
	renewing bool
	loginMu  sync.Mutex // one login at a time when there is no token to go on with
}

func newCamera(host, user, pass string) *camera {
	// Its own connections, so that they can be dropped when the camera
	// starts answering nonsense on them.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	return &camera{host: host, user: user, pass: pass, hc: &http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: noRedirect}}
}

// noRedirect keeps a request, and the login in it, from being sent on to
// wherever the answering device points.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// scrub drops the URL that net/http puts into its error messages.
func scrub(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("the camera did not answer in time")
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// errLogin is the camera's "please login first": the token is no longer good.
const errLogin = -6

type camError struct {
	cmd, detail string
	code        int
}

func (e *camError) Error() string {
	return fmt.Sprintf("camera: %s failed: %s (%d)", e.cmd, e.detail, e.code)
}

// post sends one API command and returns its "value" object.
func (c *camera) post(ctx context.Context, cmd, token string, param map[string]any) (json.RawMessage, error) {
	body, _ := json.Marshal([]map[string]any{{"cmd": cmd, "action": 0, "param": param}})
	u := "http://" + c.host + "/cgi-bin/api.cgi?cmd=" + cmd
	if token != "" {
		u += "&token=" + url.QueryEscape(token)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("bad camera address")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, scrub(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("camera: HTTP %d", resp.StatusCode)
	}
	var reply []struct {
		Code  int             `json:"code"`
		Value json.RawMessage `json:"value"`
		Error struct {
			RspCode int    `json:"rspCode"`
			Detail  string `json:"detail"`
		} `json:"error"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err := json.Unmarshal(raw, &reply); err != nil || len(reply) == 0 {
		// What it sent instead helps to find out why. Not for a login,
		// whose reply holds the token.
		if cmd == "Login" {
			return nil, fmt.Errorf("%w (%d bytes)", errUnreadable, len(raw))
		}
		return nil, fmt.Errorf("%w (%d bytes, %q)", errUnreadable, len(raw), raw[:min(len(raw), 80)])
	}
	if r := reply[0]; r.Code != 0 {
		return nil, &camError{cmd, r.Error.Detail, r.Error.RspCode}
	}
	return reply[0].Value, nil
}

var errUnreadable = errors.New("camera: unreadable reply")

// login returns a session token, a cached one while it lasts.
//
// Nobody waits for a renewal: it starts at half the lease, in the background,
// while the old token goes on being used. And the lock is never held during
// a request, so a slow login cannot hold up a Stop.
func (c *camera) login(ctx context.Context) (string, error) {
	c.mu.Lock()
	token, now := c.token, time.Now()
	if token != "" && now.Before(c.tokenEnd) {
		if now.After(c.renewAt) && !c.renewing {
			c.renewing = true
			go func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				_, err := c.newToken(ctx)
				c.mu.Lock()
				c.renewing = false
				if err != nil {
					c.renewAt = time.Now().Add(time.Minute) // not on every request
				}
				c.mu.Unlock()
				if err != nil {
					log.Printf("camera: renewing the login failed, will try again: %v", err)
				}
			}()
		}
		c.mu.Unlock()
		return token, nil
	}
	c.mu.Unlock()

	// No usable token: everyone has to wait for the one login.
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	c.mu.Lock()
	token, fresh := c.token, c.token != "" && time.Now().Before(c.tokenEnd)
	c.mu.Unlock()
	if fresh {
		return token, nil
	}
	return c.newToken(ctx)
}

func (c *camera) newToken(ctx context.Context) (string, error) {
	v, err := c.post(ctx, "Login", "", map[string]any{
		"User": map[string]any{"Version": "0", "userName": c.user, "password": c.pass}})
	if err != nil {
		return "", err
	}
	var val struct {
		Token struct {
			Name      string `json:"name"`
			LeaseTime int    `json:"leaseTime"`
		}
	}
	if err := json.Unmarshal(v, &val); err != nil || val.Token.Name == "" {
		return "", errors.New("camera: unreadable login reply")
	}
	lease := time.Duration(val.Token.LeaseTime) * time.Second
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token, c.renewAt, c.tokenEnd = val.Token.Name, time.Now().Add(lease/2), time.Now().Add(lease*9/10)
	return c.token, nil
}

// logout gives the session back. The camera holds about 30 at a time and
// keeps each for an hour, so a series of restarts could use them up.
func (c *camera) logout(ctx context.Context) {
	c.mu.Lock()
	token := c.token
	c.token = ""
	c.mu.Unlock()
	if token != "" {
		c.post(ctx, "Logout", token, map[string]any{})
	}
}

// forget drops a token that the camera no longer accepts.
func (c *camera) forget(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.token = ""
	}
}

// call runs one API command, logging in again if the token has gone stale,
// as it does when the camera restarts.
func (c *camera) call(ctx context.Context, cmd string, param map[string]any) (json.RawMessage, error) {
	for try := 0; ; try++ {
		token, err := c.login(ctx)
		if err != nil {
			return nil, err
		}
		v, err := c.post(ctx, cmd, token, param)
		var ce *camError
		if errors.As(err, &ce) && ce.code == errLogin && try == 0 {
			c.forget(token)
			continue
		}
		// Seen on the real camera: after a login renewal every reply was
		// unreadable for half an hour, until the next renewal. So start
		// over at once, with a new login on a new connection.
		if errors.Is(err, errUnreadable) && try == 0 {
			c.forget(token)
			c.hc.CloseIdleConnections()
			continue
		}
		return v, err
	}
}

// get fetches a camera URL with the token added. The caller closes the body.
func (c *camera) get(ctx context.Context, pathAndQuery string) (*http.Response, string, error) {
	token, err := c.login(ctx)
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+c.host+pathAndQuery+"&token="+url.QueryEscape(token), nil)
	if err != nil {
		return nil, "", errors.New("bad camera address")
	}
	// No client timeout: a video stream has no end, and a full-size still
	// over a slow link may need longer than an API call. The context bounds it.
	resp, err := (&http.Client{Transport: c.hc.Transport, CheckRedirect: noRedirect}).Do(req)
	return resp, token, scrub(err)
}

// serveStreams offers the camera's HTTP-FLV streams on a loopback port, as
// /main and /sub, and returns their addresses for go2rtc. This way go2rtc
// never learns the password, and each connection gets a fresh token. The
// camera checks the token only when a stream starts.
func (c *camera) serveStreams(ctx context.Context) (map[string]string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() { ln.Close() })
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if name != "main" && name != "sub" {
			http.NotFound(w, r)
			return
		}
		resp, token, err := c.get(r.Context(), "/flv?port=1935&app=bcs&stream=channel0_"+name+".bcs")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			c.forget(token)
			http.Error(w, fmt.Sprintf("camera: HTTP %d", resp.StatusCode), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "video/x-flv")
		if n, _ := io.Copy(w, resp.Body); n == 0 {
			c.forget(token)
		}
	})
	go http.Serve(ln, mux)
	base := "http://" + ln.Addr().String()
	return map[string]string{"cam": base + "/main", "cam_sub": base + "/sub"}, nil
}

// ptz starts a movement, or ends it with op "Stop".
func (c *camera) ptz(ctx context.Context, op string) error {
	param := map[string]any{"channel": 0, "op": op}
	if op != "Stop" {
		param["speed"] = 32
	}
	_, err := c.call(ctx, "PtzCtrl", param)
	return err
}

// A preset is a view the camera has stored: pan, tilt and zoom.
type preset struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

const maxPresets = 64

// presets lists the stored views.
func (c *camera) presets(ctx context.Context) ([]preset, error) {
	v, err := c.call(ctx, "GetPtzPreset", map[string]any{"channel": 0})
	if err != nil {
		return nil, err
	}
	var val struct {
		PtzPreset []struct {
			preset
			Enable int `json:"enable"`
		}
	}
	if err := json.Unmarshal(v, &val); err != nil {
		return nil, errors.New("camera: unreadable preset list")
	}
	list := []preset{}
	for _, p := range val.PtzPreset {
		if p.Enable == 1 {
			list = append(list, p.preset)
		}
	}
	return list, nil
}

// setPreset stores the current view under the id, or with on false frees it.
func (c *camera) setPreset(ctx context.Context, id int, name string, on bool) error {
	enable := 0
	if on {
		enable = 1
	}
	_, err := c.call(ctx, "SetPtzPreset", map[string]any{
		"PtzPreset": map[string]any{"channel": 0, "enable": enable, "id": id, "name": name}})
	return err
}

// toPreset starts the move to a stored view. The camera stops there itself.
func (c *camera) toPreset(ctx context.Context, id int) error {
	_, err := c.call(ctx, "PtzCtrl", map[string]any{"channel": 0, "op": "ToPos", "id": id, "speed": 32})
	return err
}

const maxZoom = 32

// zoom reads the zoom level, 0 (wide) to maxZoom.
func (c *camera) zoom(ctx context.Context) (int, error) {
	v, err := c.call(ctx, "GetZoomFocus", map[string]any{"channel": 0})
	if err != nil {
		return 0, err
	}
	var val struct {
		ZoomFocus struct {
			Zoom struct{ Pos *int }
		}
	}
	if err := json.Unmarshal(v, &val); err != nil || val.ZoomFocus.Zoom.Pos == nil {
		return 0, errors.New("camera: unreadable zoom level")
	}
	return *val.ZoomFocus.Zoom.Pos, nil
}

// zoomTo starts zooming to a level. The camera stops there itself and then
// focuses.
func (c *camera) zoomTo(ctx context.Context, pos int) error {
	_, err := c.call(ctx, "StartZoomFocus", map[string]any{
		"ZoomFocus": map[string]any{"channel": 0, "op": "ZoomPos", "pos": pos}})
	return err
}

// motion reports whether the camera sees motion right now.
func (c *camera) motion(ctx context.Context) (bool, error) {
	v, err := c.call(ctx, "GetMdState", map[string]any{"channel": 0})
	if err != nil {
		return false, err
	}
	var val struct {
		State int `json:"state"`
	}
	if err := json.Unmarshal(v, &val); err != nil {
		return false, errors.New("camera: unreadable motion state")
	}
	return val.State == 1, nil
}

// snap fetches a JPEG still.
func (c *camera) snap(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, token, err := c.get(ctx, "/cgi-bin/api.cgi?cmd=Snap&channel=0&rs="+strconv.FormatUint(rand.Uint64(), 36))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	img, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, scrub(err)
	}
	// On failure the camera answers 200 with a JSON error instead of a JPEG.
	// A stale token is one cause, so the next request logs in again.
	if !bytes.HasPrefix(img, []byte{0xFF, 0xD8}) {
		c.forget(token)
		return nil, errors.New("camera: snapshot is not a JPEG")
	}
	return img, nil
}
