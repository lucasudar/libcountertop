package twitch

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	thumbW, thumbH = 440, 248
	boxW, boxH     = 285, 380

	// Sections, and the rows the app shows; see Service.Sections.
	SectionLive      = "live"
	SectionFollowing = "following"

	rowFollowed = "followed"
	rowTop      = "top"
	rowGame     = "game"
)

type Section struct {
	Key   string
	Title string
	Type  string
}

type Hub struct {
	Title      string
	Key        string
	Identifier string
	Items      []Item
	More       bool
}

type Sort struct {
	Key     string
	Title   string
	Desc    string
	Default string
	Letters bool
}

type Letter struct {
	Title string
	Key   string
	Size  int
}

// Query narrows a section's list; Genre is a category (game) name.
type Query struct {
	Sort      string
	Unwatched bool
	Genre     string
}

type Category struct {
	Title string
	Genre string
	Art   string
	Blend string
}

// Item is a live stream ("live"), a past broadcast ("vod") or a channel ("channel").
type Item struct {
	RatingKey string
	Key       string
	Type      string
	Title     string
	Show      string
	Season    string
	Summary   string
	Year      int
	Season0   int
	Episode   int
	Thumb     string
	Poster    string
	Art       string
	Duration  time.Duration
	Offset    time.Duration
	Viewed    bool
	Children  int
	Unwatched int
	Media     []Media
	Subtitles []Subtitle
	Provider  string

	// Login is the channel; Viewers counts a live stream's audience.
	Login   string
	Viewers int
}

type Subtitle struct {
	ID       string
	Part     string
	Title    string
	Selected bool
}

type Media struct {
	Container string
	Video     string
	Audio     string
	Width     int
	Height    int
	Parts     []Part
}

type Part struct {
	Key       string
	Container string
}

func (i Item) Playable() bool { return i.Type == "live" || i.Type == "vod" }

func (i Item) Progress() float64 {
	if i.Duration <= 0 || i.Offset <= 0 {
		return 0
	}
	return min(float64(i.Offset)/float64(i.Duration), 1)
}

// What Twitch's GraphQL sends back.

type gqlStream struct {
	ID              string
	Title           string
	ViewersCount    int
	PreviewImageURL string
	Broadcaster     struct {
		Login       string
		DisplayName string
	}
	Game *struct{ DisplayName string }
}

type gqlVideo struct {
	ID                  string
	Title               string
	LengthSeconds       int
	ViewCount           int
	CreatedAt           string
	PreviewThumbnailURL string
	Game                *struct{ DisplayName string }
}

type edges[T any] struct {
	Edges []struct {
		Cursor string
		Node   T
	}
}

const streamFields = "id title viewersCount previewImageURL(width:440,height:248) " +
	"broadcaster{login displayName} game{displayName}"

func gameName(g *struct{ DisplayName string }) string {
	if g == nil {
		return ""
	}
	return g.DisplayName
}

func liveItem(s gqlStream) Item {
	it := Item{
		RatingKey: "live:" + s.Broadcaster.Login, Key: s.Broadcaster.Login, Type: "live",
		Title: s.Broadcaster.DisplayName, Summary: s.Title, Show: gameName(s.Game),
		Thumb: s.PreviewImageURL, Login: s.Broadcaster.Login, Viewers: s.ViewersCount,
	}
	it.Poster, it.Art = it.Thumb, it.Thumb
	return it
}

func vodItem(v gqlVideo, login, name string) Item {
	it := Item{
		RatingKey: "vod:" + v.ID, Key: v.ID, Type: "vod", Title: v.Title, Show: name,
		Season: gameName(v.Game), Summary: gameName(v.Game), Thumb: v.PreviewThumbnailURL,
		Duration: time.Duration(v.LengthSeconds) * time.Second, Login: login,
		Viewers: v.ViewCount,
	}
	if it.Title == "" {
		it.Title = "Untitled"
	}
	if t, err := time.Parse(time.RFC3339, v.CreatedAt); err == nil {
		it.Year = t.Year()
	}
	it.Poster, it.Art = it.Thumb, it.Thumb
	return it
}

// cursors remembers the cursor that opens each page of a list, as Twitch pages by cursor.
type cursors struct {
	mu   sync.Mutex
	next map[string]string
}

