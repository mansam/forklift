// Package flashsystem handles array authentication for the session controller
// and the standalone certification tool.
package flashsystem

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrDenied indicates an explicit login rejection by the array.
var ErrDenied = errors.New("FlashSystem login denied")

// Client talks only to the configured FlashSystem REST endpoint.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// New accepts a management address or HTTPS origin. Never forward custom
// authentication headers to another origin, including via redirects.
func New(address string, insecure bool) (client *Client, err error) {
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("invalid FlashSystem address")
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "7443")
	}
	client = &Client{BaseURL: "https://" + u.Host + "/rest/v1", HTTP: &http.Client{
		Timeout:       60 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: insecure}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	return
}

// Login returns a session token. An array may echo credentials in the status,
// headers, transport error or response body. Return only fixed diagnostics.
func (c *Client) Login(ctx context.Context, account, password string) (token string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/auth", nil)
	if err != nil || account == "" || password == "" {
		return "", errors.New("invalid FlashSystem login settings")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Auth-Username", account)
	req.Header.Set("X-Auth-Password", password)
	var resp *http.Response
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			delay := time.Second<<(attempt-1) + rand.N(500*time.Millisecond)
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(delay):
			}
		}
		resp, err = c.HTTP.Do(req)
		if err != nil || resp.StatusCode != http.StatusTooManyRequests {
			break
		}
		_ = resp.Body.Close()
	}
	if err != nil {
		return "", errors.New("FlashSystem authentication request failed")
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return "", errors.New("FlashSystem login rate limit exceeded")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return "", ErrDenied
	}
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("FlashSystem authentication failed")
	}
	var result struct {
		Token string `json:"token"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil || len(data) >= 64*1024 || json.Unmarshal(data, &result) != nil ||
		!ValidToken(result.Token) || result.Token == password || result.Token == account {
		return "", errors.New("invalid FlashSystem authentication response")
	}
	return result.Token, nil
}

// ValidToken checks that a token can be sent as a single HTTP header.
func ValidToken(token string) bool {
	return token != "" && strings.IndexFunc(token, func(r rune) bool { return r < 0x21 || r > 0x7e }) == -1
}

// Expired probes the read that every worker needs at startup. A denial on
// another operation does not establish that a session has expired.
func (c *Client) Expired(ctx context.Context, token string) (expired bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/lssystem", strings.NewReader("{}"))
	if err != nil {
		return false, errors.New("invalid FlashSystem endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Auth-Token", token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false, errors.New("FlashSystem session probe failed")
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return true, nil
	case http.StatusOK:
		return false, nil
	default:
		return false, errors.New("unable to verify FlashSystem session")
	}
}
