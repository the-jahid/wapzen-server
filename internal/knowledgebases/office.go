package knowledgebases

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/extrame/xls"
	"github.com/richardlehane/mscfb"
	"github.com/xuri/excelize/v2"
	"golang.org/x/text/encoding/charmap"
)

// Text out of the Office formats: spreadsheets (.xlsx, .xls), PowerPoint
// (.pptx) and legacy Word (.doc). The chat server's
// src/knowledge-bases/office.ts writes the same shapes, so a document indexes
// alike in either workspace.

// maxUnzippedBytes bounds what a zip-based upload may unpack to. A 10 MB upload
// of repeated bytes can inflate to gigabytes; real documents stay far below it
// (a 10 MB workbook unpacks to around 100 MB of XML).
const maxUnzippedBytes = 200 << 20

func unreadable(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrUnsupportedFileType}, args...)...)
}

// openZip reads a zip's central directory and refuses one whose entries would
// unpack past maxUnzippedBytes. Nothing is inflated here.
func openZip(data []byte, what string) (*zip.Reader, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, unreadable("the file is not a readable %s", what)
	}
	var total uint64
	for _, file := range archive.File {
		total += file.UncompressedSize64
	}
	if total > maxUnzippedBytes {
		return nil, unreadable("the %s unpacks to more than %d MB", what, maxUnzippedBytes>>20)
	}
	return archive, nil
}

// extractXLSX reads every sheet of a workbook, values as Excel shows them.
func extractXLSX(data []byte) (string, error) {
	if _, err := openZip(data, ".xlsx workbook"); err != nil {
		return "", err
	}
	book, err := excelize.OpenReader(bytes.NewReader(data), excelize.Options{
		UnzipSizeLimit: maxUnzippedBytes,
		// Excel's default date format, which otherwise reads as mm-dd-yy.
		ShortDatePattern: "yyyy-mm-dd",
	})
	if err != nil {
		return "", unreadable("the file is not a readable .xlsx workbook (if it is password protected, remove the password first)")
	}
	defer book.Close()

	var sheets []string
	for _, name := range book.GetSheetList() {
		rows, err := book.GetRows(name)
		if err != nil {
			return "", unreadable("sheet %q of the workbook could not be read", name)
		}
		if text := sheetText(name, rows); text != "" {
			sheets = append(sheets, text)
		}
	}
	return strings.Join(sheets, "\n\n"), nil
}

// extractXLS reads a Excel 97-2003 workbook. The reader panics on some
// malformed files instead of returning an error.
func extractXLS(data []byte) (text string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			text, err = "", unreadable("the file is not a readable .xls workbook (%v)", recovered)
		}
	}()
	book, err := xls.OpenReader(bytes.NewReader(data), "utf-8")
	if err != nil || book == nil {
		return "", unreadable("the file is not a readable .xls workbook (if it is password protected, remove the password first)")
	}

	var sheets []string
	for i := 0; i < book.NumSheets(); i++ {
		sheet := book.GetSheet(i)
		if sheet == nil {
			continue
		}
		var rows [][]string
		for r := 0; r <= int(sheet.MaxRow); r++ {
			row := sheet.Row(r)
			if row == nil {
				continue
			}
			// LastCol is one past the last cell, as BIFF stores it.
			cells := make([]string, 0, row.LastCol())
			for c := 0; c < row.LastCol(); c++ {
				cells = append(cells, row.Col(c))
			}
			rows = append(rows, cells)
		}
		if text := sheetText(sheet.Name, rows); text != "" {
			sheets = append(sheets, text)
		}
	}
	return strings.Join(sheets, "\n\n"), nil
}

var cellSpace = regexp.MustCompile(`\s+`)

