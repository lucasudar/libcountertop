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
	reloads    = 3
	resumeEdge = 15 * time.Second
	frozenFor  = 10 * time.Second
)

type PlayerOptions struct {
	Output   playback.Output
	Target   func() playback.Target
	Tallest  int
	Resample func(from int) func(stereo []int16) []int16
	HTTP     *http.Client
	Changed  func()
}

type Choices struct {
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
	blocker *Blocker
	toast   string
	toastAt time.Time
	resumes map[string]time.Duration
	choices func() Choices
	quality []Variant
	picked  string
	pickFor string
	stopped func(Item)
	caps    map[string]int
	upWait  map[string]time.Duration
	probing map[string]bool
	stand   *standIns
	watched string
}

type playing struct {
	item                 Item
	height               int
	auto                 bool
	began                time.Time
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
	shown                int
	shownAt              time.Time
}

func (n *playing) position() time.Duration {
	if n.item.Type != "vod" {
		return 0
	}
	return n.at
}

func (n *playing) frozen(paused bool, at time.Time) bool {
	if n.shownAt.IsZero() {
		return false
	}
	if paused {
		n.shownAt = at
	}
	return at.Sub(n.shownAt) > frozenFor
}

func NewPlayer(o PlayerOptions, c *Client, choices func() Choices) *Player {
	p := &Player{o: o, client: c, choices: choices, resumes: map[string]time.Duration{},
		caps: map[string]int{}, upWait: map[string]time.Duration{}, probing: map[string]bool{}}
	p.chat = &Chat{Changed: p.changed}
	return p
}

func (p *Player) Chat() *Chat { return p.chat }

func (p *Player) Quality(it Item) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pickFor != it.RatingKey {
		return ""
	}
	return p.picked
}

func (p *Player) SetQuality(it Item, name string) {
	p.mu.Lock()
	p.picked, p.pickFor = name, it.RatingKey
	p.mu.Unlock()
}

func (p *Player) Qualities() []Variant {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Variant(nil), p.quality...)
}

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
	p.halt(false, p.standsInFor(it))
	err := p.start(it, from, 0)
	if err != nil {
		if p.standsInFor(it) {
			p.dropStandIns()
		}
		p.o.Output.Failed(err)
	}
	return err
}

func (p *Player) standsInFor(it Item) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stand != nil && p.stand.item.Login == it.Login
}

func (p *Player) start(it Item, from time.Duration, tries int) error {
	ch := p.choices()
	quality := p.Quality(it)
	asking, done := context.WithTimeout(context.Background(), 2*callTime)
	vs, err := p.client.Variants(asking, it, mainPlayer)
	done()
	if err != nil {
		return err
	}
	tallest := p.tallest()
	p.mu.Lock()
	if c := p.caps[it.Login]; c > 0 && quality == "" && (tallest <= 0 || c < tallest) {
		tallest = c
	}
	p.mu.Unlock()
	v := Pick(vs, quality, tallest)
	slog.Info("twitch play", "item", it.RatingKey, "quality", v.Name, "height", v.Height)
	b := &Blocker{Block: ch.AdBlock && it.Type == "live"}
	if b.Block {
		b.Backup = p.standIn(it, v.Name)
		b.Leak = func() { slog.Info("twitch ad played through", "channel", it.Login) }
	} else {
		p.dropStandIns()
	}
	media := cast.Media{
		ContentID:   v.URL,
		ContentURL:  v.URL,
		ContentType: HLSType,
		StreamType:  "BUFFERED",
		Duration:    it.Duration.Seconds(),
		Metadata:    cast.Metadata{Title: it.Title, Subtitle: it.Show},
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
		auto: quality == "", began: time.Now(), probe: p.probing[it.Login]}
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
	settleTime  = 4 * time.Second
	judgeEvery  = 5 * time.Second
	judgeLeast  = 100
	dropsMost   = 0.15
	dropsSmooth = 0.02
	swapQuiet   = 20 * time.Second
	upFirst     = 2 * time.Minute
	upLongest   = 30 * time.Minute
)

func (p *Player) played(shown, dropped int) {
	p.mu.Lock()
	now := p.playing
	if now != nil && shown != now.shown {
		now.shown, now.shownAt = shown, time.Now()
	}
	if now == nil || !now.auto || now.stepping || time.Since(now.began) < settleTime {
		p.mu.Unlock()
		return
	}
	if b := p.blocker; b != nil && time.Since(b.Swapped()) < swapQuiet {
		now.winAt = time.Time{}
		now.smoothSince = time.Time{}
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
	it, from := now.item, now.position()
	p.mu.Unlock()
	slog.Info("twitch auto steps down", "channel", it.Login, "dropped", dd, "shown", ds,
		"to", lower)
	safe.Go("twitch step down", func() {
		if err := p.Play(it, from); err != nil {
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
	it, from := now.item, now.position()
	slog.Info("twitch auto steps up", "channel", login, "to", higher, "after", p.wait(login))
	safe.Go("twitch step up", func() {
		if err := p.Play(it, from); err != nil {
			slog.Warn("twitch step up", "channel", login, "err", err)
		}
	})
}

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

var errFrozen = errors.New("twitch: the picture stopped moving")

func (p *Player) standIn(it Item, quality string) func(context.Context) (string, error) {
	p.mu.Lock()
	p.watched = quality
	st := p.stand
	if st != nil && st.item.Login != it.Login {
		st.close()
		st = nil
	}
	if st == nil {
		st = newStandIns(p.client, it, func() (string, int) {
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.watched, p.tallest()
		})
		p.stand = st
	}
	p.mu.Unlock()
	st.warm()
	return st.get
}

func (p *Player) dropStandIns() {
	p.mu.Lock()
	st := p.stand
	p.stand = nil
	p.mu.Unlock()
	if st != nil {
		st.close()
	}
}

func (p *Player) Stop() { p.stop(true) }

func (p *Player) stop(halt bool) { p.halt(halt, false) }

// halt ends what plays; a reload of the same channel keeps its warm stand-ins.
func (p *Player) halt(halt, reload bool) {
	if !reload {
		p.dropStandIns()
	}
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
		err := player.Failed()
		if err == nil && seen && now.item.Type == "live" {
			paused := player.Paused()
			p.mu.Lock()
			frozen := now.frozen(paused, time.Now())
			p.mu.Unlock()
			if frozen {
				err = errFrozen
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("twitch play", "item", now.item.RatingKey, "err", err)
			tries := now.tries
			if time.Since(now.began) > time.Minute {
				tries = 0
			}
			if now.item.Type == "live" && tries < reloads {
				p.mu.Lock()
				p.playing = nil
				p.mu.Unlock()
				now.cancel()
				if err := p.start(now.item, 0, tries+1); err == nil {
					return
				}
			}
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
