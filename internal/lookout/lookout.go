// Package lookout notices when the game is down and says so.
package lookout

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Lookout struct {
	Site  string
	After int // failures in a row before it counts as down: one hiccup is not news
	Look  func(ctx context.Context) error
	Tell  func(ctx context.Context, text string) error

	failures int
	down     bool
	unsent   string
}

// Once looks one time, and sends a message if things have changed.
func (l *Lookout) Once(ctx context.Context) {
	err := l.Look(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		l.failures++
		slog.Warn("something is wrong", "times", l.failures, "err", err)
		if l.failures >= l.After && !l.down {
			l.down, l.unsent = true, fmt.Sprintf("Pixel Siege is down (%s): %v", l.Site, err)
		}
	} else {
		l.failures = 0
		if l.down {
			l.down, l.unsent = false, fmt.Sprintf("Pixel Siege is back (%s)", l.Site)
		}
	}
	if l.unsent == "" {
		return
	}
	if err := l.Tell(ctx, l.unsent); err != nil {
		slog.Error("could not send the message, trying again next time", "err", err)
		return
	}
	l.unsent = ""
}

// Visitor loads the page and the canvas, through the front door. With a real address
// that checks the certificate too. via skips looking the address up.
func Visitor(site, via string) func(context.Context) error {
	tr := &http.Transport{DisableKeepAlives: true}
	if site == "localhost" { // nobody signs certificates for that
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	if via != "" {
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, via)
		}
	}
	c := &http.Client{Transport: tr, Timeout: 8 * time.Second}
	return func(ctx context.Context) error {
		for _, path := range []string{"/", "/api/canvas"} {
			req, err := http.NewRequestWithContext(ctx, "GET", "https://"+site+path, nil)
			if err != nil {
				return err
			}
			resp, err := c.Do(req)
			if err != nil {
				return err
			}
			_, err = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if err != nil {
				return err
			}
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("%s answers %s", path, resp.Status)
			}
		}
		return nil
	}
}

// Messenger posts to a webhook. Discord and Slack want JSON; ntfy.sh and most others
// take the text as it is. Without an address the message only goes to the log.
func Messenger(to string) func(context.Context, string) error {
	return func(ctx context.Context, text string) error {
		slog.Warn(text)
		if to == "" {
			return nil
		}
		body, kind := []byte(text), "text/plain; charset=utf-8"
		if u, err := url.Parse(to); err == nil && (strings.HasSuffix(u.Hostname(), "discord.com") || strings.HasSuffix(u.Hostname(), "slack.com")) {
			body, _ = json.Marshal(map[string]string{"content": text, "text": text})
			kind = "application/json"
		}
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "POST", to, bytes.NewReader(body))
		if err != nil {
			return errBadURL
		}
		req.Header.Set("Content-Type", kind)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			if e, ok := err.(*url.Error); ok {
				return e.Err // without the address, which is a secret
			}
			return err
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("the webhook answers %s", resp.Status)
		}
		return nil
	}
}

var errBadURL = fmt.Errorf("ALERT_URL is not a web address")
