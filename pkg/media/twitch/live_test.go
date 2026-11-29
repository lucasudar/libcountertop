//go:build twitchlive

package twitch

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/bluenviron/gohlslib/v2/pkg/playlist"
)

// Run by hand against Twitch: go test -tags twitchlive -run Live ./pkg/media/twitch/
func TestLiveTwitch(t *testing.T) {
	c := &Client{HTTP: &http.Client{Timeout: 20 * time.Second}, Device: "x"}
	ctx := context.Background()
	items, next, err := c.TopStreams(ctx, "", "", 5)
	if err != nil || len(items) == 0 {
		t.Fatalf("top: %v %v", items, err)
	}
	t.Logf("top %s (%s) viewers %d next=%v", items[0].Title, items[0].Show, items[0].Viewers, next != "")
	games, err := c.Games(ctx, 3)
	t.Logf("games %v err %v", games, err)
	found, err := c.Search(ctx, "shroud")
	t.Logf("search %d err %v first %+v", len(found), err, found[0].Title)
	it := items[0]
	for _, pl := range []string{mainPlayer, backupPlayer, lastPlayer} {
		vs, err := c.Variants(ctx, it, pl)
		if err != nil {
			t.Fatalf("%s: %v", pl, err)
		}
		v := Pick(vs, "", 1080)
		text, _, err := c.fetchText(ctx, v.URL)
		if err != nil {
			t.Fatal(err)
		}
		p := parse(text)
		ads, live, _ := p.ads()
		b := &Blocker{Block: true}
		out := b.Rewrite(ctx, v.URL, []byte(text))
		got, err := playlist.Unmarshal(out)
		m, ok := got.(*playlist.Media)
		if err != nil || !ok {
			t.Fatalf("%s rewrite unreadable: %v\n%s", pl, err, out)
		}
		t.Logf("%s: %d variants, picked %s (%dp), ads %d live %d -> %d segments seq %d",
			pl, len(vs), v.Name, v.Height, ads, live, len(m.Segments), m.MediaSequence)
	}
	ch, vods, err := c.Channel(ctx, it.Login)
	t.Logf("channel %s items %d err %v", ch.Title, len(vods), err)
	for _, v := range vods {
		if v.Type == "vod" {
			vs, err := c.Variants(ctx, v, mainPlayer)
			t.Logf("vod %s %s: %d variants err %v", v.Key, v.Title, len(vs), err)
			break
		}
	}
}
