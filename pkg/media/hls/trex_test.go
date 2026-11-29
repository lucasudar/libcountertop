package hls

import (
	"encoding/binary"
	"testing"
)

func TestTrexGivesEachTrackItsDefaultSampleDuration(t *testing.T) {
	box := func(id, dur uint32) []byte {
		b := make([]byte, 32)
		binary.BigEndian.PutUint32(b, 32)
		copy(b[4:], "trex")
		binary.BigEndian.PutUint32(b[12:], id)
		binary.BigEndian.PutUint32(b[16:], 1)
		binary.BigEndian.PutUint32(b[20:], dur)
		return b
	}
	init := append(append([]byte("....mvex"), box(1, 3000)...), box(2, 1024)...)
	got := trexDurations(init)
	if got[1] != 3000 || got[2] != 1024 {
		t.Fatalf("%v", got)
	}
}
