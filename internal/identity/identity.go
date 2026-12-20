// Package identity verifies Nintendo Switch NSA tokens via nx-baas's
// authenticated internal listener (/internal/switch/identity).
package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// Identity describes a verified Switch OpenPak user.
type Identity struct {
	PID           uint64 `json:"pid"`
	AccountID     string `json:"account_id"`
	BaasUserID    string `json:"baas_user_id"`
	Nickname      string `json:"nickname"`
	ApplicationID string `json:"application_id"`
}

var (
	ErrRejected    = errors.New("identity rejected")
	ErrLocked      = errors.New("account locked")
	ErrUnavailable = errors.New("identity unavailable")
)

// Client calls nx-baas's internal identity endpoint.
type Client struct {
	base   string
	key    string
	client *http.Client
}

// New creates an identity verifier client. Returns nil if base or key is empty.
func New(base, key string) *Client {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	key = strings.TrimSpace(key)
	if base == "" || key == "" {
		return nil
	}
	return &Client{
		base: base,
		key:  key,
		client: &http.Client{
			Timeout:       5 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// VerifyNSA validates a Nintendo Service Account ID token (JWT) issued by nx-baas.
func (c *Client) VerifyNSA(ctx context.Context, token string) (Identity, error) {
	var out Identity
	if c == nil {
		return out, ErrUnavailable
	}
	body, err := json.Marshal(map[string]any{"identity_token": token})
	if err != nil {
		return out, ErrUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/internal/switch/identity", bytes.NewReader(body))
	if err != nil {
		return out, ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Key", c.key)
	resp, err := c.client.Do(req)
	if err != nil {
		return out, ErrUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusNotFound:
		return out, ErrRejected
	case http.StatusForbidden, http.StatusGone:
		return out, ErrLocked
	default:
		return out, ErrUnavailable
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return out, ErrUnavailable
	}
	if out.AccountID == "" {
		return out, ErrRejected
	}
	return out, nil
}
