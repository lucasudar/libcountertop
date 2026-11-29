package twitch

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gohlslib/v2/pkg/playlist"
)

var base = time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)

// build makes a Twitch-like live playlist; kinds holds one letter per segment: l live, a ad.
func build(seq int, start int, kinds, host string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:5\n"+
		"#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-TWITCH-ELAPSED-SECS:100.0\n", seq)
	for i, k := range kinds {
		at := base.Add(time.Duration(start+i) * 2 * time.Second)
		title := "live"
		if k == 'a' {
			title = "Amazon|123.0"
			fmt.Fprintf(&b, `#EXT-X-DATERANGE:ID="stitched-ad-1",CLASS="twitch-stitched-ad",`+
				`START-DATE="%s",DURATION=30.0`+"\n", at.Format(time.RFC3339Nano))
		}
		fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:2.000,%s\nhttps://%s/s%d.ts\n",
			at.Format(time.RFC3339Nano), title, host, start+i)
	}
	b.WriteString("#EXT-X-TWITCH-PREFETCH:https://" + host + "/next.ts\n")
	return b.String()
}

func read(t *testing.T, out []byte) *playlist.Media {
	t.Helper()
	pl, err := playlist.Unmarshal(out)
	if err != nil {
		t.Fatalf("unreadable: %v\n%s", err, out)
	}
	m, ok := pl.(*playlist.Media)
	if !ok {
		t.Fatalf("not a media playlist:\n%s", out)
	}
	return m
}

func uris(m *playlist.Media) string {
	var s []string
	for _, seg := range m.Segments {
		s = append(s, seg.URI[strings.LastIndex(seg.URI, "/")+1:])
	}
	return strings.Join(s, " ")
}

func TestCleanPlaylistPassesWithTwitchTagsRemoved(t *testing.T) {
	b := &Blocker{Block: true}
	m := read(t, b.Rewrite(context.Background(), "", []byte(build(50, 0, "llll", "main"))))
	if m.MediaSequence != 50 || uris(m) != "s0.ts s1.ts s2.ts s3.ts" {
		t.Fatalf("seq %d, %s", m.MediaSequence, uris(m))
	}
}

func TestAnEndingAdIsDroppedAndTheSequenceKept(t *testing.T) {
	b := &Blocker{Block: true}
	ctx := context.Background()
	read(t, b.Rewrite(ctx, "", []byte(build(10, 0, "llll", "main"))))
	m := read(t, b.Rewrite(ctx, "", []byte(build(12, 2, "aall", "main"))))
	if uris(m) != "s4.ts s5.ts" || m.MediaSequence != 14 {
		t.Fatalf("seq %d, %s", m.MediaSequence, uris(m))
	}
}

func TestAStartingAdSwitchesToTheStandInAndBack(t *testing.T) {
	asked := 0
	b := &Blocker{Block: true, Backup: func(context.Context) (string, error) {
		asked++
		return build(9000, 2, "lllll", "backup"), nil
	}}
	ctx := context.Background()
	first := read(t, b.Rewrite(ctx, "", []byte(build(10, 0, "llll", "main"))))
	if first.MediaSequence != 10 {
		t.Fatalf("first seq %d", first.MediaSequence)
	}
	// An ad starts after s3 on the main playlist: the stand-in covers s2..s6.
	m := read(t, b.Rewrite(ctx, "", []byte(build(12, 2, "llaaa", "main"))))
	if asked != 1 || !strings.Contains(m.Segments[len(m.Segments)-1].URI, "backup") {
		t.Fatalf("stand-in not used: %s", uris(m))
	}
	if m.MediaSequence != 12 || len(m.Segments) != 5 {
		t.Fatalf("stand-in seq %d, %d segments, want 12 and 5", m.MediaSequence, len(m.Segments))
	}
	// The ad is over: the main playlist carries on with the same numbers.
	back := read(t, b.Rewrite(ctx, "", []byte(build(15, 5, "llll", "main"))))
	if back.MediaSequence != 15 || uris(back) != "s5.ts s6.ts s7.ts s8.ts" {
		t.Fatalf("back seq %d, %s", back.MediaSequence, uris(back))
	}
}

