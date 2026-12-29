package ffmpeg

import (
	"context"
	"dai/internal/hls"
	"dai/internal/progress"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	noStdinFlag           = "-nostdin"
	overwriteStagingFlag  = "-y"
	failOnErrorFlag       = "-xerror"
	inputFormatFlag       = "-f"
	hlsFormat             = "hls"
	transportFormat       = "mpegts"
	protocolWhitelistFlag = "-protocol_whitelist"
	localProtocol         = "file"
	transportPacketSize   = 188
	transportSyncByte     = 0x47
	inputFlag             = "-i"
	codecFlag             = "-c"
	copyCodec             = "copy"
	audioFilterFlag       = "-bsf:a"
	aacBitstreamFilter    = "aac_adtstoasc"
	verbosityFlag         = "-v"
	errorVerbosity        = "error"
	probeEntriesFlag      = "-show_entries"
	probeEntries          = "format=format_name,duration:stream=codec_type"
	probeFormatFlag       = "-of"
	probeJSONFormat       = "json"
)

const (
	durationToleranceSeconds       = 0.25
	durationToleranceRatio         = 0.05
	invalidExpectedDurationMessage = "expected video duration must be finite and positive"
	incompleteOutputFormat         = "incomplete MP4: expected at least %.3f seconds, got %.3f seconds"
	conversionFilePermissions      = 0o666
	expectedFormat                 = "mp4"
	formatSeparator                = ","
	probeNumberBitSize             = 64
	videoCodecType                 = "video"
)

const (
	cannotConvertAnEmptySegmentListMessage    = "cannot convert an empty segment list"
	conversionDestinationAlreadyExistsMessage = "conversion destination already exists"
	missingOrEmptySegmentMessage              = "missing or empty segment"
	invalidTransportSegmentFormat             = "invalid MPEG-TS segment: %q"
	ffmpegDidNotProduceOutputFormat           = "FFmpeg did not produce output: %w"
	ffmpegProducedAnEmptyOutputMessage        = "FFmpeg produced an empty output"
	cannotValidateMP4Format                   = "cannot validate MP4: %w: %s"
	invalidMP4OutputMessage                   = "invalid MP4 output"
	cannotExecFFmpegFormat                    = "cannot exec FFmpeg: %w: %s"
)

const (
	conversionTimeout = 3 * time.Minute
	probeTimeout      = 30 * time.Second
	manifestPattern   = ".dai-*.m3u8"
	conversionMessage = " ~ converting"
	ffmpegName        = "ffmpeg"
	ffprobeName       = "ffprobe"
)

type processRunner interface {
	Run(context.Context, string, []string) ([]byte, error)
}

// Convert writes a validated MP4 to a new staging path in a caller-owned
// directory. The caller publishes the file only after Convert succeeds.
type Converter interface {
	Convert(
		context.Context,
		progress.Logger,
		hls.Segments,
		string,
	) error
}

func New(runner processRunner) Converter {
	if runner == nil {
		runner = &execRunner{}
	}

	return &converterImpl{runner: runner}
}

type converterImpl struct {
	runner processRunner
}

func (converter *converterImpl) Convert(
	operationContext context.Context,
	logger progress.Logger,
	segments hls.Segments,
	resultName string,
) (resultError error) {
	if err := operationContext.Err(); err != nil {
		return err
	}

	operationContext, cancel := context.WithTimeout(operationContext, conversionTimeout)
	defer cancel()

	expectedDuration := segments.Duration()
	if expectedDuration <= 0 || math.IsNaN(expectedDuration) || math.IsInf(expectedDuration, 0) {
		return errors.New(invalidExpectedDurationMessage)
	}

	resultPath, err := validateConversionInputs(operationContext, segments, resultName)
	if err != nil {
		return err
	}

	staging, err := os.OpenFile(resultPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, conversionFilePermissions)
	if err != nil {
		return err
	}

	converted := false
	defer func() {
		if !converted {
			resultError = errors.Join(resultError, os.Remove(resultPath))
		}
	}()

	if err := staging.Close(); err != nil {
		return err
	}

	// A single TS needs no playlist. Forcing MPEG-TS also handles segments
	// too short for reliable format detection by the HLS demuxer.
	inputPath := segments[0].Path
	inputFormat := transportFormat

	if len(segments) > 1 {
		inputPath, err = createLocalPlaylist(segments)
		if err != nil {
			return err
		}

		defer func() {
			resultError = errors.Join(resultError, os.Remove(inputPath))
		}()

		inputFormat = hlsFormat
	}

	arguments := conversionArguments(inputFormat, inputPath, resultPath)
	if err := converter.convert(operationContext, logger, arguments); err != nil {
		return err
	}

	if err := converter.validateOutput(operationContext, resultPath, expectedDuration); err != nil {
		return err
	}

	if err := operationContext.Err(); err != nil {
		return err
	}

	converted = true

	return nil
}

