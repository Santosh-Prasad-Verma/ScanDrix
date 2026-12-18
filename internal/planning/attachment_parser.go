package planning

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
)

const (
	// MaxAttachmentBytes enforces a strict 10 MB per-file upload ceiling.
	MaxAttachmentBytes = 10 * 1024 * 1024
	// MaxPDFPages bounds untrusted PDF ingestion against zip/page bombs.
	MaxPDFPages = 50
	// MaxExtractedTextChars caps extracted attachment text injected into planning context.
	MaxExtractedTextChars = 24000
)

// ParseAndValidateAttachment verifies MIME magic bytes (never trusting file extensions),
// enforces size and PDF page caps, and runs extraction inside a networkless sandbox when
// available (falling back to pure-Go safe parser without host shell execution).
func ParseAndValidateAttachment(
	ctx context.Context,
	spec AttachmentSpec,
	sandboxProv sandboxContracts.ISandboxProvider,
) (AttachmentSpec, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(spec.ContentBase64))
	if err != nil {
		return spec, fmt.Errorf("invalid base64 attachment %q: %w", spec.Filename, err)
	}
	if len(raw) == 0 {
		return spec, fmt.Errorf("attachment %q is empty", spec.Filename)
	}
	if len(raw) > MaxAttachmentBytes {
		return spec, fmt.Errorf("attachment %q exceeds 10MB cap (%d bytes)", spec.Filename, len(raw))
	}
	spec.SizeBytes = len(raw)

	detectedMime, err := detectMagicMime(raw)
	if err != nil {
		return spec, fmt.Errorf("attachment %q rejected: %w", spec.Filename, err)
	}
	spec.MimeType = detectedMime

	switch detectedMime {
	case "application/pdf":
		pages := countPDFPages(raw)
		if pages > MaxPDFPages {
			return spec, fmt.Errorf("PDF %q exceeds %d page cap (%d pages)", spec.Filename, MaxPDFPages, pages)
		}
		spec.PageCount = pages

		// Attempt extraction inside networkless sandbox microVM first when configured.
		if sandboxProv != nil && sandboxProv.IsAvailable() {
			if txt, sbErr := extractPDFInNetworklessSandbox(ctx, sandboxProv, spec.Filename, raw); sbErr == nil && strings.TrimSpace(txt) != "" {
				spec.ExtractedText = truncateText(txt, MaxExtractedTextChars)
				spec.ParserKind = "sandbox"
				spec.ContentBase64 = "" // Do not persist heavy raw base64 inside plan JSON once extracted
				return spec, nil
			}
		}

		// Safe pure-Go PDF text extractor (no host shell/CGo)
		txt := extractPDFTextSafe(raw)
		if txt == "" {
			txt = fmt.Sprintf("[PDF attachment: %s, %d page(s), %d bytes — scanned/image PDF requires OCR/vision model]", spec.Filename, pages, len(raw))
		}
		spec.ExtractedText = truncateText(txt, MaxExtractedTextChars)
		spec.ParserKind = "deterministic_pdf"

	case "image/png", "image/jpeg", "image/gif", "image/webp":
		w, h := extractImageDimensions(detectedMime, raw)
		spec.Width = w
		spec.Height = h
		spec.ExtractedText = fmt.Sprintf("[Image attachment: %s (%s, %dx%d, %d bytes)]", spec.Filename, detectedMime, w, h, len(raw))
		spec.ParserKind = "image_vision"

	case "text/plain":
		spec.ExtractedText = truncateText(string(raw), MaxExtractedTextChars)
		spec.ParserKind = "text"
	}

	// Scrub raw base64 from persisted metadata JSON after validation & extraction.
	spec.ContentBase64 = ""
	return spec, nil
}

func detectMagicMime(raw []byte) (string, error) {
	switch {
	case bytes.HasPrefix(raw, []byte("%PDF-")):
		return "application/pdf", nil
	case len(raw) >= 8 && bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}):
		return "image/png", nil
	case len(raw) >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff:
		return "image/jpeg", nil
	case bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a")):
		return "image/gif", nil
	case len(raw) >= 12 && bytes.Equal(raw[:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")):
		return "image/webp", nil
	case utf8.Valid(raw) && bytes.IndexByte(raw, 0) < 0:
		return "text/plain", nil
	default:
		return "", errors.New("unsupported or mismatched file magic bytes (allowed: PDF, PNG, JPEG, GIF, WebP, UTF-8 text)")
	}
}

