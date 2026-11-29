// Package twitch plays Twitch live streams and past broadcasts.
//
// The protocol follows twitch-lite-webos by adamff-dev (MIT,
// https://github.com/adamff-dev/twitch-lite-webos): Twitch's web GraphQL for browsing and
// playback tokens, the TV app's device sign-in for followed channels and channel points,
// and its ad handling (stitched ad segments are dropped from the media playlist, with an
// ad-free playlist from another player type standing in while an ad runs).
//
// Copyright (c) 2026 adamff-dev, MIT License: the ideas and constants taken from
// twitch-lite-webos stay under its license.
package twitch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	gqlURL   = "https://gql.twitch.tv/gql"
	helixURL = "https://api.twitch.tv/helix/"
	oauthURL = "https://id.twitch.tv/oauth2/"
	usherURL = "https://usher.ttvnw.net/"
	spadeURL = "https://spade.twitch.tv/track"

	// webClient is the web player's client id, for anonymous GraphQL.
	webClient = "kd1unb4b3q4t58fwlpcbzcbnm76a8fp"
	// tvClient is the Twitch TV app's client id: device sign-in, Helix and private GraphQL.
	tvClient = "ue6666qo983tsx6so1t0vnawi233wa"

	tokenHash  = "0828119ded1c13477966434e15800ff57ddacf13ba1911c129dc2200705b0712"
	pointsHash = "374314de591e69925fce3ddc2bcf085796f56ebb8cad67a0daa3165c03adc345"
	claimHash  = "46aaeebe02c99afdf4fc97c7c0cba964124bf6b0af229395f1f6d1feed05b3d0"
	tvConsumer = "tv; lg_web_tv/sst-8414cf5"

	callTime  = 10 * time.Second
	replyMost = 8 << 20
	pageSize  = 24
)

var (
	ErrToken   = errors.New("twitch: the sign-in was refused")
	ErrExpired = errors.New("twitch: the sign-in code expired")
	ErrOffline = errors.New("twitch: the channel is offline")
	ErrSubOnly = errors.New("twitch: the video is for subscribers only")
	ErrEmpty   = errors.New("twitch: nothing here")
)

// Client talks to Twitch for one device; a signed-in user adds their token.
type Client struct {
	HTTP   *http.Client
	Device string
	// Token returns the current access token, empty when signed out.
	Token func() string
	// Renew trades the refresh token for a new access token after a 401.
	Renew func(context.Context) error
}

func (c *Client) do(req *http.Request, out any) error {
	res, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("twitch: %s: %w", req.URL.Host, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, replyMost))
	if err != nil {
		return fmt.Errorf("twitch: %s: %w", req.URL.Host, err)
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return ErrToken
	case res.StatusCode >= 300:
		var e struct{ Message string }
		_ = json.Unmarshal(body, &e)
		if e.Message != "" {
			return fmt.Errorf("twitch: %s: %s", req.URL.Path, e.Message)
		}
		return fmt.Errorf("twitch: %s: HTTP %d", req.URL.Path, res.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("twitch: %s: unreadable reply: %w", req.URL.Path, err)
	}
	return nil
}

func jsonRequest(ctx context.Context, u string, in any) (*http.Request, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

type gqlError struct{ Message string }

// query runs a raw GraphQL query anonymously, as the web player.
func (c *Client) query(ctx context.Context, q string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTime)
	defer cancel()
	req, err := jsonRequest(ctx, gqlURL, map[string]string{"query": q})
	if err != nil {
		return err
	}
	req.Header.Set("Client-ID", webClient)
	var r struct {
		Data   json.RawMessage
		Errors []gqlError
	}
	if err := c.do(req, &r); err != nil {
		return err
	}
	if len(r.Data) == 0 || string(r.Data) == "null" {
		if len(r.Errors) > 0 {
			return fmt.Errorf("twitch: %s", r.Errors[0].Message)
		}
		return ErrEmpty
	}
	return json.Unmarshal(r.Data, out)
}

type persisted struct {
	OperationName string         `json:"operationName"`
	Variables     map[string]any `json:"variables"`
	Extensions    map[string]any `json:"extensions"`
}

func operation(name, hash string, vars map[string]any) persisted {
	return persisted{
		OperationName: name, Variables: vars,
		Extensions: map[string]any{
			"persistedQuery": map[string]any{"version": 1, "sha256Hash": hash},
		},
	}
}

// gql posts a body, as the TV app when signed in (user set) or as the web player.
func (c *Client) gql(ctx context.Context, body any, user bool, extra http.Header, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTime)
	defer cancel()
	req, err := jsonRequest(ctx, gqlURL, body)
	if err != nil {
		return err
	}
	if user {
		req.Header.Set("Client-ID", tvClient)
		req.Header.Set("Authorization", "OAuth "+c.Token())
		req.Header.Set("X-Device-Id", c.Device)
	} else {
		req.Header.Set("Client-ID", webClient)
	}
	for k, v := range extra {
		req.Header[k] = v
	}
	return c.do(req, out)
}

func (c *Client) signedIn() bool { return c.Token != nil && c.Token() != "" }

// helix calls the public API with the user's token, renewing it once on a 401.
func (c *Client) helix(ctx context.Context, path string, q url.Values, out any) error {
	if !c.signedIn() {
		return ErrToken
	}
	call := func() error {
		ctx, cancel := context.WithTimeout(ctx, callTime)
		defer cancel()
		u := helixURL + path
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.Token())
		req.Header.Set("Client-Id", tvClient)
		return c.do(req, out)
	}
	err := call()
	if errors.Is(err, ErrToken) && c.Renew != nil {
		if rerr := c.Renew(ctx); rerr != nil {
			return rerr
		}
		err = call()
	}
	return err
}

// form posts to the OAuth endpoints.
func (c *Client) form(ctx context.Context, path string, v url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTime)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthURL+path,
		strings.NewReader(v.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.do(req, out)
}

// quote makes a GraphQL string literal.
func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func readMost(res *http.Response, most int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(res.Body, most))
}