func TestNoStandInDropsTheAdsAndReportsAFullLeak(t *testing.T) {
	leaks := 0
	b := &Blocker{Block: true, Leak: func() { leaks++ }}
	ctx := context.Background()
	m := read(t, b.Rewrite(ctx, "", []byte(build(10, 0, "llaa", "main"))))
	if uris(m) != "s0.ts s1.ts" || leaks != 0 {
		t.Fatalf("%s, leaks %d", uris(m), leaks)
	}
	all := read(t, b.Rewrite(ctx, "", []byte(build(12, 2, "aaaa", "main"))))
	if leaks != 1 || len(all.Segments) != 4 {
		t.Fatalf("a playlist of nothing but ads must play as is: %d segments, leaks %d",
			len(all.Segments), leaks)
	}
}

func TestBlockingOffKeepsAds(t *testing.T) {
	b := &Blocker{}
	m := read(t, b.Rewrite(context.Background(), "", []byte(build(10, 0, "llaa", "main"))))
	if len(m.Segments) != 4 {
		t.Fatalf("%d segments", len(m.Segments))
	}
}

func TestPastBroadcastPlaylistIsOnlyCleaned(t *testing.T) {
	vod := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXT-X-PLAYLIST-TYPE:EVENT\n" +
		"#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-TWITCH-ELAPSED-SECS:0.000\n#EXTINF:10.000,\n0.ts\n" +
		"#EXTINF:10.000,\n1-muted.ts\n#EXT-X-ENDLIST\n"
	b := &Blocker{Block: true}
	m := read(t, b.Rewrite(context.Background(), "", []byte(vod)))
	if !m.Endlist || uris(m) != "0.ts 1-muted.ts" {
		t.Fatalf("%s endlist %v", uris(m), m.Endlist)
	}
}

func TestVariantsReadTwitchMaster(t *testing.T) {
	master := "#EXTM3U\n#EXT-X-TWITCH-INFO:NODE=\"x\"\n" +
		`#EXT-X-MEDIA:TYPE=VIDEO,GROUP-ID="chunked",NAME="1080p60 (source)",AUTOSELECT=YES` + "\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=8000000,RESOLUTION=1920x1080,VIDEO="chunked"` + "\n" +
		"https://a/1080.m3u8\n" +
		`#EXT-X-MEDIA:TYPE=VIDEO,GROUP-ID="720p60",NAME="720p60"` + "\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1280x720,VIDEO="720p60"` + "\n" +
		"https://a/720.m3u8\n" +
		`#EXT-X-MEDIA:TYPE=VIDEO,GROUP-ID="audio_only",NAME="audio_only"` + "\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=160000,VIDEO="audio_only"` + "\n" +
		"https://a/audio.m3u8\n"
	vs := variants(master)
	if len(vs) != 3 || vs[0].Name != "1080p60 (source)" || vs[0].Height != 1080 ||
		vs[1].Height != 720 {
		t.Fatalf("%+v", vs)
	}
	if v := Pick(vs[:2], "", 720); v.Name != "720p60" {
		t.Fatalf("a 720p decoder got %s", v.Name)
	}
	if v := Pick(vs[:2], "1080p60 (source)", 720); v.Name != "1080p60 (source)" {
		t.Fatalf("a quality picked by hand is kept, got %s", v.Name)
	}
}

func TestChatLine(t *testing.T) {
	m, ok := privmsg(`@badge-info=;color=#0000FF;display-name=Some\sOne;emotes= ` +
		`:someone!someone@someone.tmi.twitch.tv PRIVMSG #chan :hello there`)
	if !ok || m.Name != "Some One" || m.Text != "hello there" || m.Color != fallbackHue {
		t.Fatalf("%+v %v", m, ok)
	}
	me, _ := privmsg("@color=#FF7F50;display-name=x :x!x@x PRIVMSG #c :\x01ACTION waves\x01")
	if !me.Action || me.Text != "waves" || me.Color != "#FF7F50" {
		t.Fatalf("%+v", me)
	}
}