func (c *cursors) get(list string, page int) (string, bool) {
	if page == 0 {
		return "", true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.next[list+"#"+strconv.Itoa(page)]
	return cur, ok
}

func (c *cursors) put(list string, page int, cur string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.next == nil {
		c.next = map[string]string{}
	}
	c.next[list+"#"+strconv.Itoa(page+1)] = cur
}

func after(cur string) string {
	if cur == "" {
		return ""
	}
	return ",after:" + quote(cur)
}

// TopStreams lists the most watched live streams, or one category's.
func (c *Client) TopStreams(ctx context.Context, game, cursor string, n int) ([]Item, string, error) {
	q := fmt.Sprintf("{streams(first:%d%s){edges{cursor node{%s}}}}", n, after(cursor),
		streamFields)
	var r struct {
		Streams edges[gqlStream]
		Game    *struct{ Streams edges[gqlStream] }
	}
	if game != "" {
		q = fmt.Sprintf("{game(name:%s){streams(first:%d%s){edges{cursor node{%s}}}}}",
			quote(game), n, after(cursor), streamFields)
	}
	if err := c.query(ctx, q, &r); err != nil {
		return nil, "", err
	}
	list := r.Streams
	if r.Game != nil {
		list = r.Game.Streams
	}
	out := make([]Item, 0, len(list.Edges))
	next := ""
	for _, e := range list.Edges {
		out = append(out, liveItem(e.Node))
		next = e.Cursor
	}
	if len(list.Edges) < n {
		next = ""
	}
	return out, next, nil
}

// Games lists categories by viewers.
func (c *Client) Games(ctx context.Context, n int) ([]Category, error) {
	q := fmt.Sprintf("{games(first:%d,options:{sort:VIEWER_COUNT}){edges{cursor "+
		"node{name displayName boxArtURL(width:%d,height:%d) viewersCount}}}}", n, boxW, boxH)
	var r struct {
		Games edges[struct {
			Name        string
			DisplayName string
			BoxArtURL   string
		}]
	}
	if err := c.query(ctx, q, &r); err != nil {
		return nil, err
	}
	out := make([]Category, 0, len(r.Games.Edges))
	for _, e := range r.Games.Edges {
		out = append(out, Category{Title: e.Node.DisplayName, Genre: e.Node.Name,
			Art: e.Node.BoxArtURL})
	}
	return out, nil
}

var sized = regexp.MustCompile(`-\d+x\d+(\.\w+)$`)

func avatar(u string, side int) string {
	return sized.ReplaceAllString(u, "-"+strconv.Itoa(side)+"x"+strconv.Itoa(side)+"$1")
}

type gqlUser struct {
	Login           string
	DisplayName     string
	ProfileImageURL string
	Stream          *struct{ ViewersCount int }
}

func channelItem(u gqlUser) Item {
	it := Item{
		RatingKey: "channel:" + u.Login, Key: u.Login, Type: "channel", Title: u.DisplayName,
		Login: u.Login, Thumb: avatar(u.ProfileImageURL, 300),
	}
	it.Poster = it.Thumb
	if u.Stream != nil {
		it.Viewers, it.Summary = u.Stream.ViewersCount, "live"
	}
	return it
}

// Search finds channels, live ones first, an exact login on top.
func (c *Client) Search(ctx context.Context, text string) ([]Item, error) {
	fields := "{login displayName profileImageURL(width:150) stream{viewersCount}}"
	var found struct {
		SearchFor struct {
			Channels struct {
				Edges []struct{ Item gqlUser }
			}
		}
	}
	var exact struct{ User *gqlUser }
	var wg sync.WaitGroup
	wg.Go(func() {
		_ = c.query(ctx, "{searchFor(userQuery:"+quote(text)+
			`,platform:"web",options:{targets:[{index:CHANNEL}]}){channels{edges{item{... on User`+
			fields+"}}}}}", &found)
	})
	login := strings.ToLower(strings.Join(strings.Fields(text), ""))
	wg.Go(func() { _ = c.query(ctx, "{user(login:"+quote(login)+")"+fields+"}", &exact) })
	wg.Wait()
	var users []gqlUser
	if exact.User != nil {
		users = append(users, *exact.User)
	}
	for _, e := range found.SearchFor.Channels.Edges {
		if e.Item.Login != "" && !slices.ContainsFunc(users, func(u gqlUser) bool {
			return u.Login == e.Item.Login
		}) {
			users = append(users, e.Item)
		}
	}
	slices.SortStableFunc(users, func(a, b gqlUser) int {
		la, lb := a.Stream != nil, b.Stream != nil
		switch {
		case la && !lb:
			return -1
		case lb && !la:
			return 1
		}
		return 0
	})
	out := make([]Item, 0, len(users))
	for _, u := range users {
		out = append(out, channelItem(u))
	}
	return out, nil
}

// Channel is one channel's live stream (when on air) and past broadcasts.
func (c *Client) Channel(ctx context.Context, login string) (Item, []Item, error) {
	q := fmt.Sprintf("{user(login:%s){login displayName profileImageURL(width:300) "+
		"stream{%s} videos(first:%d,type:ARCHIVE,sort:TIME){edges{cursor node{id title "+
		"lengthSeconds viewCount createdAt previewThumbnailURL(width:%d,height:%d) "+
		"game{displayName}}}}}}", quote(login), streamFields, 48, thumbW, thumbH)
	var r struct {
		User *struct {
			Login           string
			DisplayName     string
			ProfileImageURL string
			Stream          *gqlStream
			Videos          edges[gqlVideo]
		}
	}
	if err := c.query(ctx, q, &r); err != nil {
		return Item{}, nil, err
	}
	if r.User == nil {
		return Item{}, nil, fmt.Errorf("twitch: channel %s not found", login)
	}
	u := r.User
	ch := channelItem(gqlUser{Login: u.Login, DisplayName: u.DisplayName,
		ProfileImageURL: u.ProfileImageURL})
	var items []Item
	if u.Stream != nil {
		s := *u.Stream
		s.Broadcaster.Login, s.Broadcaster.DisplayName = u.Login, u.DisplayName
		live := liveItem(s)
		ch.Summary, ch.Viewers, ch.Art = s.Title, s.ViewersCount, live.Thumb
		items = append(items, live)
	}
	for _, e := range u.Videos.Edges {
		items = append(items, vodItem(e.Node, u.Login, u.DisplayName))
	}
	ch.Children = len(items)
	return ch, items, nil
}

// Live is one channel's stream when it is on air.
func (c *Client) Live(ctx context.Context, login string) (Item, error) {
	ch, items, err := c.Channel(ctx, login)
	if err != nil {
		return Item{}, err
	}
	if len(items) > 0 && items[0].Type == "live" {
		return items[0], nil
	}
	return ch, ErrOffline
}

// Video is one past broadcast.
func (c *Client) Video(ctx context.Context, id string) (Item, error) {
	q := fmt.Sprintf("{video(id:%s){id title lengthSeconds viewCount createdAt "+
		"previewThumbnailURL(width:%d,height:%d) game{displayName} owner{login displayName}}}",
		quote(id), thumbW, thumbH)
	var r struct {
		Video *struct {
			gqlVideo
			Owner struct{ Login, DisplayName string }
		}
	}
	if err := c.query(ctx, q, &r); err != nil {
		return Item{}, err
	}
	if r.Video == nil {
		return Item{}, fmt.Errorf("twitch: video %s not found", id)
	}
	return vodItem(r.Video.gqlVideo, r.Video.Owner.Login, r.Video.Owner.DisplayName), nil
}

// Followed lists the signed-in user's followed channels that are live.
func (c *Client) Followed(ctx context.Context, user, cursor string, n int) ([]Item, string, error) {
	q := url.Values{"user_id": {user}, "first": {strconv.Itoa(n)}}
	if cursor != "" {
		q.Set("after", cursor)
	}
	var r struct {
		Data []struct {
			Login   string `json:"user_login"`
			Name    string `json:"user_name"`
			Title   string `json:"title"`
			Game    string `json:"game_name"`
			Viewers int    `json:"viewer_count"`
			Thumb   string `json:"thumbnail_url"`
		}
		Pagination struct{ Cursor string }
	}
	if err := c.helix(ctx, "streams/followed", q, &r); err != nil {
		return nil, "", err
	}
	out := make([]Item, 0, len(r.Data))
	for _, d := range r.Data {
		s := gqlStream{Title: d.Title, ViewersCount: d.Viewers,
			PreviewImageURL: strings.NewReplacer("{width}", strconv.Itoa(thumbW), "{height}",
				strconv.Itoa(thumbH)).Replace(d.Thumb)}
		s.Broadcaster.Login, s.Broadcaster.DisplayName = d.Login, d.Name
		if d.Game != "" {
			s.Game = &struct{ DisplayName string }{d.Game}
		}
		out = append(out, liveItem(s))
	}
	return out, r.Pagination.Cursor, nil
}

// Follows lists the channels the signed-in user follows, with their avatars.
func (c *Client) Follows(ctx context.Context, user, cursor string, n int) ([]Item, string, error) {
	q := url.Values{"user_id": {user}, "first": {strconv.Itoa(n)}}
	if cursor != "" {
		q.Set("after", cursor)
	}
	var r struct {
		Data []struct {
			ID    string `json:"broadcaster_id"`
			Login string `json:"broadcaster_login"`
			Name  string `json:"broadcaster_name"`
		}
		Pagination struct{ Cursor string }
	}
	if err := c.helix(ctx, "channels/followed", q, &r); err != nil {
		return nil, "", err
	}
	pics := map[string]string{}
	if len(r.Data) > 0 {
		ids := url.Values{}
		for _, d := range r.Data {
			ids.Add("id", d.ID)
		}
		var users struct {
			Data []struct {
				ID  string `json:"id"`
				Pic string `json:"profile_image_url"`
			}
		}
		if err := c.helix(ctx, "users", ids, &users); err == nil {
			for _, u := range users.Data {
				pics[u.ID] = u.Pic
			}
		}
	}
	out := make([]Item, 0, len(r.Data))
	for _, d := range r.Data {
		out = append(out, channelItem(gqlUser{Login: d.Login, DisplayName: d.Name,
			ProfileImageURL: pics[d.ID]}))
	}
	return out, r.Pagination.Cursor, nil
}

func newGet(ctx context.Context, u string) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
}
