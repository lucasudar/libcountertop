package mix

import (
	"math"
	"testing"

	"github.com/ygelfand/libcountertop/pkg/settings/schema"
)

func sine(hz float64, frames int) []int16 {
	out := make([]int16, frames*2)
	for i := range frames {
		v := int16(8000 * math.Sin(2*math.Pi*hz*float64(i)/stretchRate))
		out[2*i], out[2*i+1] = v, v
	}
	return out
}

// crossings counts the left channel's upward zero crossings per second.
func crossings(s []int16) float64 {
	n := 0
	for i := 2; i < len(s); i += 2 {
		if s[i-2] < 0 && s[i] >= 0 {
			n++
		}
	}
	return float64(n) / (float64(len(s)/2) / stretchRate)
}

func TestTempoPlaysFasterAtTheSamePitch(t *testing.T) {
	for _, tempo := range []float64{1.25, 1.5, 2, 2.5} {
		var b Bus
		in := sine(440, stretchRate*4)
		b.Push(schema.StreamMedia, in)
		b.SetTempo(schema.StreamMedia, tempo, 2)
		var out []int16
		for range 1000 {
			parts, _, _ := b.Parts(0, 960*2)
			if len(parts) == 0 {
				break
			}
			out = append(out, parts[0].Samples...)
		}
		got := float64(len(out)) / float64(len(in))
		if math.Abs(got-1/tempo) > 0.05 {
			t.Errorf("%.2f×: played %.3f of the length, want %.3f", tempo, got, 1/tempo)
		}
		if hz := crossings(out); math.Abs(hz-440) > 10 {
			t.Errorf("%.2f×: pitch %.0f Hz, want 440", tempo, hz)
		}
	}
}

func TestNormalTempoGivesBackWhatTheStretcherHeld(t *testing.T) {
	var b Bus
	in := sine(440, stretchRate)
	b.Push(schema.StreamMedia, in)
	b.SetTempo(schema.StreamMedia, 2, 2)
	b.Parts(0, 960*2)
	held := b.StreamLen(schema.StreamMedia)
	b.SetTempo(schema.StreamMedia, 1, 2)
	if b.StreamLen(schema.StreamMedia) != held {
		t.Fatalf("queued %d after going back to normal, want %d", b.StreamLen(schema.StreamMedia), held)
	}
	b.ClearStream(schema.StreamMedia)
	if b.StreamLen(schema.StreamMedia) != 0 {
		t.Fatal("clearing left audio in the stretcher")
	}
}
