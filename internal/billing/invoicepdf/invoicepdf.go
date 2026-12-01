// Package invoicepdf generates styled ScanDrix AI tax invoice PDFs
// using an editorial warm-stone layout with the embedded ScanDrix ribbon logo.
package invoicepdf

import (
	"bytes"
	"compress/zlib"
	_ "embed"
	"fmt"
	"image"
	"image/png"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed assets/scandrix-logo.png
var embeddedLogoPNG []byte

// LineItem represents a single itemized row on the invoice table.
type LineItem struct {
	Description string
	Qty         string
	UnitPrice   string
	Total       string
}

// Data captures all dynamic billing fields rendered into the invoice PDF.
type Data struct {
	InvoiceNumber     string
	IssuedAt          time.Time
	BilledToName      string
	BilledToDetails   []string
	Items             []LineItem
	Subtotal          string
	TaxLabel          string
	TaxAmount         string
	GrandTotal        string
	PaymentProvider   string
	PaymentMethod     string
	PaymentID         string
	OrderID           string
	Status            string
	BillingPeriodText string
	Notes             []string
}

type decodedLogo struct {
	width  int
	height int
	zlib   []byte
	err    error
}

var (
	logoOnce  sync.Once
	logoCache decodedLogo
)

const (
	pageWidth  = 612.0
	pageHeight = 792.0
	marginL    = 52.0
	marginR    = 560.0

	bgR = 241.0 / 255.0
	bgG = 240.0 / 255.0
	bgB = 234.0 / 255.0

	inkR = 28.0 / 255.0
	inkG = 28.0 / 255.0
	inkB = 26.0 / 255.0

	mutedR = 67.0 / 255.0
	mutedG = 67.0 / 255.0
	mutedB = 62.0 / 255.0
)

func getLogoXObjectData() decodedLogo {
	logoOnce.Do(func() {
		img, err := png.Decode(bytes.NewReader(embeddedLogoPNG))
		if err != nil {
			logoCache.err = fmt.Errorf("decode embedded logo: %w", err)
			return
		}
		b := img.Bounds()
		w, h := b.Dx(), b.Dy()
		rgb := make([]byte, w*h*3)
		idx := 0
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				r, g, bl, a := img.At(x, y).RGBA()
				// Composite premultiplied 16-bit RGBA over warm stone #F1F0EA
				rf := float64(r) / 65535.0
				gf := float64(g) / 65535.0
				bf := float64(bl) / 65535.0
				af := float64(a) / 65535.0
				invA := 1.0 - af
				outR := math.Round((rf + bgR*invA) * 255.0)
				outG := math.Round((gf + bgG*invA) * 255.0)
				outB := math.Round((bf + bgB*invA) * 255.0)
				rgb[idx] = clampByte(outR)
				rgb[idx+1] = clampByte(outG)
				rgb[idx+2] = clampByte(outB)
				idx += 3
			}
		}
		var zbuf bytes.Buffer
		zw, err := zlib.NewWriterLevel(&zbuf, zlib.BestCompression)
		if err != nil {
			logoCache.err = err
			return
		}
		if _, err := zw.Write(rgb); err != nil {
			_ = zw.Close()
			logoCache.err = err
			return
		}
		if err := zw.Close(); err != nil {
			logoCache.err = err
			return
		}
		logoCache = decodedLogo{
			width:  w,
			height: h,
			zlib:   zbuf.Bytes(),
		}
	})
	return logoCache
}

func clampByte(v float64) byte {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return byte(v)
}

