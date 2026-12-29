package hls

import (
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
)

const (
	localHeader          = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%.0f\n"
	localEntry           = "#EXTINF:%.6f,\n%s\n"
	invalidLocalSegment  = "invalid local HLS segment: %q"
	unsafeNameCharacters = "\r\n:#?\\"
)

type Segment struct {
	Path          string
	Duration      float64
	Discontinuity bool
}

type Segments []Segment

func (segments Segments) Duration() float64 {
	var total float64
	for _, segment := range segments {
		total += segment.Duration
	}

	return total
}

// Only generated local filenames may reach FFmpeg. Remote URLs and arbitrary
// playlist directives must never be copied into the temporary playlist.
func (segments Segments) WritePlaylist(file io.Writer) error {
	if len(segments) == 0 {
		return errors.New(mediaPlaylistEmptyError)
	}

	directory := filepath.Dir(segments[0].Path)

	var longest float64

	for _, segment := range segments {
		name := filepath.Base(segment.Path)
		if filepath.Dir(segment.Path) != directory || strings.ContainsAny(name, unsafeNameCharacters) ||
			filepath.Ext(name) != mediaSegmentExtension || strings.TrimSpace(name) != name {
			return fmt.Errorf(invalidLocalSegment, segment.Path)
		}

		if segment.Duration <= 0 || math.IsNaN(segment.Duration) || math.IsInf(segment.Duration, 0) {
			return errors.New(invalidSegmentDurationMessage)
		}

		longest = max(longest, segment.Duration)
	}

	if _, err := fmt.Fprintf(file, localHeader, math.Ceil(longest)); err != nil {
		return err
	}

	for _, segment := range segments {
		if segment.Discontinuity {
			if _, err := fmt.Fprintln(file, discontinuityTag); err != nil {
				return err
			}
		}

		if _, err := fmt.Fprintf(file, localEntry, segment.Duration, filepath.Base(segment.Path)); err != nil {
			return err
		}
	}

	_, err := fmt.Fprintln(file, endListTag)

	return err
}
