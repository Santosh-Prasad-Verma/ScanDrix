package verify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/storage"
)

const PresignedMediaTTL = 5 * time.Minute

var builtinSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\b(?:sk|rk|pk)_(?:live|test)_[A-Za-z0-9]{12,}\b`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{12,}\b`),
	regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._-]{16,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
}

// RedactSecrets replaces any configured environment secret of 8+ characters as well as common
// credential formats across captured QA logs, HTTP traces, screenshots metadata, and fix prompts.
func RedactSecrets(text string, knownSecrets []string) string {
	if text == "" {
		return ""
	}
	out := text
	for _, sec := range knownSecrets {
		trimmed := strings.TrimSpace(sec)
		if len(trimmed) >= 8 {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED_SECRET]")
		}
	}
	for _, re := range builtinSecretPatterns {
		out = re.ReplaceAllString(out, "[REDACTED_TOKEN]")
	}
	return out
}

// RedactHTTPTraces applies 8+ char secret redaction to captured network URLs and error payloads.
func RedactHTTPTraces(entries []HTTPTraceEntry, knownSecrets []string) []HTTPTraceEntry {
	out := make([]HTTPTraceEntry, 0, len(entries))
	for _, e := range entries {
		e.URL = RedactSecrets(e.URL, knownSecrets)
		e.ErrorText = RedactSecrets(e.ErrorText, knownSecrets)
		out = append(out, e)
	}
	return out
}

// MediaResult holds processed video object keys and FFprobe keyframe/scene timeline markers.
type MediaResult struct {
	FullVideoKey      string
	ShortenedVideoKey string
	Markers           []TimelineMarker
	Err               error
}

// ProcessAndUploadVideo transcodes raw Playwright WebM/MP4 video into `full.mp4` and idle-trimmed
// `shortened.mp4` (`mpdecimate` + `-force_key_frames`), extracts FFprobe markers, and stores both
// via CMEK-encrypted RawMediaStorage under verify/{wsID}/{runID}/{executionID}/.
func ProcessAndUploadVideo(
	ctx context.Context,
	rawMedia storage.RawMediaStorage,
	kmsKeyID string,
	wsID, runID, execID uuid.UUID,
	rawVideoPath string,
	baseMarkers []TimelineMarker,
) MediaResult {
	res := MediaResult{Markers: append([]TimelineMarker(nil), baseMarkers...)}
	if strings.TrimSpace(rawVideoPath) == "" {
		return res
	}
	if _, err := os.Stat(rawVideoPath); err != nil {
		res.Err = fmt.Errorf("raw video missing: %w", err)
		return res
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		res.Err = fmt.Errorf("ffmpeg binary not installed: %w", err)
		return res
	}

	tmpDir := filepath.Dir(rawVideoPath)
	fullPath := filepath.Join(tmpDir, "full.mp4")
	shortPath := filepath.Join(tmpDir, "shortened.mp4")

	// Build normalized faststart H.264 full.mp4 with forced 1s keyframes for accurate scrubbing.
	fullCmd := exec.CommandContext(ctx, ffmpegBin,
		"-y", "-i", rawVideoPath,
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-force_key_frames", "expr:gte(t,n_forced*1)",
		"-movflags", "+faststart",
		fullPath,
	)
	if out, cErr := fullCmd.CombinedOutput(); cErr != nil {
		res.Err = fmt.Errorf("ffmpeg full.mp4 failed: %v (%s)", cErr, strings.TrimSpace(string(out)))
		return res
	}

	// Build idle-trimmed shortened.mp4 dropping motionless duplicate frames (`mpdecimate`) while re-timing PTS.
	shortCmd := exec.CommandContext(ctx, ffmpegBin,
		"-y", "-i", fullPath,
		"-vf", "mpdecimate=hi=64*12:lo=64*5:frac=0.33,setpts=N/FRAME_RATE/TB",
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-force_key_frames", "expr:gte(t,n_forced*1)",
		"-movflags", "+faststart",
		shortPath,
	)
	if out, cErr := shortCmd.CombinedOutput(); cErr != nil {
		// Fall back cleanly if shortened trim fails while full.mp4 succeeded.
		shortPath = ""
		_ = out
	}

	if ffprobeBin, pErr := exec.LookPath("ffprobe"); pErr == nil {
		res.Markers = append(res.Markers, ProbeKeyframeMarkers(ctx, ffprobeBin, fullPath)...)
	}

	if rawMedia != nil {
		prefix := fmt.Sprintf("verify/%s/%s/%s", wsID, runID, execID)
		if info, sErr := os.Stat(fullPath); sErr == nil && info.Size() > 0 {
			if data, rErr := os.ReadFile(fullPath); rErr == nil {
				key := prefix + "/full.mp4"
				if pErr := rawMedia.PutRawObject(ctx, key, "video/mp4", bytes.NewReader(data), info.Size(), kmsKeyID); pErr == nil {
					res.FullVideoKey = key
				} else {
					res.Err = pErr
				}
			}
		}
		if shortPath != "" {
			if info, sErr := os.Stat(shortPath); sErr == nil && info.Size() > 0 {
				if data, rErr := os.ReadFile(shortPath); rErr == nil {
					key := prefix + "/shortened.mp4"
					if pErr := rawMedia.PutRawObject(ctx, key, "video/mp4", bytes.NewReader(data), info.Size(), kmsKeyID); pErr == nil {
						res.ShortenedVideoKey = key
					}
				}
			}
		}
	}
	return res
}

// ProbeKeyframeMarkers parses I-frame packet timestamps via ffprobe for video chapter scrubbing.
func ProbeKeyframeMarkers(ctx context.Context, ffprobeBin, videoPath string) []TimelineMarker {
	cmd := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error",
		"-select_streams", "v:0",
		"-skip_frame", "nokey",
		"-show_entries", "frame=pkt_pts_time",
		"-of", "json",
		videoPath,
	)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var parsed struct {
		Frames []struct {
			PTS string `json:"pkt_pts_time"`
		} `json:"frames"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return nil
	}
	markers := make([]TimelineMarker, 0, min(len(parsed.Frames), 30))
	for i, f := range parsed.Frames {
		if i >= 30 {
			break
		}
		tSec, err := strconv.ParseFloat(strings.TrimSpace(f.PTS), 64)
		if err != nil {
			continue
		}
		markers = append(markers, TimelineMarker{
			TimeSec: tSec,
			Label:   fmt.Sprintf("Keyframe @ %.1fs", tSec),
			Kind:    "keyframe",
		})
	}
	return markers
}

// ComputeFindingDedupSignature builds a deterministic SHA-256 signature over finding type +
// title + normalized steps so repeated runs deduplicate reliably before semantic HNSW check.
func ComputeFindingDedupSignature(findingType, title, actual string) string {
	norm := strings.ToLower(strings.TrimSpace(findingType)) + "|" +
		strings.ToLower(strings.TrimSpace(title)) + "|" +
		strings.ToLower(strings.TrimSpace(actual))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])[:32]
}