// Render builds a single-page editorial PDF document matching ScanDrix's invoice layout.
func Render(d Data) ([]byte, error) {
	logo := getLogoXObjectData()
	if logo.err != nil {
		return nil, logo.err
	}

	var cs bytes.Buffer

	// 1. Page background fill (#F1F0EA)
	fmt.Fprintf(&cs, "%.4f %.4f %.4f rg\n0 0 %.0f %.0f re f\n", bgR, bgG, bgB, pageWidth, pageHeight)

	// 2. Top Header: huge "INVOICE" + flush square-corner diagonal down-right arrow (↘)
	headerBaseline := 688.0
	drawText(&cs, "F1", 80.0, marginL-5.0, headerBaseline, inkR, inkG, inkB, "INVOICE")

	// Architectural ↘ arrow in top-right (64x58 box, matched to INVOICE baseline & cap height,
	// clipped cleanly to its bounding box so caps and corners are razor-sharp and flush with marginR).
	arrowW := 64.0
	arrowH := 58.0
	axRight := marginR
	ayBottom := headerBaseline
	axLeft := axRight - arrowW
	ayTop := ayBottom + arrowH
	fmt.Fprintf(&cs, "q\n%.2f %.2f %.2f %.2f re W n\n", axLeft, ayBottom, arrowW, arrowH)
	fmt.Fprintf(&cs, "%.4f %.4f %.4f RG\n7.8 w\n2 J\n0 j\n", inkR, inkG, inkB)
	fmt.Fprintf(&cs, "%.2f %.2f m %.2f %.2f l %.2f %.2f l S\n", axLeft, ayBottom+3.9, axRight-3.9, ayBottom+3.9, axRight-3.9, ayTop)
	fmt.Fprintf(&cs, "%.2f %.2f m %.2f %.2f l S\nQ\n", axLeft, ayTop, axRight-3.9, ayBottom+3.9)

	// 3. Three-column metadata block: BILLED TO: | Customer & Details | INVOICE NO. & Date
	metaTopY := 612.0
	drawText(&cs, "F2", 11.0, marginL, metaTopY, inkR, inkG, inkB, "BILLED TO:")

	col2X := 192.0
	col2MaxW := 188.0
	billedName := strings.TrimSpace(d.BilledToName)
	if billedName == "" {
		billedName = "WORKSPACE CUSTOMER"
	}
	nameLines := wrapText(strings.ToUpper(billedName), 11.0, true, col2MaxW)
	curY := metaTopY
	for i, line := range nameLines {
		if i >= 3 {
			break
		}
		drawText(&cs, "F2", 11.0, col2X, curY, inkR, inkG, inkB, line)
		curY -= 15.0
	}
	curY -= 8.0
	for _, det := range d.BilledToDetails {
		det = strings.TrimSpace(det)
		if det == "" {
			continue
		}
		for _, line := range wrapText(det, 9.5, false, col2MaxW) {
			drawText(&cs, "F1", 9.5, col2X, curY, mutedR, mutedG, mutedB, line)
			curY -= 13.5
		}
	}

	col3X := 398.0
	drawText(&cs, "F2", 11.0, col3X, metaTopY, inkR, inkG, inkB, "INVOICE NO.")
	invNum := strings.TrimSpace(d.InvoiceNumber)
	if invNum == "" {
		invNum = "INV-SCANDRIX"
	}
	drawText(&cs, "F2", 11.0, col3X, metaTopY-15.0, inkR, inkG, inkB, invNum)

	issued := d.IssuedAt
	if issued.IsZero() {
		issued = time.Now().UTC()
	}
	drawText(&cs, "F1", 9.5, col3X, metaTopY-40.0, mutedR, mutedG, mutedB, issued.UTC().Format("January 2, 2006"))

	// 4. Itemized Table Header
	tableHeaderY := 492.0
	xDesc := marginL
	xQty := 320.0
	xPriceR := 472.0
	xTotalR := marginR

	drawText(&cs, "F2", 10.5, xDesc, tableHeaderY, inkR, inkG, inkB, "DESCRIPTION")
	drawText(&cs, "F2", 10.5, xQty, tableHeaderY, inkR, inkG, inkB, "QTY")
	drawRightAlignedText(&cs, "F2", 10.5, xPriceR, tableHeaderY, inkR, inkG, inkB, "PRICE")
	drawRightAlignedText(&cs, "F2", 10.5, xTotalR, tableHeaderY, inkR, inkG, inkB, "TOTAL")

	// Thick rule beneath header
	curY = tableHeaderY - 14.0
	drawRule(&cs, marginL, curY, marginR, 1.8)
	curY -= 24.0

	items := d.Items
	if len(items) == 0 {
		items = []LineItem{{
			Description: "ScanDrix AI Workspace Subscription",
			Qty:         "1",
			UnitPrice:   d.GrandTotal,
			Total:       d.GrandTotal,
		}}
	}

	descMaxW := xQty - xDesc - 18.0
	for _, it := range items {
		if curY < 260.0 {
			break
		}
		lines := wrapText(it.Description, 10.0, false, descMaxW)
		if len(lines) == 0 {
			lines = []string{"Subscription"}
		}
		rowStartY := curY
		for idx, dl := range lines {
			drawText(&cs, "F1", 10.0, xDesc, rowStartY-float64(idx)*14.0, mutedR, mutedG, mutedB, dl)
		}
		qty := strings.TrimSpace(it.Qty)
		if qty == "" {
			qty = "1"
		}
		drawText(&cs, "F1", 10.0, xQty, rowStartY, mutedR, mutedG, mutedB, qty)
		drawRightAlignedText(&cs, "F1", 10.0, xPriceR, rowStartY, mutedR, mutedG, mutedB, it.UnitPrice)
		drawRightAlignedText(&cs, "F1", 10.0, xTotalR, rowStartY, mutedR, mutedG, mutedB, it.Total)

		rowBottomY := rowStartY - float64(len(lines)-1)*14.0 - 16.0
		drawRule(&cs, marginL, rowBottomY, marginR, 0.75)
		curY = rowBottomY - 22.0
	}

	// 5. Subtotal, Tax, Grand Total (aligned cleanly beneath QTY column)
	subVal := strings.TrimSpace(d.Subtotal)
	if subVal == "" {
		subVal = d.GrandTotal
	}
	drawText(&cs, "F2", 10.5, xQty, curY, inkR, inkG, inkB, "SUB TOTAL")
	drawRightAlignedText(&cs, "F2", 10.5, xTotalR, curY, inkR, inkG, inkB, subVal)
	curY -= 19.0

	if strings.TrimSpace(d.TaxAmount) != "" || strings.TrimSpace(d.TaxLabel) != "" {
		taxLbl := strings.TrimSpace(d.TaxLabel)
		if taxLbl == "" {
			taxLbl = "TAX"
		}
		drawText(&cs, "F2", 10.5, xQty, curY, inkR, inkG, inkB, strings.ToUpper(taxLbl))
		drawRightAlignedText(&cs, "F2", 10.5, xTotalR, curY, inkR, inkG, inkB, d.TaxAmount)
		curY -= 16.0
	} else {
		curY -= 4.0
	}

	drawRule(&cs, marginL, curY, marginR, 0.75)
	curY -= 19.0

	drawText(&cs, "F2", 10.5, xQty, curY, inkR, inkG, inkB, "GRAND TOTAL")
	drawRightAlignedText(&cs, "F2", 10.5, xTotalR, curY, inkR, inkG, inkB, d.GrandTotal)
	curY -= 13.0
	drawRule(&cs, marginL, curY, marginR, 0.75)

	// 6. Bottom Footer: PAYMENT METHOD | NOTES (3 lines) | ScanDrix Logo + Wordmark
	footerTopY := 148.0
	if curY-36.0 < footerTopY {
		footerTopY = math.Max(110.0, curY-36.0)
	}

	// Column 1: Payment Method
	drawText(&cs, "F2", 10.5, marginL, footerTopY, inkR, inkG, inkB, "PAYMENT METHOD")
	payLines := []string{"ScanDrix AI"}
	if p := strings.TrimSpace(d.PaymentProvider); p != "" {
		payLines = append(payLines, "Provider: "+p)
	}
	if m := strings.TrimSpace(d.PaymentMethod); m != "" {
		payLines = append(payLines, "Method: "+m)
	}
	if pid := strings.TrimSpace(d.PaymentID); pid != "" {
		payLines = append(payLines, "Payment: "+truncateRight(pid, 26))
	}
	if oid := strings.TrimSpace(d.OrderID); oid != "" {
		payLines = append(payLines, "Order: "+truncateRight(oid, 26))
	}
	py := footerTopY - 22.0
	for i, pl := range payLines {
		if i >= 5 {
			break
		}
		drawText(&cs, "F1", 8.8, marginL, py, mutedR, mutedG, mutedB, pl)
		py -= 12.5
	}

	// Column 2: Notes with 3 horizontal lines
	notesX := 242.0
	notesRight := 396.0
	drawText(&cs, "F2", 10.5, notesX, footerTopY, inkR, inkG, inkB, "NOTES")
	noteTexts := make([]string, 0, 3)
	if st := strings.TrimSpace(d.Status); st != "" {
		noteTexts = append(noteTexts, "Status: "+strings.ToUpper(st))
	}
	if bp := strings.TrimSpace(d.BillingPeriodText); bp != "" {
		noteTexts = append(noteTexts, bp)
	}
	for _, n := range d.Notes {
		if trimmed := strings.TrimSpace(n); trimmed != "" {
			noteTexts = append(noteTexts, trimmed)
		}
	}
	for i := 0; i < 3; i++ {
		lineY := footerTopY - 27.0 - float64(i)*16.0
		if i < len(noteTexts) {
			for _, wline := range wrapText(noteTexts[i], 8.5, false, notesRight-notesX) {
				drawText(&cs, "F1", 8.5, notesX, lineY+3.5, mutedR, mutedG, mutedB, wline)
				break
			}
		}
		drawRule(&cs, notesX, lineY, notesRight, 0.75)
	}

	// Column 3: Embedded ScanDrix Ribbon Logo + "ScanDrix AI" / "scandrix.dev" lockup,
	// top-aligned with PAYMENT METHOD & NOTES headers and flush-right with marginR.
	brandTitleSize := 14.5
	brandSubSize := 9.5
	wordW := math.Max(
		measureTextWidth("ScanDrix AI", brandTitleSize, true),
		measureTextWidth("scandrix.dev", brandSubSize, false),
	)
	textX := marginR - wordW
	logoDrawH := 26.0
	logoDrawW := logoDrawH * float64(logo.width) / float64(logo.height)
	logoGap := 9.0
	logoX := textX - logoGap - logoDrawW

	line1Baseline := footerTopY - 2.0
	line2Baseline := line1Baseline - 14.0
	lockupCenterY := (line1Baseline + 10.4 + line2Baseline) / 2.0
	logoY := lockupCenterY - logoDrawH/2.0

	fmt.Fprintf(&cs, "q\n%.2f 0 0 %.2f %.2f %.2f cm\n/Im1 Do\nQ\n", logoDrawW, logoDrawH, logoX, logoY)
	drawText(&cs, "F2", brandTitleSize, textX, line1Baseline, inkR, inkG, inkB, "ScanDrix AI")
	drawText(&cs, "F1", brandSubSize, textX, line2Baseline, mutedR, mutedG, mutedB, "scandrix.dev")

	return assemblePDF(cs.Bytes(), logo), nil
}

