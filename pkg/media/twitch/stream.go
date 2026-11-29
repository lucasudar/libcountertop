package twitch

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	HLSType      = "application/vnd.apple.mpegurl"
	playlistMost = 1 << 20

	// Twitch stitches a preroll into the web site's player type; these come without it.
	mainPlayer   = "popout"
	backupPlayer = "embed"
	lastPlayer   = "picture-by-picture"
)

// Variant is one quality of a stream.
type Variant struct {
	Name   string
	URL    string
	Height int
}

type access struct {
	Value     string
	Signature string
}

// token asks for a playback token, as the signed-in user when there is one.
func (c *Client) token(ctx context.Context, it Item, player string) (access, error) {
	vod := it.Type == "vod"
	login, id := it.Login, ""
	if vod {
		login, id = "", it.Key
	}
	body := []persisted{operation("PlaybackAccessToken", tokenHash, map[string]any{
		"isLive": !vod, "isVod": vod, "login": login, "vodID": id, "playerType": player,
	})}
	var r []struct {
		Data struct {
			Stream *access `json:"streamPlaybackAccessToken"`
			Video  *access `json:"videoPlaybackAccessToken"`
		}
	}
	try := func(user bool) (access, error) {
		r = nil
		if err := c.gql(ctx, body, user, nil, &r); err != nil {
			return access{}, err
		}
		if len(r) > 0 {
			if t := r[0].Data.Stream; t != nil && t.Value != "" {
				return *t, nil
			}
			if t := r[0].Data.Video; t != nil && t.Value != "" {
				return *t, nil
			}
		}
		return access{}, ErrEmpty
	}
	if c.signedIn() {
		if t, err := try(true); err == nil {
			return t, nil
		}
	}
	t, err := try(false)
	if err != nil && vod {
		return access{}, ErrSubOnly
	}
	if err != nil {
		return access{}, ErrOffline
	}
	return t, nil
}

func usher(it Item, t access) string {
	path := "api/channel/hls/" + url.PathEscape(it.Login) + ".m3u8"
	if it.Type == "vod" {
		path = "vod/" + url.PathEscape(it.Key) + ".m3u8"
	}
	q := url.Values{
		"player": {"twitchweb"}, "token": {t.Value}, "sig": {t.Signature},
		"allow_source": {"true"}, "allow_audio_only": {"true"}, "type": {"any"},
		"fast_bread": {"true"},
		"p":          {strconv.Itoa(rand.IntN(1_000_000))},
	}
	return usherURL + path + "?" + q.Encode()
}

var (
	mediaName  = regexp.MustCompile(`NAME="([^"]+)"`)
	resolution = regexp.MustCompile(`RESOLUTION=\d+x(\d+)`)
)

// variants reads the master playlist by hand: Twitch's own tags are not standard HLS.
func variants(master string) []Variant {
	var out []Variant
	name, height := "", 0
	for line := range strings.SplitSeq(master, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			if m := mediaName.FindStringSubmatch(line); m != nil {
				name = m[1]
			}
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			height = 0
			if m := resolution.FindStringSubmatch(line); m != nil {
				height, _ = strconv.Atoi(m[1])
			}
		case strings.HasPrefix(line, "http"):
			if name == "" {
				name = "Quality " + strconv.Itoa(len(out)+1)
			}
			out = append(out, Variant{Name: name, URL: line, Height: height})
			name, height = "", 0
		}
	}
	return out
}

func (c *Client) fetchText(ctx context.Context, u string) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, callTime)
	defer cancel()
	req, err := newGet(ctx, u)
	if err != nil {
		return "", 0, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, playlistMost))
	if err != nil {
		return "", res.StatusCode, err
	}
	if res.StatusCode >= 300 {
		return "", res.StatusCode, fmt.Errorf("twitch: playlist: HTTP %d", res.StatusCode)
	}
	return string(body), res.StatusCode, nil
}

// Variants are a stream's qualities for one player type, best first, without audio only.
func (c *Client) Variants(ctx context.Context, it Item, player string) ([]Variant, error) {
	t, err := c.token(ctx, it, player)
	if err != nil {
		if it.Type == "vod" {
			return c.subOnly(ctx, it)
		}
		return nil, err
	}
	text, code, err := c.fetchText(ctx, usher(it, t))
	switch {
	case (code == http.StatusForbidden || code == http.StatusNotFound) && it.Type == "vod":
		return c.subOnly(ctx, it)
	case code == http.StatusForbidden || code == http.StatusNotFound:
		return nil, ErrOffline
	case err != nil:
		return nil, err
	}
	var out []Variant
	for _, v := range variants(text) {
		if v.Name != "audio_only" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil, ErrOffline
	}
	return out, nil
}

// Pick chooses the quality called want, else the best one no taller than tallest (the
// screen: a bigger picture only costs decoding and bandwidth).
func Pick(vs []Variant, want string, tallest int) Variant {
	for _, v := range vs {
		if want != "" && v.Name == want {
			return v
		}
	}
	for _, v := range vs {
		if tallest <= 0 || v.Height == 0 || v.Height <= tallest {
			return v
		}
	}
	return vs[len(vs)-1]
}

// subOnly rebuilds a subscriber-only past broadcast's playlists from the CDN path its
// seek previews live under.
func (c *Client) subOnly(ctx context.Context, it Item) ([]Variant, error) {
	var r struct {
		Video *struct {
			BroadcastType   string
			CreatedAt       string
			SeekPreviewsURL string
			Owner           struct{ Login string }
		}
	}
	q := "{video(id:" + quote(it.Key) + "){broadcastType createdAt seekPreviewsURL owner{login}}}"
	if err := c.query(ctx, q, &r); err != nil || r.Video == nil {
		return nil, ErrSubOnly
	}
	v := r.Video
	u, err := url.Parse(v.SeekPreviewsURL)
	if err != nil || u.Host == "" {
		return nil, ErrSubOnly
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	special := ""
	for i, p := range parts {
		if p == "storyboards" && i > 0 {
			special = parts[i-1]
		}
	}
	if special == "" {
		return nil, ErrSubOnly
	}
	qualities := [][2]string{{"chunked", "Source"}, {"1080p60", "1080p60"}, {"720p60", "720p60"},
		{"480p30", "480p30"}, {"360p30", "360p30"}, {"160p30", "160p30"}}
	heights := map[string]int{"Source": 0, "1080p60": 1080, "720p60": 720, "480p30": 480,
		"360p30": 360, "160p30": 160}
	var out []Variant
	for _, q := range qualities {
		p := "https://" + u.Host + "/" + special + "/" + q[0] + "/index-dvr.m3u8"
		if strings.EqualFold(v.BroadcastType, "highlight") {
			p = "https://" + u.Host + "/" + special + "/" + q[0] + "/highlight-" + it.Key + ".m3u8"
		}
		text, _, err := c.fetchText(ctx, p)
		if err == nil && (strings.Contains(text, ".ts") || strings.Contains(text, ".mp4")) {
			out = append(out, Variant{Name: q[1], URL: p, Height: heights[q[1]]})
		}
	}
	if len(out) == 0 {
		return nil, ErrSubOnly
	}
	return out, nil
}
