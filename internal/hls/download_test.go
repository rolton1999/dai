package hls_test

import (
	"context"
	"dai/internal/http/client"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"dai/internal/hls"
)

const (
	fixtureOrigin                = "https://cdn.example.test"
	fixturePlaylistPath          = "/media/video.m3u8"
	fixtureFirstSegmentPath      = "/media/segment-1.ts"
	fixtureSecondSegmentPath     = "/media/segment-2.ts"
	fixtureFirstSegmentBody      = "first segment"
	fixtureSecondSegmentBody     = "second segment"
	fixtureTemporaryDirectoryKey = "TMPDIR"
	fixtureMediaPlaylist         = "#EXTM3U\n#EXT-X-TARGETDURATION:7\n#EXT-X-ALLOW-CACHE:YES\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-VERSION:3\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:3.937,\nsegment-1.ts\n#EXTINF:3.937,\nsegment-2.ts\n#EXT-X-ENDLIST\n"
	fixtureMinimalPlaylist       = "#EXTM3U\n#EXTINF:3.937,\nsegment-1.ts\n#EXTINF:3.937,\nsegment-2.ts\n#EXT-X-ENDLIST\n"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (transport fixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

type silentLogger struct{}

func (silentLogger) NewPrefix(string) {
}

func (silentLogger) UpdateWithSuffix(string) {
}

func (silentLogger) PrintNewLine() {
}

type interruptedSegmentReader struct{}

func (interruptedSegmentReader) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func TestDownloadTSFilesRequestsOnlySegments(test *testing.T) {
	fixtures := []struct {
		name     string
		playlist string
	}{
		{name: "trailing newline", playlist: fixtureMediaPlaylist},
		{name: "no trailing newline", playlist: strings.TrimSpace(fixtureMediaPlaylist)},
		{name: "CRLF", playlist: strings.ReplaceAll(fixtureMediaPlaylist, "\n", "\r\n")},
		{name: "minimal headers", playlist: fixtureMinimalPlaylist},
		{name: "absolute segment URLs", playlist: strings.ReplaceAll(fixtureMinimalPlaylist, "segment-", fixtureOrigin+"/media/segment-")},
		{name: "root relative segment URLs", playlist: strings.ReplaceAll(fixtureMinimalPlaylist, "segment-", "/media/segment-")},
	}

	for _, fixture := range fixtures {
		test.Run(fixture.name, func(test *testing.T) {
			unexpectedRequests := setFixtureClient(test, fixture.playlist, http.StatusOK)

			artifact, err := hls.DownloadTSFiles(context.Background(), silentLogger{}, hls.VariantPlaylist{Link: fixtureOrigin + fixturePlaylistPath})
			if err != nil {
				test.Fatalf("download failed: %v", err)
			}

			test.Cleanup(func() {
				if err := artifact.Close(); err != nil {
					test.Error(err)
				}
			})

			expectedBodies := []string{
				fixtureFirstSegmentBody,
				fixtureSecondSegmentBody,
			}
			segments := artifact.Segments()

			if len(segments) != len(expectedBodies) {
				test.Fatalf("expected %d segments, got %d", len(expectedBodies), len(segments))
			}

			for segmentIndex, segment := range segments {
				body, err := os.ReadFile(segment.Path)
				if err != nil {
					test.Fatal(err)
				}

				if string(body) != expectedBodies[segmentIndex] {
					test.Errorf("segment %d: expected %q, got %q", segmentIndex, expectedBodies[segmentIndex], body)
				}
			}

			if unexpectedRequests.Load() != 0 {
				test.Fatal("requested a URL that was not a segment")
			}
		})
	}
}

func TestDownloadTSFilesRejectsRealSegmentFailure(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		setFixtureClient(test, fixtureMediaPlaylist, http.StatusBadGateway)

		artifact, err := hls.DownloadTSFiles(context.Background(), silentLogger{}, hls.VariantPlaylist{Link: fixtureOrigin + fixturePlaylistPath})
		if err == nil || artifact != nil {
			test.Fatalf("expected a failed segment to abort download, got files %v and error %v", artifact, err)
		}

		artifacts, err := os.ReadDir(os.Getenv(fixtureTemporaryDirectoryKey))
		if err != nil || len(artifacts) != 0 {
			test.Fatalf("failed download left temporary artifacts: %v, error %v", artifacts, err)
		}
	})
}