func assemblePDF(contentStream []byte, logo decodedLogo) []byte {
	obj1 := "1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n"
	obj2 := "2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n"
	obj3 := fmt.Sprintf("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.0f %.0f] /Contents 4 0 R /Resources << /Font << /F1 5 0 R /F2 6 0 R >> /XObject << /Im1 7 0 R >> >> >>\nendobj\n", pageWidth, pageHeight)

	var obj4 bytes.Buffer
	fmt.Fprintf(&obj4, "4 0 obj\n<< /Length %d >>\nstream\n", len(contentStream))
	obj4.Write(contentStream)
	obj4.WriteString("\nendstream\nendobj\n")

	obj5 := "5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n"
	obj6 := "6 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold >>\nendobj\n"

	var obj7 bytes.Buffer
	fmt.Fprintf(&obj7, "7 0 obj\n<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /FlateDecode /Length %d >>\nstream\n", logo.width, logo.height, len(logo.zlib))
	obj7.Write(logo.zlib)
	obj7.WriteString("\nendstream\nendobj\n")

	objects := [][]byte{
		[]byte(obj1),
		[]byte(obj2),
		[]byte(obj3),
		obj4.Bytes(),
		[]byte(obj5),
		[]byte(obj6),
		obj7.Bytes(),
	}

	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objects))
	for i, o := range objects {
		offsets[i] = out.Len()
		out.Write(o)
	}
	xrefOffset := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, off := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return out.Bytes()
}

