package knowledgebases

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func TestSheetText(t *testing.T) {
	tests := []struct {
		name string
		rows [][]string
		want string
	}{
		{
			name: "every row names its columns",
			rows: [][]string{{"Product", "Price"}, {"Tea", "120"}, {"Coffee", ""}},
			want: "Sheet: S\nProduct: Tea; Price: 120\nProduct: Coffee",
		},
		{
			name: "a title row above the header stays a line",
			rows: [][]string{{"Price list 2026"}, {}, {"Item", "Cost"}, {"Cut", "300 Tk"}},
			want: "Sheet: S\nPrice list 2026\nItem: Cut; Cost: 300 Tk",
		},
		{
			name: "one column is a plain list",
			rows: [][]string{{"Dhaka"}, {"Chittagong"}},
			want: "Sheet: S\nDhaka\nChittagong",
		},
		{
			name: "a header alone is kept",
			rows: [][]string{{"Name", "Phone"}},
			want: "Sheet: S\nName; Phone",
		},
		{
			name: "a value under no header keeps its value",
			rows: [][]string{{"A", "", "C"}, {"1", "2", "3"}},
			want: "Sheet: S\nA: 1; 2; C: 3",
		},
		{
			name: "line breaks in a cell are spaces",
			rows: [][]string{{"Q", "A"}, {"Hours?", "9 to 5\nevery day"}},
			want: "Sheet: S\nQ: Hours?; A: 9 to 5 every day",
		},
		{name: "empty", rows: [][]string{{"", " "}}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sheetText("S", tt.rows); got != tt.want {
				t.Errorf("sheetText = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractTextXLSX(t *testing.T) {
	book := excelize.NewFile()
	book.SetSheetRow("Sheet1", "A1", &[]any{"Product", "Price", "Launched"})
	// 46096 is 2026-03-15 as Excel counts days, shown in its default date format.
	book.SetSheetRow("Sheet1", "A2", &[]any{"আমাদের চা", 80.5, 46096})
	style, _ := book.NewStyle(&excelize.Style{NumFmt: 14})
	book.SetCellStyle("Sheet1", "C2", "C2", style)
	book.NewSheet("Hours")
	book.SetSheetRow("Hours", "A1", &[]any{"Day", "Open"})
	book.SetSheetRow("Hours", "A2", &[]any{"Friday", "Closed"})
	var buf bytes.Buffer
	if err := book.Write(&buf); err != nil {
		t.Fatal(err)
	}

	text, err := ExtractText("prices.xlsx", buf.Bytes())
	if err != nil {
		t.Fatalf("ExtractText: %v", err)
	}
	want := "Sheet: Sheet1\nProduct: আমাদের চা; Price: 80.5; Launched: 2026-03-15\n\nSheet: Hours\nDay: Friday; Open: Closed"
	if text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
}

func TestExtractTextUnreadableSpreadsheets(t *testing.T) {
	for _, name := range []string{"a.xlsx", "a.xls"} {
		if _, err := ExtractText(name, []byte("not a workbook")); !errors.Is(err, ErrUnsupportedFileType) {
			t.Errorf("%s: error = %v, want ErrUnsupportedFileType", name, err)
		}
	}
}

// buildZip writes the given parts into a zip archive.
func buildZip(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	for name, content := range parts {
		w, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(content))
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func slideXML(shapes ...string) string {
	return `<p:sld xmlns:p="p" xmlns:a="a"><p:cSld><p:spTree>` + strings.Join(shapes, "") + `</p:spTree></p:cSld></p:sld>`
}

func shapeXML(placeholder string, paragraphs ...string) string {
	ph := ""
	if placeholder != "" {
		ph = `<p:nvSpPr><p:nvPr><p:ph type="` + placeholder + `"/></p:nvPr></p:nvSpPr>`
	}
	return `<p:sp>` + ph + `<p:txBody>` + strings.Join(paragraphs, "") + `</p:txBody></p:sp>`
}

func TestExtractTextPPTX(t *testing.T) {
	rels := `<Relationships>` +
		`<Relationship Id="rId2" Type="http://x/slide" Target="slides/slide1.xml"/>` +
		`<Relationship Id="rId3" Type="http://x/slide" Target="slides/slide2.xml"/>` +
		`</Relationships>`
	data := buildZip(t, map[string]string{
		"ppt/presentation.xml":            `<p:presentation><p:sldIdLst><p:sldId id="256" r:id="rId3"/><p:sldId id="257" r:id="rId2"/></p:sldIdLst></p:presentation>`,
		"ppt/_rels/presentation.xml.rels": rels,
		// Listed second in the deck, so "Slide 2".
		"ppt/slides/slide1.xml": slideXML(
			shapeXML("title", `<a:p><a:r><a:t>Delivery</a:t></a:r></a:p>`),
			shapeXML("", `<a:p><a:r><a:t>Dhaka: 1 day</a:t></a:r><a:br/><a:r><a:t>Others: 3 days</a:t></a:r></a:p>`, `<a:p/>`),
			shapeXML("sldNum", `<a:p><a:r><a:t>7</a:t></a:r></a:p>`),
		),
		"ppt/slides/_rels/slide1.xml.rels": `<Relationships><Relationship Id="rId1" Type="http://x/notesSlide" Target="../notesSlides/notesSlide1.xml"/></Relationships>`,
		"ppt/notesSlides/notesSlide1.xml":  slideXML(shapeXML("body", `<a:p><a:r><a:t>Cash &amp; card</a:t></a:r></a:p>`)),
		"ppt/slides/slide2.xml":            slideXML(shapeXML("", `<a:p><a:r><a:t>Welcome</a:t></a:r></a:p>`)),
	})

	text, err := ExtractText("deck.pptx", data)
	if err != nil {
		t.Fatalf("ExtractText: %v", err)
	}
	want := "Slide 1\nWelcome\n\nSlide 2\nDelivery\nDhaka: 1 day\nOthers: 3 days\nNotes: Cash & card"
	if text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
}

func TestExtractTextPPTXWithoutSlides(t *testing.T) {
	_, err := ExtractText("deck.pptx", buildZip(t, map[string]string{"ppt/presentation.xml": "<p:presentation/>"}))
	if !errors.Is(err, ErrUnsupportedFileType) {
		t.Fatalf("error = %v, want ErrUnsupportedFileType", err)
	}
}

// A zip that would unpack past the limit is refused before anything is
// inflated.
func TestOpenZipRefusesBombs(t *testing.T) {
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	w, _ := archive.Create("ppt/slides/slide1.xml")
	chunk := bytes.Repeat([]byte{'a'}, 1<<20)
	for range maxUnzippedBytes>>20 + 1 {
		w.Write(chunk)
	}
	archive.Close()

	for _, name := range []string{"a.pptx", "a.docx", "a.xlsx"} {
		_, err := ExtractText(name, buf.Bytes())
		if !errors.Is(err, ErrUnsupportedFileType) || !strings.Contains(err.Error(), "unpacks to more than") {
			t.Errorf("%s: error = %v, want a refusal for its unpacked size", name, err)
		}
	}
}

func TestWordText(t *testing.T) {
	units := func(s string) []uint16 {
		out := make([]uint16, 0, len(s))
		for _, r := range s {
			out = append(out, uint16(r))
		}
		return out
	}
	// A hyperlink field (instructions dropped, result kept), a nested page
	// field with no result, a two-cell table row and a picture anchor.
	in := "Visit \x13HYPERLINK \"x\"\x14our site\x15.\r" +
		"Page \x13PAGE \x13NUMPAGES\x15\x15end\r" +
		"Plan\x07Price\x07\x07" +
		"\x01Done\x1eok\r"
	want := "Visit our site.\nPage end\nPlan\tPrice\nDone-ok\n"
	if got := wordText(units(in)); got != want {
		t.Errorf("wordText = %q, want %q", got, want)
	}
}

func TestExtractTextImage(t *testing.T) {
	t.Cleanup(func() { SetImageReader(nil) })

	SetImageReader(nil)
	if _, err := ExtractText("menu.png", []byte("x")); !errors.Is(err, ErrUnsupportedFileType) {
		t.Fatalf("without a reader: error = %v, want ErrUnsupportedFileType", err)
	}

	var gotType string
	SetImageReader(func(_ context.Context, data []byte, mimeType string) (string, error) {
		gotType = mimeType
		return "  Haircut: 300 Tk  \r\n", nil
	})
	text, err := ExtractText("Menu.JPG", []byte("x"))
	if err != nil || text != "Haircut: 300 Tk" || gotType != "image/jpeg" {
		t.Fatalf("text, err, type = %q, %v, %q", text, err, gotType)
	}

	SetImageReader(func(context.Context, []byte, string) (string, error) { return "", nil })
	if _, err := ExtractText("blank.webp", []byte("x")); !errors.Is(err, ErrNoExtractableText) {
		t.Fatalf("empty answer: error = %v, want ErrNoExtractableText", err)
	}

	SetImageReader(func(context.Context, []byte, string) (string, error) { return "", ErrImageReadFailed })
	if _, err := ExtractText("a.gif", []byte("x")); !errors.Is(err, ErrImageReadFailed) {
		t.Fatalf("upstream failure: error = %v, want ErrImageReadFailed", err)
	}
}
