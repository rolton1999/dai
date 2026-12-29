# Live E2E tests

Run these targets from the project root:

| Target | Download |
| --- | --- |
| `make e2e-single` | Single video with `--jobs 1`. |
| `make e2e-playlist` | Sequential playlist with `--jobs 1`. |
| `make e2e-playlist-parallel` | Concurrent playlist with `--jobs 4`. |
| `make e2e-playlist-resume` | Playlist recovery across two processes with `--resume --jobs 4`. |

`make e2e` runs all four. All playlist modes verify the same reference checksums
in separate temporary directories. The concurrent test checks completed outputs;
unit tests independently verify the worker limit and immediate slot reuse.

The resume target first downloads and checksums the playlist, then removes one
MP4 inside its temporary directory and starts DAI again with the same manifest.
It verifies that the missing video is restored, every output matches the original
checksums, and the retained MP4s keep their original inodes. Interruption during
active downloads is covered by deterministic tests; this live test exercises
restart with a partially present set of completed files. It never resumes segments.

Each target streams download/conversion progress and checksum results directly
to the terminal and finishes with `E2E single: PASSED` or `E2E playlist-parallel: FAILED`
(as applicable), preserving a nonzero exit status on failure.
It builds `cmd/dai`, downloads the single
video and the complete playlist linked in `run.sh`, and checks every MP4 against
`checksums.sha256`. Missing, extra, or changed files fail the test.

Requires network access, FFmpeg/FFprobe, and `shasum`. Downloads and segments live in a
temporary directory that is removed when the script exits. Existing user files
are untouched.

Calculate the reference checksums manually from verified downloads, arranged in
`single/` and `playlist/` directories:

```sh
cd /path/to/verified-downloads
shasum -a 256 single/*.mp4 playlist/*.mp4 > /path/to/dai/tests/e2e/checksums.sha256
```

The script never generates or updates reference checksums. Use the same FFmpeg
build as the reference: different muxer versions or upstream re-encoding can
change full-file checksums. An empty reference file fails before downloading.

The current references use FFmpeg 9.0.2 and include the corrected HLS segment
timing. The MP4 checksum covers container timestamps as well as encoded data.
When updating references, use `make test-integration` to check timestamp spacing.
For a timing-only change, compare the encoded streams of the previous and new
downloads with the following command on each file.

```sh
ffmpeg -v error -i video.mp4 -map 0:v:0 -map 0:a:0 -c copy -f streamhash -hash sha256 -
```

Matching stream hashes can coexist with different MP4 checksums. Stream hashes
alone cannot detect timing regressions, so E2E checks the complete files.