func extractPDFInNetworklessSandbox(
	ctx context.Context,
	prov sandboxContracts.ISandboxProvider,
	filename string,
	raw []byte,
) (string, error) {
	sb, err := prov.CreateSandboxWithRepo(ctx, sandboxContracts.CreateSandboxParams{
		Platform: models.ProviderGitHub,
		SandboxMetadata: map[string]string{
			"purpose":        "plan_attachment_parse",
			"network_policy": "deny_all",
		},
	})
	if err != nil {
		return "", err
	}
	defer func() { _ = sb.Destroy(context.Background()) }()

	relName := "attachment_input.pdf"
	if wErr := sb.WriteFile(relName, raw); wErr != nil {
		return "", wErr
	}
	// Execute strict read-only python/pdftotext extraction inside isolated microVM without network.
	cmd := fmt.Sprintf("python3 -c \"import pypdf; r=pypdf.PdfReader(%s); print('\\n'.join((p.extract_text() or '') for p in r.pages[:%d]))\" 2>/dev/null || pdftotext -l %d %s - 2>/dev/null",
		sandboxContracts.ShSingleQuote(relName), MaxPDFPages, MaxPDFPages, sandboxContracts.ShSingleQuote(relName))
	res, err := sb.Run(ctx, cmd, map[string]string{"NO_PROXY": "*", "HTTP_PROXY": "", "HTTPS_PROXY": ""}, 20*time.Second)
	if err != nil || res == nil || res.ExitCode != 0 {
		return "", fmt.Errorf("sandbox pdf extraction failed for %s", filename)
	}
	return res.Stdout, nil
}

var (
	pdfPageTypeRe = regexp.MustCompile(`/Type\s*/Page\b`)
	pdfTextOpRe   = regexp.MustCompile(`\(([^()\\]*(?:\\.[^()\\]*)*)\)\s*Tj`)
	pdfStreamRe   = regexp.MustCompile(`(?s)stream\r?\n(.*?)\r?\nendstream`)
)

func countPDFPages(raw []byte) int {
	n := len(pdfPageTypeRe.FindAll(raw, MaxPDFPages+5))
	if n == 0 {
		return 1
	}
	return n
}

// extractPDFTextSafe extracts uncompressed and FlateDecode PDF literal text streams in pure Go.
func extractPDFTextSafe(raw []byte) string {
	var out strings.Builder
	extractFromChunk := func(chunk []byte) {
		for _, m := range pdfTextOpRe.FindAllSubmatch(chunk, 2000) {
			txt := unescapePDFLiteral(string(m[1]))
			if strings.TrimSpace(txt) != "" {
				out.WriteString(txt)
				out.WriteByte(' ')
			}
		}
	}

	extractFromChunk(raw)
	for _, sm := range pdfStreamRe.FindAllSubmatch(raw, 200) {
		zr, err := zlib.NewReader(bytes.NewReader(sm[1]))
		if err != nil {
			continue
		}
		decompressed, err := io.ReadAll(io.LimitReader(zr, 2*1024*1024))
		_ = zr.Close()
		if err == nil && len(decompressed) > 0 {
			extractFromChunk(decompressed)
		}
	}
	return strings.TrimSpace(out.String())
}

func unescapePDFLiteral(s string) string {
	return strings.NewReplacer(`\(`, `(`, `\)`, `)`, `\\`, `\`, `\n`, "\n", `\r`, "", `\t`, " ").Replace(s)
}

func extractImageDimensions(mime string, raw []byte) (int, int) {
	switch mime {
	case "image/png":
		if len(raw) >= 24 {
			return int(binary.BigEndian.Uint32(raw[16:20])), int(binary.BigEndian.Uint32(raw[20:24]))
		}
	case "image/gif":
		if len(raw) >= 10 {
			return int(binary.LittleEndian.Uint16(raw[6:8])), int(binary.LittleEndian.Uint16(raw[8:10]))
		}
	case "image/jpeg":
		// Scan JPEG SOF0/SOF2 marker segments
		i := 2
		for i+9 < len(raw) {
			if raw[i] != 0xff {
				break
			}
			marker := raw[i+1]
			if marker == 0xc0 || marker == 0xc2 {
				h := int(binary.BigEndian.Uint16(raw[i+5 : i+7]))
				w := int(binary.BigEndian.Uint16(raw[i+7 : i+9]))
				return w, h
			}
			if i+4 >= len(raw) {
				break
			}
			segLen := int(binary.BigEndian.Uint16(raw[i+2 : i+4]))
			if segLen < 2 {
				break
			}
			i += 2 + segLen
		}
	}
	return 0, 0
}

func truncateText(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	return s[:maxChars] + "\n...[truncated]"
}
