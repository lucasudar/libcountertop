package twitch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	pointsEvery = time.Minute
	idsEvery    = 10
)

// Points earns channel points while a signed-in user watches: a minute-watched beacon each
// minute, and the bonus chest claimed when it appears.
type Points struct {
	Client *Client
	User   string
	// Claimed hears about each claimed bonus and the new total.
	Claimed func(earned, total int)
}

// Run earns points on one channel until ctx ends; playing says whether video is moving.
func (p *Points) Run(ctx context.Context, login string, playing func() bool) {
	var channel, broadcast string
	for beat := 0; ; beat++ {
		if playing == nil || playing() {
			if beat%idsEvery == 0 || channel == "" {
				channel, broadcast = p.ids(ctx, login)
			}
			if channel != "" && broadcast != "" {
				p.watched(ctx, login, channel, broadcast)
			}
			p.claim(ctx, login)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pointsEvery):
		}
	}
}

func (p *Points) ids(ctx context.Context, login string) (string, string) {
	var r struct {
		Data struct {
			User *struct {
				ID     string
				Stream *struct{ ID string }
			}
		}
	}
	q := map[string]string{"query": "{user(login:" + quote(login) + "){id stream{id}}}"}
	if err := p.Client.gql(ctx, q, true, nil, &r); err != nil || r.Data.User == nil {
		return "", ""
	}
	u := r.Data.User
	if u.Stream == nil {
		return u.ID, ""
	}
	return u.ID, u.Stream.ID
}

func (p *Points) watched(ctx context.Context, login, channel, broadcast string) {
	event, _ := json.Marshal([]map[string]any{{
		"event": "minute-watched",
		"properties": map[string]any{
			"channel_id": channel, "broadcast_id": broadcast, "player": "site",
			"user_id": p.User, "live": true, "channel": login,
		},
	}})
	form := url.Values{"data": {base64.StdEncoding.EncodeToString(event)}}
	ctx, cancel := context.WithTimeout(ctx, callTime)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, spadeURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res, err := p.Client.HTTP.Do(req); err == nil {
		_ = res.Body.Close()
	}
}

func (p *Points) claim(ctx context.Context, login string) {
	var r struct {
		Data struct {
			Community *struct {
				ID      string
				Channel struct {
					Self struct {
						CommunityPoints struct {
							Balance        int
							AvailableClaim *struct{ ID string }
						}
					}
				}
			}
		}
	}
	body := operation("ChannelPointsContext", pointsHash, map[string]any{"channelLogin": login})
	if err := p.Client.gql(ctx, body, true, nil, &r); err != nil || r.Data.Community == nil {
		slog.Debug("twitch points context", "channel", login, "err", err)
		return
	}
	c := r.Data.Community
	offer := c.Channel.Self.CommunityPoints.AvailableClaim
	if c.ID == "" || offer == nil || offer.ID == "" {
		slog.Debug("twitch points", "channel", login, "balance",
			c.Channel.Self.CommunityPoints.Balance, "bonus", false)
		return
	}
	var got []struct {
		Data struct {
			ClaimCommunityPoints struct {
				Claim         *struct{ PointsEarnedTotal int }
				CurrentPoints int
			}
		}
	}
	claim := []persisted{operation("ClaimCommunityPoints", claimHash, map[string]any{
		"input": map[string]any{"channelID": c.ID, "claimID": offer.ID},
	})}
	extra := http.Header{"Api-Consumer-Type": {tvConsumer}}
	if err := p.Client.gql(ctx, claim, true, extra, &got); err != nil || len(got) == 0 {
		slog.Debug("twitch points claim", "channel", login, "err", err)
		return
	}
	cp := got[0].Data.ClaimCommunityPoints
	earned := 0
	if cp.Claim != nil {
		earned = cp.Claim.PointsEarnedTotal
	}
	slog.Info("twitch points claimed", "channel", login, "earned", earned, "total",
		cp.CurrentPoints)
	if p.Claimed != nil {
		p.Claimed(earned, cp.CurrentPoints)
	}
}
