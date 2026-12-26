package twitch

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ygelfand/libcountertop/pkg/media/playback"
)

type offline struct{}

func (offline) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusNotFound,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    r,
	}, nil
}

type failing struct{ playback.Output }

func (failing) Failed(error) {}

func TestAChannelThatDoesNotOpenLeavesNoStandIns(t *testing.T) {
	for _, next := range []string{"other", "same"} {
		p := NewPlayer(
			PlayerOptions{Output: failing{}},
			&Client{HTTP: &http.Client{Transport: offline{}}},
			func() Choices { return Choices{AdBlock: true} },
		)
		p.standIn(Item{Type: "live", Login: "same"}, "1080p60")
		old := p.stand
		if err := p.Play(Item{Type: "live", Login: next}, 0); err == nil {
			t.Fatalf("%s: an offline channel played", next)
		}
		old.mu.Lock()
		running := old.stop != nil
		old.mu.Unlock()
		if running || p.stand != nil {
			t.Errorf("%s: stand-ins are still read with nothing playing", next)
		}
	}
}

func TestResumingAfterALongPauseIsNotAFrozenPicture(t *testing.T) {
	at := time.Now()
	n := &playing{shownAt: at}
	for range 30 {
		at = at.Add(watchEvery)
		if n.frozen(true, at) {
			t.Fatal("a paused picture counts as frozen")
		}
	}
	if n.frozen(false, at.Add(watchEvery)) {
		t.Error("the first look after resuming counts as frozen")
	}
	if !n.frozen(false, at.Add(frozenFor+watchEvery)) {
		t.Error("a picture that never moves again goes unnoticed")
	}
}

func TestAStreamWithoutAPictureIsNeverFrozen(t *testing.T) {
	n, at := &playing{}, time.Now()
	n.frozen(true, at)
	if n.frozen(false, at.Add(time.Hour)) {
		t.Error("a stream without a picture counts as frozen")
	}
}
