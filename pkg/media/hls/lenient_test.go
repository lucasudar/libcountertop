package hls

import (
	"strings"
	"testing"

	"github.com/bluenviron/gohlslib/v2/pkg/playlist"
)

func TestAStartTagWithoutOffsetIsDropped(t *testing.T) {
	body := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1\n" +
		"#EXT-X-START:PRECISE=YES\n#EXTINF:2.000,live\nhttps://a/1.ts\n")
	if _, err := playlist.Unmarshal(body); err == nil {
		t.Skip("the parser accepts it now")
	}
	if _, err := playlist.Unmarshal(lenient(body)); err != nil {
		t.Fatalf("still refused: %v", err)
	}
	zero := []byte(strings.Replace(string(body), "PRECISE=YES", "TIME-OFFSET=0", 1))
	if _, err := playlist.Unmarshal(lenient(zero)); err != nil {
		t.Fatalf("a zero offset is still refused: %v", err)
	}
	kept := []byte("#EXTM3U\n#EXT-X-START:TIME-OFFSET=-3\n")
	if string(lenient(kept)) != string(kept) {
		t.Fatalf("a proper start tag must stay")
	}
}
