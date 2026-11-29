package hls

import (
	"bytes"
	"os"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	tscodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
)

func TestTwitchSegmentDecode(t *testing.T) {
	data, err := os.ReadFile("testdata/twitch-seg720.ts")
	if err != nil {
		t.Skip(err)
	}
	r := &mpegts.Reader{R: bytes.NewReader(data)}
	if err := r.Initialize(); err != nil {
		t.Fatal(err)
	}
	errs, frames := 0, 0
	r.OnDecodeError(func(err error) {
		errs++
		if errs < 4 {
			t.Log(err)
		}
	})
	for _, tr := range r.Tracks() {
		t.Logf("track %T pid %d", tr.Codec, tr.PID)
		if _, ok := tr.Codec.(*tscodecs.H264); ok {
			r.OnDataH264(tr, func(pts, dts int64, au [][]byte) error { frames++; return nil })
		}
	}
	for r.Read() == nil {
	}
	t.Logf("frames %d decode errors %d", frames, errs)
	s := &Stream{frames: make(chan Frame, 1000), done: make(chan struct{}), sized: make(chan struct{})}
	for _, tr := range r.Tracks() {
		if _, ok := tr.Codec.(*tscodecs.H264); ok {
			s.pictures(data, tr.PID)
		}
	}
	if n := len(s.frames); n != 120 {
		t.Fatalf("reassembled %d pictures, want 120", n)
	}
}
