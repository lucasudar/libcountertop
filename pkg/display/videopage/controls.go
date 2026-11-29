package videopage

import (
	"time"

	"github.com/ygelfand/libcountertop/pkg/display/theme"
	"github.com/ygelfand/libcountertop/pkg/media/nowplaying"
)

type Controls interface {
	nowplaying.Source
	Seek(to time.Duration)
	CanSeek() bool
}

type Speeder interface {
	Speed(times int)
}

// Tempo is a video whose speed can change without raising the pitch.
type Tempo interface {
	Tempo() float64
	CanTempo() bool
	SetTempo(rate float64)
}

// Tempos are the speeds the speed button steps through.
var Tempos = []float64{1, 1.25, 1.5, 1.75, 2, 2.25, 2.5}

// NextTempo is the speed after rate, back to normal after the fastest.
func NextTempo(rate float64) float64 {
	for _, t := range Tempos {
		if t > rate+0.01 {
			return t
		}
	}
	return Tempos[0]
}

type Mark struct {
	From, To time.Duration
	Color    theme.Color
}

type Marked interface {
	Marks() []Mark
}

const linger = 4 * time.Second
