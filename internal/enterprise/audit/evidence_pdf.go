package audit

import (
	"bytes"
	"fmt"
	"strings"
)

// BuildEvidencePackPDF generates a standards-compliant PDF 1.4 single-page report
// summarizing compliance alignment metrics without external Chromium or binary deps.
func BuildEvidencePackPDF(lines []string) []byte {
	var stream strings.Builder
	stream.WriteString("BT\n/F1 11 Tf\n50 750 Td\n16 TL\n")
	for i, line := range lines {
		escaped := escapePDFText(line)
		if i == 0 {
			stream.WriteString(fmt.Sprintf("(%s) Tj\n", escaped))
		} else {
			stream.WriteString(fmt.Sprintf("T* (%s) Tj\n", escaped))
		}
	}
	stream.WriteString("ET\n")
	streamData := stream.String()

	objs := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>\nendobj\n",
		fmt.Sprintf("4 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(streamData), streamData),
		"5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
	}

	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for i, o := range objs {
		offsets[i+1] = pdf.Len()
		pdf.WriteString(o)
	}
	xrefOffset := pdf.Len()
	pdf.WriteString(fmt.Sprintf("xref\n0 %d\n", len(objs)+1))
	pdf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objs); i++ {
		pdf.WriteString(fmt.Sprintf("%010d 00000 n \n", offsets[i]))
	}
	pdf.WriteString(fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xrefOffset))
	return pdf.Bytes()
}

func escapePDFText(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "(", "\\(")
	s = strings.ReplaceAll(s, ")", "\\)")
	var b strings.Builder
	for _, r := range s {
		if r >= 32 && r <= 126 {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	return b.String()
}
