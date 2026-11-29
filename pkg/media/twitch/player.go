package twitch

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/ygelfand/libcountertop/pkg/media/cast"
	"github.com/ygelfand/libcountertop/pkg/media/playback"
	"github.com/ygelfand/libcountertop/pkg/media/urlplayer"
	"github.com/ygelfand/libcountertop/pkg/runtime/safe"
	msg "github.com/ygelfand/libcountertop/pkg/say"
)

const (
	watchEvery = time.Second
	// A live stream that fails is reloaded with a fresh token this many times.
	reloads = 3
	// Resume points closer than this to either end are not kept.
	resumeEdge = 15 * time.Second
)

type PlayerOptions struct {
	Output   playback.Output
	Target   func() playback.Target
	Tallest  int
	Resample func(from int) func(stereo []int16) []int16
	HTTP     *http.Client
	Changed  func()
}

// Choices are what the player reads from the app's settings at each play.
type Choices struct {
	Quality string
	AdBlock bool
	Chat    bool
	Points  bool
	User    string
}

type Player struct {
	o      PlayerOptions
	client *Client
	chat   *Chat

	mu      sync.Mutex
	player  *urlplayer.Player
	playing *playing
	failed  *Item
	blocker *Blocker
	toast   string
	toastAt time.Time
	resumes map[string]time.Duration
	choices func() Choices
	quality []Variant
	stopped func(Item)
	// caps holds, per channel, the tallest picture Auto found the decoder keeps up with.
	caps map[string]int
	// upWait is how long a channel must play smoothly before Auto tries a better quality;
	// it doubles each time a try fails. probing marks the play that is such a try.
	upWait  map[string]time.Duration
	probing map[string]bool
}

type playing struct {
	item   Item
	height int
	auto   bool
	began  time.Time
	// The drop window Auto judges by.
	winAt                time.Time
	winShown, winDropped int
	stepping             bool
	smoothSince          time.Time
	probe                bool
	cancel               context.CancelFunc
	at                   time.Duration
	ended                bool
	tries                int
	from                 time.Duration
}

func NewPlayer(o PlayerOptions, c *Client, choices func() Choices) *Player {
	p := &Player{o: o, client: c, choices: choices, resumes: map[string]time.Duration{},
		caps: map[string]int{}, upWait: map[string]time.Duration{}, probing: map[string]bool{}}
	p.chat = &Chat{Changed: p.changed}
	return p
}

func (p *Player) Chat() *Chat { return p.chat }

// Qualities are the playing stream's qualities, best first.
func (p *Player) Qualities() []Variant {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Variant(nil), p.quality...)
}

// Toast is a short note to show over the video, such as claimed points.
func (p *Player) Toast() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.toastAt) > 8*time.Second {
		return ""
	}
	return p.toast
}

func (p *Player) note(s string) {
	p.mu.Lock()
	p.toast, p.toastAt = s, time.Now()
	p.mu.Unlock()
	p.changed()
}

func (p *Player) Play(it Item, from time.Duration) error {
	p.stop(false)
	p.mu.Lock()
	p.failed = nil
	p.mu.Unlock()
	return p.start(it, from, 0)
}

func (p *Player) start(it Item, from time.Duration, tries int) error {
	ch := p.choices()
	asking, done := context.WithTimeout(context.Background(), 2*callTime)
	vs, err := p.client.Variants(asking, it, mainPlayer)
	done()
	if err != nil {
		return err
	}
	tallest := p.tallest()
	p.mu.Lock()
	if c := p.caps[it.Login]; c > 0 && ch.Quality == "" && (tallest <= 0 || c < tallest) {
		tallest = c
	}
	p.mu.Unlock()
	v := Pick(vs, ch.Quality, tallest)
	slog.Info("twitch play", "item", it.RatingKey, "quality", v.Name, "height", v.Height)
	b := &Blocker{Block: ch.AdBlock && it.Type == "live"}
	if b.Block {
		b.Backup = p.backup(it, v.Name)
		b.Leak = func() { slog.Info("twitch ad played through", "channel", it.Login) }
	}
	media := cast.Media{
		ContentID: v.URL, ContentURL: v.URL, ContentType: HLSType, StreamType: "BUFFERED",
		Duration: it.Duration.Seconds(), Metadata: cast.Metadata{Title: it.Title, Subtitle: it.Show},
	}
	if it.Type == "live" {
		media.StreamType, media.Live = "LIVE", true
		media.Metadata.Subtitle = it.Summary
	}
	if it.Thumb != "" {
		media.Metadata.Images = []cast.Image{{URL: it.Thumb}}
	}
	p.mu.Lock()
	if p.player == nil {
		p.player = urlplayer.New(urlplayer.Options{
			HTTP:     p.o.HTTP,
			Output:   p.o.Output,
			Resample: p.o.Resample,
			Screen:   true,
			Target:   p.o.Target,
			Ready:    p.changed,
			Finished: p.finished,
			Rewrite:  p.rewrite,
			Played:   p.played,
		})
	}
	player := p.player
	p.blocker, p.quality = b, vs
	ctx, cancel := context.WithCancel(context.Background())
	now := &playing{item: it, cancel: cancel, tries: tries, from: from, height: v.Height,
		auto: ch.Quality == "", began: time.Now(), probe: p.probing[it.Login]}
	delete(p.probing, it.Login)
	p.playing = now
	p.mu.Unlock()
	if err := player.Load(media, from, true); err != nil {
		cancel()
		return err
	}
	if it.Type == "live" {
		if ch.Chat {
			p.chat.Join(it.Login)
		}
		if ch.Points && ch.User != "" && p.client.signedIn() {
			pts := &Points{Client: p.client, User: ch.User, Claimed: func(earned, total int) {
				p.note(msg.F("twitch.points_claimed", map[string]any{"N": earned, "Total": total}))
			}}
			safe.Go("twitch points", func() {
				pts.Run(ctx, it.Login, func() bool { return !player.Paused() })
			})
		}
	} else {
		p.chat.Join("")
	}
	safe.Go("twitch follow", func() { p.follow(ctx, player, now) })
	p.changed()
	return nil
}