// sheetText renders one sheet as "Sheet: <name>" and one line per row. Every
// row names its columns ("Price: 80; Stock: 4"), so a chunk cut from the middle
// of a long sheet still says what its numbers are. The header is the first row
// with two or more values; a title row above it ("Price list 2026") is kept as
// a plain line. A sheet with no such row is a plain list, one row per line.
func sheetText(name string, rows [][]string) string {
	var cleaned [][]string
	for _, row := range rows {
		cells := make([]string, len(row))
		filled := false
		for i, cell := range row {
			cells[i] = strings.TrimSpace(cellSpace.ReplaceAllString(cell, " "))
			filled = filled || cells[i] != ""
		}
		if filled {
			cleaned = append(cleaned, cells)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}

	plain := func(row []string) string {
		var values []string
		for _, value := range row {
			if value != "" {
				values = append(values, value)
			}
		}
		return strings.Join(values, "; ")
	}
	headerAt := -1
	for i, row := range cleaned {
		filled := 0
		for _, value := range row {
			if value != "" {
				filled++
			}
		}
		if filled >= 2 {
			headerAt = i
			break
		}
	}

	lines := []string{"Sheet: " + name}
	if headerAt < 0 {
		for _, row := range cleaned {
			lines = append(lines, plain(row))
		}
		return strings.Join(lines, "\n")
	}
	for _, row := range cleaned[:headerAt] {
		lines = append(lines, plain(row))
	}
	header, body := cleaned[headerAt], cleaned[headerAt+1:]
	if len(body) == 0 {
		lines = append(lines, plain(header))
	}
	for _, row := range body {
		var values []string
		for i, value := range row {
			switch {
			case value == "":
			case i < len(header) && header[i] != "":
				values = append(values, header[i]+": "+value)
			default:
				values = append(values, value)
			}
		}
		lines = append(lines, strings.Join(values, "; "))
	}
	return strings.Join(lines, "\n")
}

var (
	slideIDPattern      = regexp.MustCompile(`<p:sldId\b[^>]*>`)
	relationshipPattern = regexp.MustCompile(`<Relationship\b[^>]*>`)
	slidePartPattern    = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)
	shapePattern        = regexp.MustCompile(`(?s)<p:sp\b.*?</p:sp>`)
	boilerplatePattern  = regexp.MustCompile(`<p:ph\b[^>]*\btype="(?:sldNum|dt|ftr|hdr|sldImg)"`)
	emptyParagraph      = regexp.MustCompile(`<a:p\s*/>`)
	paragraphPattern    = regexp.MustCompile(`(?s)<a:p\b[^>]*>(.*?)</a:p>`)
	runPattern          = regexp.MustCompile(`<a:br\b[^>]*/?>|<a:t(?:\s[^>]*)?>([^<]*)</a:t>`)
	// Built once: files are extracted concurrently, so this map is only read.
	xmlAttributePatterns = func() map[string]*regexp.Regexp {
		patterns := map[string]*regexp.Regexp{}
		for _, name := range []string{"r:id", "Id", "Type", "Target", "TargetMode"} {
			patterns[name] = regexp.MustCompile(`\s` + regexp.QuoteMeta(name) + `="([^"]*)"`)
		}
		return patterns
	}()
)

// extractPPTX reads slides in the order they are shown, each as "Slide <n>",
// its text, then its speaker notes. Slide numbers, dates and footers are left
// out: they repeat on every slide and say nothing.
func extractPPTX(data []byte) (string, error) {
	archive, err := openZip(data, ".pptx presentation")
	if err != nil {
		return "", err
	}
	parts := make(map[string]*zip.File, len(archive.File))
	for _, file := range archive.File {
		parts[file.Name] = file
	}
	read := func(name string) string {
		file, ok := parts[name]
		if !ok {
			return ""
		}
		body, err := file.Open()
		if err != nil {
			return ""
		}
		defer body.Close()
		content, _ := io.ReadAll(io.LimitReader(body, maxUnzippedBytes))
		return string(content)
	}

	slides := slideOrder(parts, read)
	if len(slides) == 0 {
		return "", unreadable("the file is not a readable .pptx presentation")
	}
	var out []string
	for i, slide := range slides {
		text := drawingText(read(slide))
		notes := ""
		for _, rel := range relationships(read, slide) {
			if strings.HasSuffix(rel.kind, "/notesSlide") {
				notes = drawingText(read(rel.target))
				break
			}
		}
		if text == "" && notes == "" {
			continue
		}
		block := []string{fmt.Sprintf("Slide %d", i+1)}
		if text != "" {
			block = append(block, text)
		}
		if notes != "" {
			block = append(block, "Notes: "+notes)
		}
		out = append(out, strings.Join(block, "\n"))
	}
	return strings.Join(out, "\n\n"), nil
}

// slideOrder lists the slide parts as presentation.xml orders them, or by file
// number when that list cannot be read.
func slideOrder(parts map[string]*zip.File, read func(string) string) []string {
	targets := map[string]string{}
	for _, rel := range relationships(read, "ppt/presentation.xml") {
		targets[rel.id] = rel.target
	}
	var ordered []string
	for _, tag := range slideIDPattern.FindAllString(read("ppt/presentation.xml"), -1) {
		if target, ok := targets[xmlAttribute(tag, "r:id")]; ok && parts[target] != nil {
			ordered = append(ordered, target)
		}
	}
	if len(ordered) > 0 {
		return ordered
	}

	number := func(name string) int {
		n, _ := strconv.Atoi(slidePartPattern.FindStringSubmatch(name)[1])
		return n
	}
	for name := range parts {
		if slidePartPattern.MatchString(name) {
			ordered = append(ordered, name)
		}
	}
	sort.Slice(ordered, func(a, b int) bool { return number(ordered[a]) < number(ordered[b]) })
	return ordered
}

