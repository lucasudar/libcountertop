package mix

import (
	"sync"
	"time"

	"github.com/ygelfand/libcountertop/pkg/settings/schema"
)

type Bus struct {
	mu    sync.Mutex
	lanes map[schema.Stream]*lane
	src   Source

	srcBuf []int16
	parts  []Part
}

type Part struct {
	Stream  schema.Stream
	Samples []int16
	Level   float32
}

type lane struct {
	Queue
	gain     float32
	muted    bool
	heard    time.Time
	times    int
	tempo    float64
	channels int
	fast     []int16
	st       stretch
}

// unstretch hands what the stretcher holds back to the front of the queue, so nothing is
// lost or played twice when the tempo goes back to normal.
func (l *lane) unstretch() {
	if held := l.st.held(); held != nil {
		l.front(held)
	}
	l.st.reset()
}

// Take and Clear include what the stretcher holds.
func (l *lane) Take() []int16 {
	l.unstretch()
	return l.Queue.Take()
}

func (l *lane) Clear() {
	l.st.reset()
	l.Queue.Clear()
}

func (l *lane) Len() int { return l.Queue.Len() + len(l.st.in) + len(l.st.out) }

func (l *lane) level() float32 {
	if l.muted {
		return 0
	}
	return l.gain
}

func (l *lane) next(n int) []int16 {
	if l.channels < 1 {
		return l.Next(n)
	}
	if l.times <= 1 {
		if l.tempo > 1 {
			return l.stretched(n)
		}
		return l.Next(n)
	}
	l.unstretch()
	raw := l.Next(n * l.times)
	frames := len(raw) / (l.channels * l.times)
	size := frames * l.channels
	if cap(l.fast) < size {
		l.fast = make([]int16, size)
	}
	out := l.fast[:size]
	for f := range frames {
		for c := range l.channels {
			var sum int32
			for k := range l.times {
				sum += int32(raw[(f*l.times+k)*l.channels+c])
			}
			out[f*l.channels+c] = int16(sum / int32(l.times))
		}
	}
	return out
}

func (l *lane) stretched(n int) []int16 {
	s, ch := &l.st, l.channels
	s.setup(ch)
	want := need(l.tempo)
	for len(s.out) < n {
		if missing := want - len(s.in)/ch; missing > 0 {
			s.in = append(s.in, l.Next(missing*ch)...)
			if len(s.in)/ch < want {
				break
			}
		}
		s.step(l.tempo)
	}
	k := min(n, len(s.out))
	if cap(l.fast) < k {
		l.fast = make([]int16, k)
	}
	out := l.fast[:k]
	copy(out, s.out)
	s.out = s.out[:copy(s.out, s.out[k:])]
	return out
}

func (b *Bus) lane(s schema.Stream) *lane {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held(s)
}

func (b *Bus) held(s schema.Stream) *lane {
	if b.lanes == nil {
		b.lanes = map[schema.Stream]*lane{}
	}
	l, ok := b.lanes[s]
	if !ok {
		l = &lane{gain: 1}
		b.lanes[s] = l
	}
	return l
}

func (b *Bus) Push(s schema.Stream, samples []int16) { b.lane(s).Push(samples) }

func (b *Bus) Overlay(s schema.Stream, samples []int16) { b.lane(s).Overlay(samples) }

func (b *Bus) Take(s schema.Stream) []int16 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held(s).Take()
}

func (b *Bus) Adjust(s schema.Stream, rewrite func([]int16)) { b.lane(s).Adjust(rewrite) }

func (b *Bus) Clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, l := range b.lanes {
		l.Clear()
	}
}

func (b *Bus) ClearStream(s schema.Stream) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held(s).Clear()
}

func (b *Bus) StreamLen(s schema.Stream) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held(s).Len()
}

func (b *Bus) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	var most int
	for _, l := range b.lanes {
		most = max(most, l.Len())
	}
	return most
}

func (b *Bus) SetGain(s schema.Stream, gain float32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held(s).gain = max(gain, 0)
}

func (b *Bus) SetSpeed(s schema.Stream, times, channels int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.held(s)
	l.times, l.channels = max(times, 1), channels
}

// SetTempo plays a stream faster without raising its pitch; 1 is normal speed. A held
// SetSpeed wins over it while it lasts.
func (b *Bus) SetTempo(s schema.Stream, tempo float64, channels int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.held(s)
	if tempo <= 1 {
		l.unstretch()
		tempo = 1
	}
	l.tempo, l.channels = tempo, channels
}

func (b *Bus) Gain(s schema.Stream) float32 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held(s).level()
}

func (b *Bus) Mute(s schema.Stream, on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held(s).muted = on
}

func (b *Bus) Muted(s schema.Stream) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held(s).muted
}

func (b *Bus) Heard(s schema.Stream, within time.Duration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, ok := b.lanes[s]
	return ok && !l.heard.IsZero() && time.Since(l.heard) <= within
}

func (b *Bus) Attach(src Source) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.src = src
}

func (b *Bus) Next(at uint64, out []int32) (queued int, rendered bool) {
	queued, rendered = b.gather(at, len(out))
	b.sum(out)
	return queued, rendered
}

// Parts and their samples are reused by the next call.
func (b *Bus) Parts(at uint64, n int) (parts []Part, queued int, rendered bool) {
	queued, rendered = b.gather(at, n)
	return b.parts, queued, rendered
}

func (b *Bus) gather(at uint64, n int) (queued int, rendered bool) {
	b.parts = b.parts[:0]
	now := time.Now()
	b.mu.Lock()
	silent := b.held(schema.StreamMain).muted
	level := func(l *lane) float32 {
		if silent {
			return 0
		}
		return l.level()
	}
	for s, l := range b.lanes {
		chunk := l.next(n)
		queued = max(queued, len(chunk))
		if len(chunk) > 0 {
			b.parts = append(b.parts, Part{Stream: s, Samples: chunk, Level: level(l)})
			l.heard = now
		}
	}
	src, media := b.src, level(b.held(schema.StreamMedia))
	if src != nil {
		b.held(schema.StreamMedia).heard = now
	}
	b.mu.Unlock()

	if src == nil {
		return queued, false
	}
	if cap(b.srcBuf) < n {
		b.srcBuf = make([]int16, n)
	}
	buf := b.srcBuf[:n]
	clear(buf)
	src.Render(at, buf)
	b.parts = append(b.parts, Part{Stream: schema.StreamMedia, Samples: buf, Level: media})
	return queued, true
}

func (b *Bus) sum(out []int32) {
	clear(out)
	for _, p := range b.parts {
		add(out, p.Samples, p.Level)
	}
}

func add(into []int32, samples []int16, gain float32) {
	switch gain {
	case 0:
	case 1:
		for i, v := range samples {
			into[i] += int32(v)
		}
	default:
		for i, v := range samples {
			into[i] += int32(float32(v) * gain)
		}
	}
}
