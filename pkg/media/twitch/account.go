package twitch

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"
)

const (
	scopes      = "user:read:follows"
	activateURL = "https://www.twitch.tv/activate"
	grantDevice = "urn:ietf:params:oauth:grant-type:device_code"
)

// Code is a device sign-in waiting for approval at twitch.tv/activate.
type Code struct {
	Code    string
	URL     string
	QR      string
	device  string
	every   time.Duration
	Expires time.Time
}

// Login is a signed-in Twitch user.
type Login struct {
	Access, Refresh string
	User, Login     string
}

func (c *Client) Ask(ctx context.Context) (Code, error) {
	var r struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	if err := c.form(ctx, "device", url.Values{"client_id": {tvClient}, "scopes": {scopes}},
		&r); err != nil {
		return Code{}, err
	}
	if r.DeviceCode == "" || r.UserCode == "" {
		return Code{}, errors.New("twitch: asking for a sign-in code: empty reply")
	}
	life, every := time.Duration(max(r.ExpiresIn, 60))*time.Second,
		time.Duration(max(r.Interval, 1))*time.Second
	qr := r.VerificationURI
	if qr == "" {
		qr = activateURL
	}
	if !strings.Contains(qr, "device-code=") {
		sep := "?"
		if strings.Contains(qr, "?") {
			sep = "&"
		}
		qr += sep + "device-code=" + url.QueryEscape(r.UserCode)
	}
	return Code{
		Code: r.UserCode, URL: "twitch.tv/activate", QR: qr, device: r.DeviceCode,
		every: every, Expires: time.Now().Add(life),
	}, nil
}

func (c *Client) Await(ctx context.Context, code Code) (Login, error) {
	ctx, cancel := context.WithDeadline(ctx, code.Expires)
	defer cancel()
	wait := code.every
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return Login{}, ErrExpired
			}
			return Login{}, ctx.Err()
		case <-time.After(wait):
		}
		wait = code.every
		var r token
		err := c.form(ctx, "token", url.Values{
			"client_id": {tvClient}, "scopes": {scopes}, "device_code": {code.device},
			"grant_type": {grantDevice},
		}, &r)
		if err == nil && r.Access != "" {
			login := Login{Access: r.Access, Refresh: r.Refresh}
			who, err := c.validate(ctx, r.Access)
			if err != nil {
				return Login{}, err
			}
			login.User, login.Login = who.User, who.Login
			return login, nil
		}
		msg := ""
		if err != nil {
			msg = strings.ToLower(err.Error())
		}
		switch {
		case strings.Contains(msg, "pending"):
		case strings.Contains(msg, "slow"):
			wait += 5 * time.Second
		case strings.Contains(msg, "twitch: id.twitch.tv"):
			// a network error: try again
		case err != nil:
			return Login{}, err
		}
	}
}

type token struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

type identity struct {
	User  string `json:"user_id"`
	Login string `json:"login"`
}

func (c *Client) validate(ctx context.Context, access string) (identity, error) {
	ctx, cancel := context.WithTimeout(ctx, callTime)
	defer cancel()
	req, err := newGet(ctx, oauthURL+"validate")
	if err != nil {
		return identity{}, err
	}
	req.Header.Set("Authorization", "OAuth "+access)
	var who identity
	err = c.do(req, &who)
	return who, err
}

// RenewToken trades a refresh token for a new pair. Refresh tokens work once, so callers
// must not renew in parallel.
func (c *Client) RenewToken(ctx context.Context, refresh string) (Login, error) {
	var r token
	if err := c.form(ctx, "token", url.Values{
		"client_id": {tvClient}, "grant_type": {"refresh_token"}, "refresh_token": {refresh},
	}, &r); err != nil {
		return Login{}, err
	}
	if r.Access == "" {
		return Login{}, ErrToken
	}
	if r.Refresh == "" {
		r.Refresh = refresh
	}
	return Login{Access: r.Access, Refresh: r.Refresh}, nil
}

// Revoke ends the sign-in on Twitch's side.
func (c *Client) Revoke(ctx context.Context, access string) error {
	return c.form(ctx, "revoke", url.Values{"client_id": {tvClient}, "token": {access}}, nil)
}