// FormatAmount formats a major currency amount in an ASCII/WinAnsi-safe representation
// for standard Type-1 Helvetica PDF fonts (INR prefix for rupees, $ for USD).
func FormatAmount(amount float64, currency string) string {
	curr := strings.ToUpper(strings.TrimSpace(currency))
	neg := ""
	if amount < 0 {
		neg = "-"
		amount = -amount
	}
	fixed := fmt.Sprintf("%.2f", amount)
	parts := strings.SplitN(fixed, ".", 2)
	intPart := formatCommas(parts[0])
	formatted := neg + intPart + "." + parts[1]
	if curr == "USD" {
		return "$" + formatted
	}
	if curr == "" {
		curr = "INR"
	}
	return curr + " " + formatted
}

// SanitizeWinAnsi normalizes unicode symbols like ₹ so standard Type-1 Helvetica
// streams never emit replacement blanks or encoding artifacts.
func SanitizeWinAnsi(s string) string {
	s = strings.ReplaceAll(s, "₹", "INR ")
	s = strings.ReplaceAll(s, "—", "-")
	s = strings.ReplaceAll(s, "–", "-")
	s = strings.ReplaceAll(s, "’", "'")
	s = strings.ReplaceAll(s, "‘", "'")
	s = strings.ReplaceAll(s, "“", `"`)
	s = strings.ReplaceAll(s, "”", `"`)
	var out strings.Builder
	for _, r := range s {
		if r >= 32 && r <= 126 {
			out.WriteRune(r)
		} else if r == '\n' || r == '\r' || r == '\t' {
			out.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(out.String()), " ")
}

func formatCommas(digits string) string {
	n := len(digits)
	if n <= 3 {
		return digits
	}
	var b strings.Builder
	rem := n % 3
	if rem > 0 {
		b.WriteString(digits[:rem])
		b.WriteByte(',')
	}
	for i := rem; i < n; i += 3 {
		b.WriteString(digits[i : i+3])
		if i+3 < n {
			b.WriteByte(',')
		}
	}
	return b.String()
}

func truncateRight(s string, maxChars int) string {
	s = SanitizeWinAnsi(s)
	if len(s) <= maxChars || maxChars < 4 {
		return s
	}
	return s[:maxChars-3] + "..."
}

func drawRule(buf *bytes.Buffer, x1, y, x2, width float64) {
	fmt.Fprintf(buf, "%.4f %.4f %.4f RG\n%.2f w\n0 J\n%.2f %.2f m %.2f %.2f l S\n",
		inkR, inkG, inkB, width, x1, y, x2, y)
}

func drawText(buf *bytes.Buffer, font string, size, x, y, r, g, b float64, text string) {
	clean := escapePDFString(SanitizeWinAnsi(text))
	fmt.Fprintf(buf, "BT\n/%s %s Tf\n%.4f %.4f %.4f rg\n%.2f %.2f Td\n(%s) Tj\nET\n",
		font, strconv.FormatFloat(size, 'f', 2, 64), r, g, b, x, y, clean)
}

func drawRightAlignedText(buf *bytes.Buffer, font string, size, xRight, y, r, g, b float64, text string) {
	clean := SanitizeWinAnsi(text)
	bold := font == "F2"
	w := measureTextWidth(clean, size, bold)
	drawText(buf, font, size, xRight-w, y, r, g, b, clean)
}

func escapePDFString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "(", `\(`)
	s = strings.ReplaceAll(s, ")", `\)`)
	return s
}

