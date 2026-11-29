package mix

import "math"

// Time stretching by WSOLA: segments of the input are cut where they line up best with
// what was just played and cross-faded together, so speech plays faster without the
// pitch going up.
const (
	stretchRate    = 48000
	stretchSeq     = stretchRate * 40 / 1000 // frames per segment
	stretchOverlap = stretchRate * 8 / 1000  // frames cross-faded between segments
	stretchSeek    = stretchRate * 15 / 1000 // frames searched for the best cut
	stretchCoarse  = 4                       // the first search pass steps this far
)

type stretch struct {
	ch     int
	in     []int16 // input not yet consumed, interleaved
	mid    []int16 // the tail of the last segment, faded into the next
	out    []int16 // stretched output not yet taken
	fract  float64
	primed bool
	ref    []float64
	cand   []float64
}

func (s *stretch) setup(ch int) {
	if s.ch == ch {
		return
	}
	*s = stretch{ch: ch, mid: make([]int16, stretchOverlap*ch)}
}

func (s *stretch) reset() {
	s.in, s.out, s.fract, s.primed = s.in[:0], s.out[:0], 0, false
}

// held is the audio the stretcher holds, played or not, in order.
func (s *stretch) held() []int16 {
	if len(s.out)+len(s.in) == 0 {
		return nil
	}
	return append(append([]int16(nil), s.out...), s.in...)
}

// need is how many input frames one step reads at this tempo.
func need(tempo float64) int {
	skip := int(math.Ceil(tempo * float64(stretchSeq-stretchOverlap)))
	return max(skip+stretchOverlap, stretchSeq) + stretchSeek
}

// step turns one segment of input into stretchSeq-stretchOverlap frames of output.
func (s *stretch) step(tempo float64) {
	ch, ov := s.ch, stretchOverlap
	at := 0
	if s.primed {
		at = s.best()
		for i := range ov {
			w := float32(i) / float32(ov)
			for c := range ch {
				a, b := float32(s.mid[i*ch+c]), float32(s.in[(at+i)*ch+c])
				s.out = append(s.out, int16(a+(b-a)*w))
			}
		}
	} else {
		s.out = append(s.out, s.in[:ov*ch]...)
	}
	s.out = append(s.out, s.in[(at+ov)*ch:(at+stretchSeq-ov)*ch]...)
	copy(s.mid, s.in[(at+stretchSeq-ov)*ch:(at+stretchSeq)*ch])
	s.primed = true
	s.fract += tempo * float64(stretchSeq-ov)
	skip := int(s.fract)
	s.fract -= float64(skip)
	s.in = append(s.in[:0], s.in[skip*ch:]...)
}

// best finds where in the next input the faded tail continues most smoothly.
func (s *stretch) best() int {
	ch, ov := s.ch, stretchOverlap
	span := stretchSeek + ov
	if cap(s.ref) < ov {
		s.ref, s.cand = make([]float64, ov), make([]float64, span)
	}
	ref, cand := s.ref[:ov], s.cand[:span]
	for i := range ov {
		var v float64
		for c := range ch {
			v += float64(s.mid[i*ch+c])
		}
		ref[i] = v
	}
	for i := range span {
		var v float64
		for c := range ch {
			v += float64(s.in[i*ch+c])
		}
		cand[i] = v
	}
	score := func(at int) float64 {
		var xy, yy float64
		for i := 0; i < ov; i += 2 {
			y := cand[at+i]
			xy += ref[i] * y
			yy += y * y
		}
		return xy / math.Sqrt(yy+1)
	}
	best, top := 0, math.Inf(-1)
	for at := 0; at < stretchSeek; at += stretchCoarse {
		if v := score(at); v > top {
			best, top = at, v
		}
	}
	for at := max(best-stretchCoarse+1, 0); at < min(best+stretchCoarse, stretchSeek); at++ {
		if v := score(at); v > top {
			best, top = at, v
		}
	}
	return best
}
