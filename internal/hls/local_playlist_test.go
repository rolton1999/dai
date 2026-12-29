package hls_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"dai/internal/hls"
)

func TestLocalPlaylistKeepsTimingAndDropsRemoteURIs(test *testing.T) {
	const (
		remote = `#EXTM3U
#EXTINF:4.125,
segment-1.ts?token=private
#EXT-X-DISCONTINUITY
#EXTINF:1.5,
segment-2.ts
#EXTINF:2,
segment-1.ts
#EXT-X-ENDLIST
`
		expected = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:5
#EXTINF:4.125000,
segment_0.ts
#EXT-X-DISCONTINUITY
#EXTINF:1.500000,
segment_1.ts
#EXTINF:2.000000,
segment_2.ts
#EXT-X-ENDLIST
`
		unexpectedPlaylist = "unexpected local playlist: %q"
	)

	setFixtureClient(test, remote, http.StatusOK)

	variant := hls.VariantPlaylist{Link: fixtureOrigin + fixturePlaylistPath}

	artifact, err := hls.DownloadTSFiles(test.Context(), silentLogger{}, variant)
	if err != nil {
		test.Fatal(err)
	}

	defer func() {
		if err := artifact.Close(); err != nil {
			test.Error(err)
		}
	}()

	var playlist strings.Builder
	if err := artifact.Segments().WritePlaylist(&playlist); err != nil {
		test.Fatal(err)
	}

	if playlist.String() != expected {
		test.Fatalf(unexpectedPlaylist, playlist.String())
	}
}

func TestLocalPlaylistRejectsUnsafeReferences(test *testing.T) {
	const (
		valid                = "segment_0.ts"
		injected             = "a.ts\n#EXT-X-ENDLIST\nb.ts"
		remote               = "https://cdn.example.test/video.ts"
		outside              = "../other.ts"
		protocol             = "file:other.ts"
		duration             = 1
		unexpectedAcceptance = "accepted unsafe segment %q"
	)

	for _, path := range []string{injected, remote, outside, protocol} {
		segments := hls.Segments{
			{Path: valid, Duration: duration},
			{Path: path, Duration: duration},
		}
		if err := segments.WritePlaylist(io.Discard); err == nil {
			test.Errorf(unexpectedAcceptance, path)
		}
	}
}