type relationship struct{ id, kind, target string }

// relationships lists a part's internal relationships, targets resolved to
// part names.
func relationships(read func(string) string, part string) []relationship {
	dir := path.Dir(part)
	var out []relationship
	for _, tag := range relationshipPattern.FindAllString(read(path.Join(dir, "_rels", path.Base(part)+".rels")), -1) {
		target := xmlAttribute(tag, "Target")
		if target == "" || xmlAttribute(tag, "TargetMode") == "External" {
			continue
		}
		if strings.HasPrefix(target, "/") {
			target = target[1:]
		} else {
			target = path.Clean(path.Join(dir, target))
		}
		out = append(out, relationship{id: xmlAttribute(tag, "Id"), kind: xmlAttribute(tag, "Type"), target: target})
	}
	return out
}

func xmlAttribute(tag, name string) string {
	if match := xmlAttributePatterns[name].FindStringSubmatch(tag); match != nil {
		return decodeXMLText(match[1])
	}
	return ""
}

// drawingText is the text of a slide or notes part: one line per paragraph in
// document order, table cells included.
func drawingText(xml string) string {
	xml = shapePattern.ReplaceAllStringFunc(xml, func(shape string) string {
		if boilerplatePattern.MatchString(shape) {
			return ""
		}
		return shape
	})
	xml = emptyParagraph.ReplaceAllString(xml, "")

	var lines []string
	for _, paragraph := range paragraphPattern.FindAllStringSubmatch(xml, -1) {
		var line strings.Builder
		for _, run := range runPattern.FindAllStringSubmatch(paragraph[1], -1) {
			if strings.HasPrefix(run[0], "<a:br") {
				line.WriteString("\n")
				continue
			}
			line.WriteString(decodeXMLText(run[1]))
		}
		if text := strings.TrimSpace(line.String()); text != "" {
			lines = append(lines, text)
		}
	}
	return strings.Join(lines, "\n")
}

var xmlEntityPattern = regexp.MustCompile(`&(#[xX][0-9a-fA-F]+|#[0-9]+|amp|lt|gt|quot|apos);`)

func decodeXMLText(text string) string {
	return xmlEntityPattern.ReplaceAllStringFunc(text, func(entity string) string {
		name := entity[1 : len(entity)-1]
		switch name {
		case "amp":
			return "&"
		case "lt":
			return "<"
		case "gt":
			return ">"
		case "quot":
			return `"`
		case "apos":
			return "'"
		}
		var code uint64
		var err error
		if name[1] == 'x' || name[1] == 'X' {
			code, err = strconv.ParseUint(name[2:], 16, 32)
		} else {
			code, err = strconv.ParseUint(name[1:], 10, 32)
		}
		if err != nil || code == 0 || code > 0x10FFFF {
			return ""
		}
		return string(rune(code))
	})
}

