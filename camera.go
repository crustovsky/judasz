package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// camera talks to the Reolink HTTP API. Every request URL carries the
// password, so errors leave this file only after passing through scrub.
type camera struct {
	host, user, pass string
	hc               *http.Client
}

func newCamera(host, user, pass string) *camera {
	return &camera{host, user, pass, &http.Client{Timeout: 5 * time.Second}}
}

// esc is url.QueryEscape with %20 for a space. Not every camera firmware
// decodes "+".
func esc(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// scrub drops the URL that net/http puts into its error messages.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (c *camera) apiURL(cmd, extra string) string {
	return "http://" + c.host + "/cgi-bin/api.cgi?cmd=" + cmd + extra +
		"&user=" + esc(c.user) + "&password=" + esc(c.pass)
}

// streamURL is the HTTP-FLV address of the main or sub stream.
func (c *camera) streamURL(name string) string {
	return "http://" + c.host + "/flv?port=1935&app=bcs&stream=channel0_" + name + ".bcs" +
		"&user=" + esc(c.user) + "&password=" + esc(c.pass)
}

// call runs one API command and returns its "value" object.
func (c *camera) call(ctx context.Context, cmd string, param map[string]any) (json.RawMessage, error) {
	body, _ := json.Marshal([]map[string]any{{"cmd": cmd, "action": 0, "param": param}})
	req, err := http.NewRequestWithContext(ctx, "POST", c.apiURL(cmd, ""), bytes.NewReader(body))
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
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil || len(reply) == 0 {
		return nil, errors.New("camera: unreadable reply")
	}
	if r := reply[0]; r.Code != 0 {
		return nil, fmt.Errorf("camera: %s failed: %s (%d)", cmd, r.Error.Detail, r.Error.RspCode)
	}
	return reply[0].Value, nil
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
	u := c.apiURL("Snap", "&channel=0&rs="+strconv.FormatUint(rand.Uint64(), 36))
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, errors.New("bad camera address")
	}
	// No client timeout here: a full-size still over a slow link may need
	// longer than an API call. The context above bounds it.
	resp, err := (&http.Client{Transport: c.hc.Transport}).Do(req)
	if err != nil {
		return nil, scrub(err)
	}
	defer resp.Body.Close()
	img, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, scrub(err)
	}
	// On failure the camera answers 200 with a JSON error instead of a JPEG.
	if !bytes.HasPrefix(img, []byte{0xFF, 0xD8}) {
		return nil, errors.New("camera: snapshot is not a JPEG")
	}
	return img, nil
}