func TestDownloadTSFilesRecoversInterruptedSegment(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		const partialBody = "partial body longer than the complete first segment"

		setFixtureClient(test, fixtureMediaPlaylist, http.StatusOK)

		transport := http.DefaultClient.Transport
		attempts := atomic.Int32{}
		http.DefaultClient.Transport = fixtureTransport(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path == fixtureFirstSegmentPath && attempts.Add(1) == 1 {
				partialReader := strings.NewReader(partialBody)
				body := io.MultiReader(partialReader, interruptedSegmentReader{})

				responseBody := io.NopCloser(body)
				response := &http.Response{
					StatusCode: http.StatusOK,
					Body:       responseBody,
					Request:    request,
				}

				return response, nil
			}

			return transport.RoundTrip(request)
		})

		artifact, err := hls.DownloadTSFiles(context.Background(), silentLogger{}, hls.VariantPlaylist{Link: fixtureOrigin + fixturePlaylistPath})
		if err != nil {
			test.Fatal(err)
		}

		test.Cleanup(func() {
			if err := artifact.Close(); err != nil {
				test.Error(err)
			}
		})

		expectedBodies := []string{
			fixtureFirstSegmentBody,
			fixtureSecondSegmentBody,
		}
		segments := artifact.Segments()

		if len(segments) != len(expectedBodies) {
			test.Fatalf("expected %d complete segments, got %d", len(expectedBodies), len(segments))
		}

		for segmentIndex, segment := range segments {
			body, err := os.ReadFile(segment.Path)
			if err != nil || string(body) != expectedBodies[segmentIndex] {
				test.Fatalf("segment %d retained partial data: %q, error %v", segmentIndex, body, err)
			}
		}

		if attempts.Load() != 2 {
			test.Fatalf("expected two attempts for interrupted segment, got %d", attempts.Load())
		}
	})
}

func TestDownloadTSFilesRejectsMalformedPlaylist(test *testing.T) {
	const (
		emptyPlaylist     = "#EXTM3U\n"
		truncatedPlaylist = "#EXTM3U\n#EXTINF:3.937,\n"
		invalidPlaylist   = "not a playlist"
	)

	for _, playlist := range []string{
		emptyPlaylist,
		truncatedPlaylist,
		invalidPlaylist,
	} {
		test.Run(playlist, func(test *testing.T) {
			setFixtureClient(test, playlist, http.StatusOK)

			artifact, err := hls.DownloadTSFiles(context.Background(), silentLogger{}, hls.VariantPlaylist{Link: fixtureOrigin + fixturePlaylistPath})
			if err == nil || artifact != nil {
				test.Fatalf("expected an invalid playlist error, got files %v and error %v", artifact, err)
			}
		})
	}
}

func setFixtureClient(test *testing.T, playlist string, segmentStatus int) *atomic.Int32 {
	test.Helper()
	test.Setenv(fixtureTemporaryDirectoryKey, test.TempDir())

	originalClient := http.DefaultClient

	test.Cleanup(func() {
		http.DefaultClient = originalClient
	})

	unexpectedRequests := &atomic.Int32{}
	transport := fixtureTransport(func(request *http.Request) (*http.Response, error) {
		statusCode := http.StatusOK

		var body string

		switch request.URL.Path {
		case fixturePlaylistPath:
			body = playlist
		case fixtureFirstSegmentPath:
			body = fixtureFirstSegmentBody
			statusCode = segmentStatus
		case fixtureSecondSegmentPath:
			body = fixtureSecondSegmentBody
			statusCode = segmentStatus
		default:
			unexpectedRequests.Add(1)

			statusCode = http.StatusBadGateway
		}

		bodyReader := strings.NewReader(body)

		responseBody := io.NopCloser(bodyReader)
		response := &http.Response{
			StatusCode: statusCode,
			Body:       responseBody,
			Request:    request,
		}

		return response, nil
	})

	http.DefaultClient = &http.Client{Transport: transport}

	return unexpectedRequests
}

