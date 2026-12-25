package twitch

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ygelfand/libcountertop/pkg/runtime/safe"
)

// Stand-ins follow twitch-lite-webos: every new playback session opens with its own ad
// (about 26 s), so asking for a fresh one when a mid-roll starts brings that ad along.
// The sessions are opened with the stream instead, kept even while they carry their own
// ad, and read every warmEvery, so they are already clean when one is needed. Only a
// session whose playlist Twitch refuses is thrown away.
const (
	warmEvery   = 8 * time.Second
	standBudget = 4 * time.Second
	settleWait  = 700 * time.Millisecond
	refusedWait = 2 * warmEvery
)

// kind is a player type, and a platform when the token is asked for with the account.
type kind struct {
	player   string
	platform string
}

func (k kind) String() string {
	if k.platform == "" {
		return k.player
	}
	return k.player + "@" + k.platform
}

var (
	signedKinds = []kind{{"autoplay", "android"}, {"picture-by-picture", "web"}}
	anonKinds   = []kind{
		{"embed", ""},
		{"popout", ""},
		{"picture-by-picture", ""},
		{"autoplay", ""},
	}
)

type session struct {
	vs      []Variant
	err     error
	at      time.Time
	pending chan struct{}
}

// standIns holds the stand-in sessions of one channel; they outlive reloads of it.
type standIns struct {
	client  *Client
	item    Item
	kinds   []kind
	quality func() (string, int)

	mu       sync.Mutex
	sessions map[int]*session
	last     int
	stop     context.CancelFunc
}

func newStandIns(c *Client, it Item, quality func() (string, int)) *standIns {
	kinds := anonKinds
	if c.signedIn() {
		kinds = append(append([]kind(nil), signedKinds...), anonKinds...)
	}
	return &standIns{
		client:   c,
		item:     it,
		kinds:    kinds,
		quality:  quality,
		sessions: map[int]*session{},
	}
}

// warm opens the sessions and keeps reading them until close.
func (s *standIns) warm() {
	s.mu.Lock()
	if s.stop != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	s.mu.Unlock()
	safe.Go("twitch stand-ins", func() {
		tick := time.NewTicker(warmEvery)
		defer tick.Stop()
		for {
			for i := range s.kinds {
				safe.Go("twitch stand-in warm", func() { _, _, _ = s.list(ctx, i) })
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	})
}

func (s *standIns) close() {
	s.mu.Lock()
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	s.mu.Unlock()
}

// session returns the session of kind i, opening it if there is none.
func (s *standIns) session(ctx context.Context, i int) ([]Variant, error) {
	s.mu.Lock()
	if se := s.sessions[i]; se != nil {
		s.mu.Unlock()
		select {
		case <-se.pending:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if se.err != nil {
			return nil, se.err
		}
		return se.vs, nil
	}
	se := &session{pending: make(chan struct{})}
	s.sessions[i] = se
	s.mu.Unlock()

	k := s.kinds[i]
	// Opened on its own clock: a caller giving up must not leave a half-made session.
	octx, cancel := context.WithTimeout(context.Background(), callTime)
	t, err := s.client.tokenAs(octx, s.item, k.player, k.platform, k.platform != "")
	var vs []Variant
	if err == nil {
		vs, err = s.client.master(octx, s.item, t)
	}
	cancel()
	se.vs, se.err, se.at = vs, err, time.Now()
	close(se.pending)
	if err != nil {
		slog.Debug(
			"twitch stand-in refused",
			"channel",
			s.item.Login,
			"kind",
			k.String(),
			"err",
			err,
		)
		// A kind Twitch refuses is not asked for again right away.
		time.AfterFunc(refusedWait, func() { s.forget(i, se) })
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		return nil, err
	}
	return vs, nil
}

func (s *standIns) forget(i int, se *session) {
	s.mu.Lock()
	if s.sessions[i] == se {
		delete(s.sessions, i)
	}
	s.mu.Unlock()
}

// list reads the media playlist of kind i in the quality being watched, or the nearest.
func (s *standIns) list(ctx context.Context, i int) (string, bool, error) {
	vs, err := s.session(ctx, i)
	if err != nil {
		return "", false, err
	}
	name, tallest := s.quality()
	v := Pick(vs, name, tallest)
	same := v.Name == name
	text, code, err := s.client.fetchText(ctx, v.URL)
	if err != nil {
		// Only a refused URL ends the session: a network blip must not restart its ad.
		if code >= 400 && code < 500 {
			s.mu.Lock()
			if se := s.sessions[i]; se != nil && se.vs != nil && sameVariants(se.vs, vs) {
				delete(s.sessions, i)
			}
			s.mu.Unlock()
		}
		return "", false, err
	}
	return text, same, nil
}

func sameVariants(a, b []Variant) bool {
	return len(a) == len(b) && (len(a) == 0 || a[0].URL == b[0].URL)
}

// clean is an ad-free playlist with stream segments.
func clean(text string) bool {
	if !strings.Contains(text, "#EXTINF:") {
		return false
	}
	return parse(text).usable()
}

// get returns a clean stand-in playlist within standBudget. All sessions are read at once
// and the clean one reaching furthest into the stream wins: the sessions sit at different
// distances behind the live edge, and one a few seconds behind the main playlist leaves
// the player waiting on a segment it does not have yet.
func (s *standIns) get(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, standBudget)
	defer cancel()

	type answer struct {
		i    int
		text string
		edge time.Time
		same bool
	}
	answers := make(chan answer, len(s.kinds))
	for i := range s.kinds {
		safe.Go("twitch stand-in", func() {
			text, same, err := s.list(ctx, i)
			if err != nil || !clean(text) {
				answers <- answer{i: -1}
				return
			}
			answers <- answer{i: i, text: text, edge: edge(text), same: same}
		})
	}
	var best answer
	best.i = -1
	var settle <-chan time.Time
	for left := len(s.kinds); left > 0; {
		select {
		case a := <-answers:
			left--
			if a.i >= 0 && (best.i < 0 || better(a.same, a.edge, best.same, best.edge)) {
				best = a
			}
			if best.i >= 0 && settle == nil {
				// A slow session must not hold the playlist up for long.
				settle = time.After(settleWait)
			}
			continue
		case <-settle:
		case <-ctx.Done():
		}
		break
	}
	if best.i < 0 {
		return "", errNoBackup
	}
	s.mu.Lock()
	changed := s.last != best.i
	s.last = best.i
	s.mu.Unlock()
	if changed {
		slog.Info("twitch ad stand-in", "channel", s.item.Login, "kind", s.kinds[best.i].String(),
			"edge", best.edge.Format(time.TimeOnly))
	}
	return best.text, nil
}

// better prefers a stand-in in the quality being watched: a decoder switching between
// 1080p and the 360p previews mid-stream can stall. Among equals, the freshest wins.
func better(same bool, at time.Time, bestSame bool, bestAt time.Time) bool {
	if same != bestSame {
		return same
	}
	return at.After(bestAt)
}

// edge is where a media playlist ends in stream time.
func edge(text string) time.Time {
	p := parse(text)
	if n := len(p.segments); n > 0 {
		last := p.segments[n-1]
		return last.at.Add(time.Duration(last.dur * float64(time.Second)))
	}
	return time.Time{}
}

var errNoBackup = errors.New("twitch: no ad-free playlist")