const (
	settleTime = 4 * time.Second
	judgeEvery = 5 * time.Second
	judgeLeast = 100
	dropsMost  = 0.15
	// Auto tries one quality up after playing this smoothly for upFirst, waiting twice as
	// long after each failed try, up to upLongest.
	dropsSmooth = 0.02
	upFirst     = 2 * time.Minute
	upLongest   = 30 * time.Minute
)

// played watches the decoder while Auto chooses: when it drops too many pictures, the
// stream steps down one quality, and the channel keeps that ceiling for the session.
func (p *Player) played(shown, dropped int) {
	p.mu.Lock()
	now := p.playing
	if now == nil || !now.auto || now.stepping || time.Since(now.began) < settleTime {
		p.mu.Unlock()
		return
	}
	if now.winAt.IsZero() || shown < now.winShown || dropped < now.winDropped {
		now.winAt, now.winShown, now.winDropped = time.Now(), shown, dropped
		p.mu.Unlock()
		return
	}
	if time.Since(now.winAt) < judgeEvery {
		p.mu.Unlock()
		return
	}
	ds, dd := shown-now.winShown, dropped-now.winDropped
	now.winAt, now.winShown, now.winDropped = time.Now(), shown, dropped
	if ds+dd < judgeLeast {
		p.mu.Unlock()
		return
	}
	share := float64(dd) / float64(ds+dd)
	if share <= dropsMost {
		p.maybeUp(now, share)
		p.mu.Unlock()
		return
	}
	now.smoothSince = time.Time{}
	if now.probe {
		p.upWait[now.item.Login] = min(2*p.wait(now.item.Login), upLongest)
	}
	lower := 0
	for _, v := range p.quality {
		if v.Height > 0 && v.Height < now.height && v.Height > lower {
			lower = v.Height
		}
	}
	if lower == 0 {
		p.mu.Unlock()
		return
	}
	now.stepping = true
	p.caps[now.item.Login] = lower
	it := now.item
	p.mu.Unlock()
	slog.Info("twitch auto steps down", "channel", it.Login, "dropped", dd, "shown", ds,
		"to", lower)
	safe.Go("twitch step down", func() {
		if err := p.Play(it, 0); err != nil {
			slog.Warn("twitch step down", "channel", it.Login, "err", err)
		}
	})
}

func (p *Player) wait(login string) time.Duration {
	if w := p.upWait[login]; w > 0 {
		return w
	}
	return upFirst
}

// maybeUp tries the next better quality once the stream has played smoothly long enough;
// p.mu is held.
func (p *Player) maybeUp(now *playing, share float64) {
	if share > dropsSmooth {
		now.smoothSince = time.Time{}
		return
	}
	if now.smoothSince.IsZero() {
		now.smoothSince = time.Now()
	}
	login := now.item.Login
	if time.Since(now.smoothSince) < p.wait(login) {
		return
	}
	tallest, higher := p.tallest(), 0
	for _, v := range p.quality {
		if v.Height > now.height && (tallest <= 0 || v.Height <= tallest) &&
			(higher == 0 || v.Height < higher) {
			higher = v.Height
		}
	}
	if higher == 0 {
		return
	}
	now.stepping = true
	p.caps[login] = higher
	p.probing[login] = true
	it := now.item
	slog.Info("twitch auto steps up", "channel", login, "to", higher, "after", p.wait(login))
	safe.Go("twitch step up", func() {
		if err := p.Play(it, 0); err != nil {
			slog.Warn("twitch step up", "channel", login, "err", err)
		}
	})
}

