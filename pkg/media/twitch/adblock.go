package twitch

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	backupLife = 4 * time.Minute
	sameAt     = 600 * time.Millisecond
	remembered = 400
)

// segment is one media segment of a playlist, with the tags that belong to it.
type segment struct {
	extinf string
	title  string
	uri    string
	at     time.Time
	dur    float64
	gap    bool
}

type mediaPlaylist struct {
	init     string
	target   int
	sequence int
	ended    bool
	event    bool
	segments []segment
}

// parse reads a media playlist, keeping only what a plain HLS player needs.
func parse(text string) mediaPlaylist {
	var p mediaPlaylist
	var cur segment
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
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

// ad tells a stitched ad segment: Twitch titles live segments "live" and ads after the
// advertiser. Past broadcasts have no titles at all.
func (s segment) ad() bool { return s.title != "" && s.title != "live" }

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

// needsBackup: an ad has started after the stream, or nothing but ads is left. Ads only at
// the start mean one is ending, and dropping them is enough.
func (p mediaPlaylist) needsBackup() bool {
	ads, live, late := p.ads()
	return ads > 0 && (late || live == 0)
}

func (p mediaPlaylist) clean() bool {
	ads, live, _ := p.ads()
	return ads == 0 && live > 0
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

// Blocker rewrites one live stream's media playlists: stitched ads go, an ad-free playlist
// of another player type stands in while an ad runs, and segments keep one sequence by
// their wall clock time, whichever playlist they came from.
type Blocker struct {
	// Backup fetches the ad-free stand-in playlist; nil turns blocking off and only cleans.
	Backup func(ctx context.Context) (string, error)
	// Block turns ad removal on.
	Block bool
	// Leak hears about an ad that played anyway.
	Leak func()

	mu    sync.Mutex
	seen  []stamp
	last  int
	ready bool
}

type stamp struct {
	at  time.Time
	seq int
}

// Rewrite is an hls.Options.Rewrite.
func (b *Blocker) Rewrite(ctx context.Context, _ string, body []byte) []byte {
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
	if p.needsBackup() && b.Backup != nil {
		text, err := b.Backup(ctx)
		if err == nil {
			if q := parse(text); q.clean() {
				return q
			}
		}
		slog.Debug("twitch ad stand-in unavailable", "err", err)
	}
	var keep []segment
	for _, s := range p.segments {
		if !s.ad() {
			keep = append(keep, s)
		}
	}
	if len(keep) == 0 {
		if b.Leak != nil {
			b.Leak()
		}
		return p
	}
	p.segments = keep
	return p
}

// renumber gives every segment the sequence number it got the first time its wall clock time
// was seen, so switching playlists never moves the player backwards or skips.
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
	// Keep the run of consecutive numbers that ends with the newest segment.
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