func TestDownloadTSFilesRejectsEncryptionBeforeSegmentRequests(test *testing.T) {
	const (
		header        = "#EXTM3U\n"
		encryptionTag = "#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n"
	)

	playlist := strings.Replace(fixtureMinimalPlaylist, header, header+encryptionTag, 1)
	setFixtureClient(test, playlist, http.StatusOK)

	originalTransport := http.DefaultClient.Transport

	var segmentRequests atomic.Int32

	http.DefaultClient.Transport = fixtureTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != fixturePlaylistPath {
			segmentRequests.Add(1)
		}

		return originalTransport.RoundTrip(request)
	})

	artifact, err := hls.DownloadTSFiles(context.Background(), silentLogger{}, hls.VariantPlaylist{Link: fixtureOrigin + fixturePlaylistPath})
	if err == nil || artifact != nil || segmentRequests.Load() != 0 {
		test.Fatalf("files=%v error=%v segment requests=%d", artifact, err, segmentRequests.Load())
	}

	artifacts, err := os.ReadDir(os.Getenv(fixtureTemporaryDirectoryKey))
	if err != nil || len(artifacts) != 0 {
		test.Fatalf("temporary artifacts=%v error=%v", artifacts, err)
	}
}

func TestDownloadFailureCancelsAndJoinsSiblingRequest(test *testing.T) {
	const (
		cancellationFailureFormat = "files=%v error=%v elapsed=%s"
		siblingRunningMessage     = "sibling request still running after download returned"
		cleanupFailureFormat      = "temporary artifacts=%v error=%v"
	)

	synctest.Test(test, func(test *testing.T) {
		setFixtureClient(test, fixtureMinimalPlaylist, http.StatusOK)

		originalTransport := http.DefaultClient.Transport
		siblingStarted := make(chan struct{})
		siblingStopped := make(chan struct{})
		http.DefaultClient.Transport = fixtureTransport(func(request *http.Request) (*http.Response, error) {
			switch request.URL.Path {
			case fixtureFirstSegmentPath:
				select {
				case <-siblingStarted:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}

				bodyReader := strings.NewReader("")
				responseBody := io.NopCloser(bodyReader)
				response := &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       responseBody,
					Request:    request,
				}

				return response, nil
			case fixtureSecondSegmentPath:
				close(siblingStarted)
				defer close(siblingStopped)

				<-request.Context().Done()

				return nil, request.Context().Err()
			default:
				return originalTransport.RoundTrip(request)
			}
		})

		started := time.Now()
		artifact, err := hls.DownloadTSFiles(context.Background(), silentLogger{}, hls.VariantPlaylist{Link: fixtureOrigin + fixturePlaylistPath})

		var statusError *client.StatusError
		if artifact != nil || !errors.As(err, &statusError) || statusError.Code != http.StatusNotFound || errors.Is(err, context.Canceled) || time.Since(started) != 0 {
			test.Fatalf(cancellationFailureFormat, artifact, err, time.Since(started))
		}

		select {
		case <-siblingStopped:
		default:
			test.Fatal(siblingRunningMessage)
		}

		artifacts, err := os.ReadDir(os.Getenv(fixtureTemporaryDirectoryKey))
		if err != nil || len(artifacts) != 0 {
			test.Fatalf(cleanupFailureFormat, artifacts, err)
		}
	})
}