func wrapText(s string, size float64, bold bool, maxWidth float64) []string {
	s = SanitizeWinAnsi(s)
	words := strings.Fields(s)
	if len(words) == 0 {
		return nil
	}
	var lines []string
	cur := words[0]
	for _, w := range words[1:] {
		candidate := cur + " " + w
		if measureTextWidth(candidate, size, bold) <= maxWidth {
			cur = candidate
		} else {
			lines = append(lines, cur)
			cur = w
		}
	}
	lines = append(lines, cur)
	return lines
}

// measureTextWidth uses Adobe Helvetica / Helvetica-Bold 1000-unit AFM metrics
// for ASCII 32..126 so right-alignment and column wrapping are accurate.
func measureTextWidth(s string, fontSize float64, bold bool) float64 {
	total := 0
	for i := 0; i < len(s); i++ {
		total += charWidth1000(s[i], bold)
	}
	return float64(total) * fontSize / 1000.0
}

func charWidth1000(b byte, bold bool) int {
	if b < 32 || b > 126 {
		return 556
	}
	if bold {
		return helveticaBoldWidths[b-32]
	}
	return helveticaWidths[b-32]
}

// Adobe Standard Helvetica (normal) widths for ASCII 32..126
var helveticaWidths = [95]int{
	278, 278, 355, 556, 556, 889, 667, 191, 333, 333, 389, 584, 278, 333, 278, 278,
	556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 278, 278, 584, 584, 584, 556,
	1015, 667, 667, 722, 722, 667, 611, 778, 722, 278, 500, 667, 556, 833, 722, 778,
	667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 278, 278, 278, 469, 556,
	333, 556, 556, 500, 556, 556, 278, 556, 556, 222, 222, 500, 222, 833, 556, 556,
	556, 556, 333, 500, 278, 556, 500, 722, 500, 500, 500, 334, 260, 334, 584,
}

// Adobe Standard Helvetica-Bold widths for ASCII 32..126
var helveticaBoldWidths = [95]int{
	278, 333, 474, 556, 556, 889, 722, 238, 333, 333, 389, 584, 278, 333, 278, 278,
	556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 333, 333, 584, 584, 584, 611,
	975, 722, 722, 722, 722, 667, 611, 778, 722, 278, 556, 722, 611, 833, 722, 778,
	667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 333, 278, 333, 584, 556,
	333, 556, 611, 556, 611, 556, 333, 611, 611, 278, 278, 556, 278, 889, 611, 611,
	611, 611, 389, 556, 333, 611, 556, 778, 556, 556, 500, 389, 280, 389, 584,
}

// EmbeddedLogoSize returns the intrinsic pixel dimensions of the bundled ScanDrix ribbon PNG.
func EmbeddedLogoSize() (image.Point, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(embeddedLogoPNG))
	if err != nil {
		return image.Point{}, err
	}
	return image.Pt(cfg.Width, cfg.Height), nil
}
