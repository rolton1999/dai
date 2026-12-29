//go:build integration

package ffmpeg_test

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"dai/internal/ffmpeg"
	"dai/internal/hls"
)

const (
	timingPlaylist        = "timing.m3u8"
	temporaryDirectoryKey = "TMPDIR"
	playlistRoute         = "/" + timingPlaylist
	unexpectedSegments    = "generated %d segments"
	timingGeneration      = "-v error -f lavfi -i testsrc2=s=160x90:r=25 -f lavfi -i anullsrc=r=48000:cl=stereo -t 12 -c:v mpeg2video -g 50 -bf 2 -sc_threshold 1000000000 -c:a aac -f hls -hls_time 4 -hls_list_size 0"
	minimumSegments       = 2
	fixtureSeconds        = 12
	videoRate             = 25
	audioRate             = 48000
	audioSamples          = 1024
	timingTolerance       = 0.0001
	videoSelector         = "v:0"
	audioSelector         = "a:0"
	packetProbe           = "-v error -show_entries packet=pts_time -of csv=p=0 -select_streams"
	tooFewPackets         = "%s: only %d packets"
	unexpectedInterval    = "%s at %.6fs: packet interval %.6fs, expected %.6fs"
	timestampBits         = 64
)

func TestContinuousPlaybackAcrossSegments(test *testing.T) {
	operationContext, cancel := context.WithTimeout(test.Context(), fixtureTimeout)
	defer cancel()

	directory := test.TempDir()
	playlist := filepath.Join(directory, timingPlaylist)
	arguments := append(strings.Fields(timingGeneration), playlist)

	generate := exec.CommandContext(operationContext, fixtureFFmpeg, arguments...)
	if diagnostics, err := generate.CombinedOutput(); err != nil {
		test.Fatalf(fixtureGenerateError, err, diagnostics)
	}

	test.Setenv(temporaryDirectoryKey, test.TempDir())

	root := http.Dir(directory)
	handler := http.FileServer(root)

	server := httptest.NewServer(handler)
	defer server.Close()

	logger := &fixtureLogger{}
	variant := hls.VariantPlaylist{Link: server.URL + playlistRoute}

	artifact, err := hls.DownloadTSFiles(operationContext, logger, variant)
	if err != nil {
		test.Fatal(err)
	}

	defer func() {
		if err := artifact.Close(); err != nil {
			test.Error(err)
		}
	}()

	input := artifact.Segments()
	if len(input) < minimumSegments {
		test.Fatalf(unexpectedSegments, len(input))
	}

	output := filepath.Join(directory, fixturePlainOutput)

	converter := ffmpeg.New(nil)
	if err := converter.Convert(operationContext, logger, input, output); err != nil {
		test.Fatal(err)
	}

	checkPacketTiming(operationContext, test, output, videoSelector, 1.0/videoRate)
	checkPacketTiming(operationContext, test, output, audioSelector, float64(audioSamples)/audioRate)
}

func checkPacketTiming(
	operationContext context.Context,
	test *testing.T,
	output string,
	stream string,
	interval float64,
) {
	test.Helper()

	arguments := append(strings.Fields(packetProbe), stream, output)
	command := exec.CommandContext(operationContext, fixtureFFprobe, arguments...)

	body, err := command.CombinedOutput()
	if err != nil {
		test.Fatalf(fixtureProbeError, err, body)
	}

	var timestamps []float64

	for _, field := range strings.Fields(string(body)) {
		timestamp, err := strconv.ParseFloat(field, timestampBits)
		if err != nil {
			test.Fatal(err)
		}

		timestamps = append(timestamps, timestamp)
	}

	// B-frames arrive in decoding order, while playback follows presentation time.
	slices.Sort(timestamps)

	if len(timestamps) < int(fixtureSeconds/interval) {
		test.Fatalf(tooFewPackets, stream, len(timestamps))
	}

	for index, timestamp := range timestamps[1:] {
		elapsed := timestamp - timestamps[index]
		if math.Abs(elapsed-interval) > timingTolerance {
			test.Errorf(unexpectedInterval, stream, timestamp, elapsed, interval)
		}
	}
}