// extractDOC reads a Word 97-2003 document: its body, then its text boxes,
// footnotes and endnotes, like the chat server. Headers, footers and comments
// are left out.
//
// The format ([MS-DOC]) keeps the text in the WordDocument stream as pieces,
// listed by the piece table in the table stream. Each piece is either 8-bit
// Windows-1252 ("compressed") or UTF-16. The character positions run through
// the body, footnotes, headers, comments, endnotes and text boxes in turn,
// with the FIB giving each part's length.
func extractDOC(data []byte) (string, error) {
	notWord := unreadable("the file is not a readable .doc document")
	container, err := mscfb.New(bytes.NewReader(data))
	if err != nil {
		return "", notWord
	}
	streams := map[string][]byte{}
	for entry, err := container.Next(); err == nil; entry, err = container.Next() {
		if len(entry.Path) > 0 {
			continue
		}
		switch entry.Name {
		case "WordDocument", "0Table", "1Table":
			if entry.Size > int64(len(data))*4 {
				return "", notWord
			}
			content := make([]byte, entry.Size)
			if _, err := io.ReadFull(entry, content); err != nil {
				return "", notWord
			}
			streams[entry.Name] = content
		}
	}

	word := streams["WordDocument"]
	u16 := func(b []byte, at int) (int, bool) {
		if at < 0 || at+2 > len(b) {
			return 0, false
		}
		return int(binary.LittleEndian.Uint16(b[at:])), true
	}
	u32 := func(b []byte, at int) (int, bool) {
		if at < 0 || at+4 > len(b) {
			return 0, false
		}
		return int(binary.LittleEndian.Uint32(b[at:])), true
	}

	if ident, ok := u16(word, 0); !ok || ident != 0xA5EC {
		return "", notWord
	}
	if nFib, _ := u16(word, 2); nFib < 0xC1 {
		return "", unreadable("the .doc was saved by Word 95 or earlier; save it as .docx or .pdf")
	}
	flags, _ := u16(word, 0x0A)
	if flags&0x0100 != 0 {
		return "", unreadable("the .doc document is password protected; remove the password first")
	}
	table := streams["0Table"]
	if flags&0x0200 != 0 {
		table = streams["1Table"]
	}

	// The FIB's variable parts: 16-bit values, then 32-bit ones (the part
	// lengths), then the fc/lcb pairs (where the piece table lies).
	at := 32
	csw, ok := u16(word, at)
	if !ok {
		return "", notWord
	}
	at += 2 + csw*2
	cslw, ok := u16(word, at)
	if !ok || cslw < 11 {
		return "", notWord
	}
	longs := at + 2
	at += 2 + cslw*4
	pairs, ok := u16(word, at)
	if !ok || pairs <= 33 {
		return "", notWord
	}
	fcClx, ok1 := u32(word, at+2+33*8)
	lcbClx, ok2 := u32(word, at+2+33*8+4)
	if !ok1 || !ok2 || fcClx+lcbClx > len(table) || lcbClx == 0 {
		return "", notWord
	}
	// ccpText, ccpFtn, ccpHdd, ccpMcr, ccpAtn, ccpEdn, ccpTxbx in order.
	var lengths [7]int
	for i := range lengths {
		lengths[i], _ = u32(word, longs+(3+i)*4)
	}

	clx := table[fcClx : fcClx+lcbClx]
	i := 0
	for i < len(clx) && clx[i] == 0x01 {
		size, ok := u16(clx, i+1)
		if !ok {
			return "", notWord
		}
		i += 3 + size
	}
	if i >= len(clx) || clx[i] != 0x02 {
		return "", notWord
	}
	lcb, ok := u32(clx, i+1)
	if !ok || i+5+lcb > len(clx) || lcb < 4 {
		return "", notWord
	}
	plc := clx[i+5 : i+5+lcb]
	pieces := (lcb - 4) / 12

	total := 0
	for _, n := range lengths {
		total += n
	}
	// One UTF-16 unit per character position.
	units := make([]uint16, 0, total)
	for p := 0; p < pieces && len(units) < total; p++ {
		start, _ := u32(plc, p*4)
		end, _ := u32(plc, (p+1)*4)
		fc, _ := u32(plc, (pieces+1)*4+p*8+2)
		count := min(end-start, total-len(units))
		if count <= 0 {
			continue
		}
		if fc&0x40000000 != 0 {
			offset := (fc &^ 0x40000000) / 2
			if offset+count > len(word) {
				return "", notWord
			}
			for _, b := range word[offset : offset+count] {
				units = append(units, uint16(charmap.Windows1252.DecodeByte(b)))
			}
			continue
		}
		if fc+count*2 > len(word) {
			return "", notWord
		}
		for k := 0; k < count; k++ {
			units = append(units, binary.LittleEndian.Uint16(word[fc+k*2:]))
		}
	}

	// The parts by character position: body, footnotes, headers, macros,
	// comments, endnotes, text boxes.
	var bounds [8]int
	for k, n := range lengths {
		bounds[k+1] = min(bounds[k]+n, len(units))
	}
	part := func(k int) string { return wordText(units[bounds[k]:bounds[k+1]]) }
	var out []string
	for _, k := range []int{0, 6, 1, 5} {
		if text := strings.TrimSpace(part(k)); text != "" {
			out = append(out, text)
		}
	}
	return strings.Join(out, "\n\n"), nil
}

// wordText turns a run of Word character positions into plain text: field
// codes dropped (their results kept), paragraph and cell marks into line
// breaks and tabs, object anchors removed.
func wordText(units []uint16) string {
	var out []uint16
	// One entry per open field: true while inside its instructions.
	var fields []bool
	inInstructions := func() bool {
		for _, instructions := range fields {
			if instructions {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(units); i++ {
		switch unit := units[i]; unit {
		case 0x13:
			fields = append(fields, true)
		case 0x14:
			if len(fields) > 0 {
				fields[len(fields)-1] = false
			}
		case 0x15:
			if len(fields) > 0 {
				fields = fields[:len(fields)-1]
			}
		default:
			if inInstructions() {
				continue
			}
			switch unit {
			case 0x0D, 0x0B, 0x0C, 0x0E:
				out = append(out, '\n')
			case 0x07:
				// A cell ends in one mark, a row in a second one.
				if i+1 < len(units) && units[i+1] == 0x07 {
					out = append(out, '\n')
					i++
				} else {
					out = append(out, '\t')
				}
			case 0x1E:
				out = append(out, '-')
			case 0x01, 0x02, 0x03, 0x04, 0x05, 0x08, 0x1F:
			default:
				out = append(out, unit)
			}
		}
	}
	return string(utf16.Decode(out))
}