func (converter *converterImpl) validateOutput(operationContext context.Context, stagedPath string, expectedDuration float64) error {
	info, err := os.Stat(stagedPath)
	if err != nil {
		return fmt.Errorf(ffmpegDidNotProduceOutputFormat, err)
	}

	if !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New(ffmpegProducedAnEmptyOutputMessage)
	}

	probeContext, probeCancel := context.WithTimeout(operationContext, probeTimeout)
	defer probeCancel()

	output, err := converter.runner.Run(probeContext, ffprobeName, []string{verbosityFlag, errorVerbosity, probeEntriesFlag, probeEntries, probeFormatFlag, probeJSONFormat, stagedPath})
	if err != nil {
		return fmt.Errorf(cannotValidateMP4Format, err, output)
	}

	var probe struct {
		Format struct {
			FormatName string `json:"format_name"`
			Duration   string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		return err
	}

	duration, err := strconv.ParseFloat(probe.Format.Duration, probeNumberBitSize)

	hasVideo := false
	for _, stream := range probe.Streams {
		hasVideo = hasVideo || stream.CodecType == videoCodecType
	}

	if err != nil || duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) || !hasVideo || !containsMP4Format(probe.Format.FormatName) {
		return errors.New(invalidMP4OutputMessage)
	}

	tolerance := min(durationToleranceSeconds, expectedDuration*durationToleranceRatio)
	if duration+tolerance < expectedDuration {
		return fmt.Errorf(incompleteOutputFormat, expectedDuration-tolerance, duration)
	}

	return nil
}

func (converter *converterImpl) convert(operationContext context.Context, logger progress.Logger, arguments []string) error {
	stop := progress.SpinningMessageContext(operationContext, logger, conversionMessage, "")
	defer stop()

	output, err := converter.runner.Run(operationContext, ffmpegName, arguments)
	if err != nil {
		return fmt.Errorf(cannotExecFFmpegFormat, err, output)
	}

	return nil
}

func containsMP4Format(formats string) bool {
	for _, format := range strings.Split(formats, formatSeparator) {
		if format == expectedFormat {
			return true
		}
	}

	return false
}

func validateConversionInputs(operationContext context.Context, segments hls.Segments, resultName string) (string, error) {
	if len(segments) == 0 {
		return "", errors.New(cannotConvertAnEmptySegmentListMessage)
	}

	resultPath, err := filepath.Abs(resultName)
	if err != nil {
		return "", err
	}

	if _, err := os.Lstat(resultPath); err == nil {
		return "", errors.New(conversionDestinationAlreadyExistsMessage)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	for _, segment := range segments {
		if err := operationContext.Err(); err != nil {
			return "", err
		}

		if err := validateTransportStream(segment.Path); err != nil {
			return "", err
		}
	}

	return resultPath, nil
}

// The HLS demuxer can silently skip a corrupt trailing segment even with -xerror.
func validateTransportStream(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New(missingOrEmptySegmentMessage)
	}

	if info.Size()%transportPacketSize != 0 {
		return fmt.Errorf(invalidTransportSegmentFormat, path)
	}

	file, err := os.Open(path)
	if err != nil {
		return err
	}

	var header [1]byte

	_, readError := file.ReadAt(header[:], 0)
	if err := errors.Join(readError, file.Close()); err != nil {
		return err
	}

	if header[0] != transportSyncByte {
		return fmt.Errorf(invalidTransportSegmentFormat, path)
	}

	return nil
}

func createLocalPlaylist(segments hls.Segments) (string, error) {
	directory := filepath.Dir(segments[0].Path)

	manifest, err := os.CreateTemp(directory, manifestPattern)
	if err != nil {
		return "", err
	}

	writeError := segments.WritePlaylist(manifest)
	if err := errors.Join(writeError, manifest.Close()); err != nil {
		return "", errors.Join(err, os.Remove(manifest.Name()))
	}

	return manifest.Name(), nil
}

func conversionArguments(inputFormat string, inputPath string, stagedPath string) []string {
	return []string{
		noStdinFlag, overwriteStagingFlag, failOnErrorFlag,
		protocolWhitelistFlag, localProtocol,
		inputFormatFlag, inputFormat,
		inputFlag, inputPath,
		codecFlag, copyCodec,
		audioFilterFlag, aacBitstreamFilter,
		stagedPath,
	}
}
