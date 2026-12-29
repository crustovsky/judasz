package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// findCameras scans the prefixes for hosts where the camera login works, so
// that nobody has to look up the camera's address. port is 80 outside tests.
//
// The password goes only to hosts that have first answered like a Reolink
// camera, never to every web server on the network.
func findCameras(ctx context.Context, prefixes []netip.Prefix, port, user, pass string) []string {
	var (
		found []string
		mu    sync.Mutex
		wg    sync.WaitGroup
		limit = make(chan struct{}, 64)
	)
	for _, p := range prefixes {
		p = p.Masked()
		if !p.Addr().Is4() || p.Bits() < 22 {
			continue // not a home LAN: an exit node, IPv6, or far too many hosts
		}
		for ip := p.Addr(); p.Contains(ip); ip = ip.Next() {
			host := ip.String() + ":" + port
			if port == "80" {
				host = ip.String()
			}
			wg.Add(1)
			limit <- struct{}{}
			go func() {
				defer func() { <-limit; wg.Done() }()
				if !looksLikeReolink(ctx, host) {
					return
				}
				c, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if _, err := newCamera(host, user, pass).call(c, "GetDevInfo", map[string]any{}); err == nil {
					mu.Lock()
					found = append(found, host)
					mu.Unlock()
				}
			}()
		}
	}
	wg.Wait()
	return found
}

// looksLikeReolink sends an API request without a login. A Reolink camera
// answers with a JSON array that carries a result code.
func looksLikeReolink(ctx context.Context, host string) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	body := bytes.NewBufferString(`[{"cmd":"GetDevInfo","action":0,"param":{}}]`)
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+host+"/cgi-bin/api.cgi?cmd=GetDevInfo", body)
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{CheckRedirect: noRedirect}).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var reply []struct {
		Code *int `json:"code"`
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&reply) == nil && len(reply) > 0 && reply[0].Code != nil
}
