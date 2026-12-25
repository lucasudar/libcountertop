package twitch

import (
	"bytes"
	"context"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sameAt     = 600 * time.Millisecond
	remembered = 400

	// With no clean stand-in, the last clean playlist may be repeated this long while an ad
	// fills the whole list, and a starting ad may be filtered this long without new stream
	// segments; after that the ad plays (muted by the caller) rather than freezing the picture.
	staleFor = 8 * time.Second
	stuckFor = 4 * time.Second
)

type segment struct {
	extinf string
	title  string
	uri    string
	at     time.Time
	dur    float64
	gap    bool
	marked bool
}

type mediaPlaylist struct {
	init     string
	target   int
	sequence int
	ended    bool
	event    bool
	segments []segment
}

type span struct{ from, to time.Time }

var (
	rangeStart    = regexp.MustCompile(`START-DATE="([^"]+)"`)
	rangeDuration = regexp.MustCompile(`(?:^|,)(?:DURATION|PLANNED-DURATION)="?([\d.]+)"?`)
)

// stitchedAd reads an #EXT-X-DATERANGE line Twitch puts around an ad; some ad segments are
// titled "live", so the range is what gives them away.
func stitchedAd(line string) (span, bool) {
	if !strings.Contains(strings.ToLower(line), "stitched-ad") {
		return span{}, false
	}
	m := rangeStart.FindStringSubmatch(line)
	if m == nil {
		return span{}, false
	}
	from, err := time.Parse(time.RFC3339Nano, m[1])
	if err != nil {
		return span{}, false
	}
	length := 30 * time.Second
	if d := rangeDuration.FindStringSubmatch(line[len("#EXT-X-DATERANGE:"):]); d != nil {
		if f, err := strconv.ParseFloat(d[1], 64); err == nil {
			length = time.Duration(f * float64(time.Second))
		}
	}
	return span{from: from, to: from.Add(length)}, true
}

func parse(text string) mediaPlaylist {
	var p mediaPlaylist
	var cur segment
	var ads []span
	defer func() {
		for i, s := range p.segments {
			if s.at.IsZero() {
				continue
			}
			end := s.at.Add(time.Duration(s.dur * float64(time.Second)))
			for _, a := range ads {
				if s.at.Before(a.to) && end.After(a.from) {
					p.segments[i].marked = true
					break
				}
			}
		}
	}()
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-DATERANGE:"):
			if a, ok := stitchedAd(line); ok {
				ads = append(ads, a)
			}
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			p.target, _ = strconv.Atoi(line[len("#EXT-X-TARGETDURATION:"):])
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			p.sequence, _ = strconv.Atoi(line[len("#EXT-X-MEDIA-SEQUENCE:"):])
		case line == "#EXT-X-ENDLIST":
			p.ended = true
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			p.init = line
		case strings.HasPrefix(line, "#EXT-X-PLAYLIST-TYPE:"):
			p.event = true
		case line == "#EXT-X-DISCONTINUITY":
			cur.gap = true
		case strings.HasPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"):
			cur.at, _ = time.Parse(time.RFC3339Nano, line[len("#EXT-X-PROGRAM-DATE-TIME:"):])
		case strings.HasPrefix(line, "#EXTINF:"):
			cur.extinf = line
			d, title, _ := strings.Cut(line[len("#EXTINF:"):], ",")
			cur.dur, _ = strconv.ParseFloat(d, 64)
			cur.title = strings.TrimSpace(title)
		case strings.HasPrefix(line, "#"):
		default:
			cur.uri = line
			p.segments = append(p.segments, cur)
			cur = segment{}
		}
	}
	return p
}

// Twitch titles live segments "live" and ads after the advertiser; past broadcasts have none.
// A segment inside a stitched-ad date range is an ad whatever its title.
func (s segment) ad() bool { return s.marked || (s.title != "" && s.title != "live") }

func (p mediaPlaylist) ads() (ads, live int, late bool) {
	for _, s := range p.segments {
		if s.ad() {
			ads++
			if live > 0 {
				late = true
			}
		} else {
			live++
		}
	}
	return ads, live, late
}

func (p mediaPlaylist) needsBackup() bool {
	ads, live, late := p.ads()
	return ads > 0 && (late || live == 0)
}

func (p mediaPlaylist) clean() bool {
	ads, live, _ := p.ads()
	return ads == 0 && live > 0
}

// usable says a stand-in playlist can replace an ad: it has stream segments and no ad
// starting or filling it. Leftover ad segments at its start are dropped by stripped.
func (p mediaPlaylist) usable() bool {
	_, live, _ := p.ads()
	return live > 0 && !p.needsBackup()
}

func (p mediaPlaylist) stripped() mediaPlaylist {
	var keep []segment
	for _, s := range p.segments {
		if !s.ad() {
			keep = append(keep, s)
		}
	}
	p.segments = keep
	return p
}