// tallest is the picture height Auto may fetch: as much as the decoder takes. A sharper
// source scaled down looks better than the screen's own size, and Auto steps down when the
// decoder falls behind.
func (p *Player) tallest() int { return p.o.Tallest }

func (p *Player) rewrite(ctx context.Context, u string, body []byte) []byte {
	p.mu.Lock()
	b := p.blocker
	p.mu.Unlock()
	if b == nil {
		return body
	}
	return b.Rewrite(ctx, u, body)
}

// backup fetches the ad-free stand-in: the same quality from another player type, the
// small picture-in-picture one as the last resort.
func (p *Player) backup(it Item, quality string) func(context.Context) (string, error) {
	var (
		mu  sync.Mutex
		url string
		at  time.Time
	)
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		for range 2 {
			if url == "" || time.Since(at) > backupLife {
				url = ""
				for _, player := range []string{backupPlayer, lastPlayer} {
					vs, err := p.client.Variants(ctx, it, player)
					if err != nil || len(vs) == 0 {
						continue
					}
					v := Pick(vs, quality, p.tallest())
					url, at = v.URL, time.Now()
					slog.Info("twitch ad stand-in", "channel", it.Login, "player", player,
						"quality", v.Name)
					break
				}
				if url == "" {
					return "", errNoBackup
				}
			}
			text, _, err := p.client.fetchText(ctx, url)
			if err == nil {
				if q := parse(text); q.clean() {
					return text, nil
				}
			}
			url = ""
		}
		return "", errNoBackup
	}
}

var errNoBackup = errors.New("twitch: no ad-free playlist")

func (p *Player) Stop() { p.stop(true) }

func (p *Player) stop(halt bool) {
	p.mu.Lock()
	player, now := p.player, p.playing
	p.playing, p.blocker = nil, nil
	p.mu.Unlock()
	if halt && player != nil {
		_ = player.Stop()
	}
	if now != nil {
		now.cancel()
		p.remember(now, player)
		if p.stopped != nil {
			p.stopped(now.item)
		}
	}
	p.chat.Join("")
	p.changed()
}

func (p *Player) remember(now *playing, player *urlplayer.Player) {
	if now.item.Type != "vod" {
		return
	}
	at := now.at
	if player != nil {
		if live := player.Elapsed(); live > 0 {
			at = live
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if now.ended || at < resumeEdge || at > now.item.Duration-2*resumeEdge {
		delete(p.resumes, now.item.Key)
		return
	}
	p.resumes[now.item.Key] = at
}

// Resume is where a past broadcast stopped on this panel.
func (p *Player) Resume(it Item) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resumes[it.Key]
}

func (p *Player) Paused() bool {
	p.mu.Lock()
	player := p.player
	p.mu.Unlock()
	return player != nil && player.Paused()
}

func (p *Player) Now() (Item, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.playing == nil {
		return Item{}, false
	}
	return p.playing.item, true
}

func (p *Player) Starting() (Item, bool) {
	p.mu.Lock()
	now, player := p.playing, p.player
	p.mu.Unlock()
	if now == nil || player == nil || player.Ready() {
		return Item{}, false
	}
	return now.item, true
}

func (p *Player) Failed() (Item, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failed == nil {
		return Item{}, false
	}
	return *p.failed, true
}

func (p *Player) finished() {
	p.mu.Lock()
	if p.playing != nil {
		p.playing.ended = true
	}
	p.mu.Unlock()
	p.stop(false)
}

func (p *Player) follow(ctx context.Context, player *urlplayer.Player, now *playing) {
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	var seen bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if err := player.Failed(); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("twitch play", "item", now.item.RatingKey, "err", err)
			if now.item.Type == "live" && now.tries < reloads {
				p.mu.Lock()
				p.playing = nil
				p.mu.Unlock()
				now.cancel()
				if err := p.start(now.item, 0, now.tries+1); err == nil {
					return
				}
			}
			p.mu.Lock()
			p.failed = &now.item
			p.mu.Unlock()
			p.stop(false)
			return
		}
		_, shown := player.Shown()
		if shown {
			seen = true
			if at := player.Elapsed(); at > 0 {
				p.mu.Lock()
				now.at = at
				p.mu.Unlock()
			}
		}
		if seen && !shown {
			p.stop(false)
			return
		}
	}
}

func (p *Player) changed() {
	if p.o.Changed != nil {
		p.o.Changed()
	}
}
