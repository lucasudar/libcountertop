package twitch

import (
	"testing"
	"time"
)

func autoPlayer() *Player {
	p := NewPlayer(PlayerOptions{Tallest: 1088}, &Client{}, func() Choices { return Choices{} })
	p.quality = []Variant{{Name: "1080p60", Height: 1080}, {Name: "720p60", Height: 720},
		{Name: "480p30", Height: 480}}
	return p
}

func TestAutoStepsUpOnlyAfterPlayingSmoothly(t *testing.T) {
	p := autoPlayer()
	now := &playing{item: Item{Login: "x"}, height: 720, auto: true}
	p.maybeUp(now, 0)
	if now.stepping || now.smoothSince.IsZero() {
		t.Fatal("stepped up at once")
	}
	now.smoothSince = time.Now().Add(-upFirst - time.Second)
	p.maybeUp(now, 0.05)
	if now.stepping || !now.smoothSince.IsZero() {
		t.Fatal("a stream dropping 5% of its pictures counted as smooth")
	}
	now.smoothSince = time.Now().Add(-upFirst - time.Second)
	p.mu.Lock()
	p.maybeUp(now, 0)
	p.mu.Unlock()
	if !now.stepping || p.caps["x"] != 1080 || !p.probing["x"] {
		t.Fatalf("no step up to 1080: stepping %v cap %d", now.stepping, p.caps["x"])
	}
}

func TestAutoNeverStepsAboveTheDecoder(t *testing.T) {
	p := autoPlayer()
	p.o.Tallest = 720
	now := &playing{item: Item{Login: "x"}, height: 720, auto: true,
		smoothSince: time.Now().Add(-time.Hour)}
	p.maybeUp(now, 0)
	if now.stepping {
		t.Fatal("stepped above what the decoder takes")
	}
}