func (p mediaPlaylist) write() string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n")
	target := max(p.target, 1)
	b.WriteString("#EXT-X-TARGETDURATION:" + strconv.Itoa(target) + "\n")
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:" + strconv.Itoa(p.sequence) + "\n")
	if p.event {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:EVENT\n")
	}
	if p.init != "" {
		b.WriteString(p.init + "\n")
	}
	for _, s := range p.segments {
		if !s.at.IsZero() {
			b.WriteString("#EXT-X-PROGRAM-DATE-TIME:" + s.at.UTC().Format(time.RFC3339Nano) + "\n")
		}
		b.WriteString("#EXTINF:" + strconv.FormatFloat(s.dur, 'f', 3, 64) + ",\n")
		b.WriteString(s.uri + "\n")
	}
	if p.ended {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.String()
}

type Blocker struct {
	Backup func(ctx context.Context) (string, error)
	Block  bool
	Leak   func()
	// Now is the clock, for tests.
	Now func() time.Time

	mu    sync.Mutex
	seen  []stamp
	last  int
	ready bool

	held      mediaPlaylist
	heldAt    time.Time
	tail      string
	tailSince time.Time
	swapped   time.Time
}

// Swapped is when an ad was last replaced, held over or let through; the picture can stutter
// around it, which says nothing about the connection.
func (b *Blocker) Swapped() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.swapped
}

func (b *Blocker) mark() {
	b.mu.Lock()
	b.swapped = b.now()
	b.mu.Unlock()
}

func (b *Blocker) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

type stamp struct {
	at  time.Time
	seq int
}

func (b *Blocker) Rewrite(ctx context.Context, _ string, body []byte) []byte {
	if bytes.Contains(body, []byte("#EXT-X-STREAM-INF")) {
		return body
	}
	p := parse(string(body))
	if p.ended || p.event {
		return []byte(p.write())
	}
	if b.Block && len(p.segments) > 0 {
		p = b.unad(ctx, p)
	}
	return []byte(b.renumber(p).write())
}

func (b *Blocker) unad(ctx context.Context, p mediaPlaylist) mediaPlaylist {
	ads, live, late := p.ads()
	if ads == 0 {
		b.hold(p)
		return p
	}
	need, all := late || live == 0, live == 0
	if !need {
		// The ad is ending: only its last segments lead the list.
		p = p.stripped()
		b.hold(p)
		return p
	}
	if b.Backup != nil {
		text, err := b.Backup(ctx)
		if err == nil {
			if q := parse(text); q.usable() {
				b.mark()
				return q.stripped()
			}
		}
		slog.Debug("twitch ad stand-in unavailable", "err", err)
	}
	now := b.now()
	b.mu.Lock()
	held, heldAt := b.held, b.heldAt
	b.mu.Unlock()
	if all {
		if len(held.segments) > 0 && now.Sub(heldAt) < staleFor {
			b.mark()
			return held
		}
		b.leak()
		return p
	}
	kept := p.stripped()
	last := kept.segments[len(kept.segments)-1].uri
	b.mu.Lock()
	if b.tail != last {
		b.tail, b.tailSince = last, now
	}
	stuck := now.Sub(b.tailSince) >= stuckFor
	b.mu.Unlock()
	if stuck {
		b.leak()
		return p
	}
	return kept
}

func (b *Blocker) hold(p mediaPlaylist) {
	if len(p.segments) == 0 {
		return
	}
	b.mu.Lock()
	b.held, b.heldAt = p, b.now()
	b.mu.Unlock()
}

func (b *Blocker) leak() {
	b.mark()
	if b.Leak != nil {
		b.Leak()
	}
}

func (b *Blocker) renumber(p mediaPlaylist) mediaPlaylist {
	for _, s := range p.segments {
		if s.at.IsZero() {
			return p
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.ready {
		b.last, b.ready = p.sequence-1, true
	}
	seqs := make([]int, len(p.segments))
	newest := time.Time{}
	if n := len(b.seen); n > 0 {
		newest = b.seen[n-1].at
	}
	for i, s := range p.segments {
		seqs[i] = -1
		for j := len(b.seen) - 1; j >= 0; j-- {
			if d := b.seen[j].at.Sub(s.at); d < sameAt && d > -sameAt {
				seqs[i] = b.seen[j].seq
				break
			}
		}
		if seqs[i] < 0 && (newest.IsZero() || s.at.After(newest.Add(sameAt))) {
			b.last++
			seqs[i] = b.last
			b.seen = append(b.seen, stamp{at: s.at, seq: b.last})
			newest = s.at
		}
	}
	if over := len(b.seen) - remembered; over > 0 {
		b.seen = append([]stamp(nil), b.seen[over:]...)
	}
	end := len(seqs) - 1
	for end >= 0 && seqs[end] < 0 {
		end--
	}
	if end < 0 {
		p.segments = nil
		p.sequence = b.last + 1
		return p
	}
	start := end
	for start > 0 && seqs[start-1] == seqs[start]-1 {
		start--
	}
	p.segments = p.segments[start : end+1]
	p.sequence = seqs[start]
	return p
}
