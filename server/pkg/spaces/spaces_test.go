package spaces_test

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/spaces"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

// --- Pure Unit Tests (Chunker, Converter, Conflict/Path Helpers, RRF) ---

func TestChunkMarkdown_HeadingsAndPages(t *testing.T) {
	md := strings.Join([]string{
		"<!-- page: 1 -->",
		"# Architecture",
		"",
		"High level overview paragraph.",
		"",
		"## Storage",
		"",
		"PostgreSQL stores chunks and metadata.",
		"",
		"<!-- page: 2 -->",
		"### Object Store",
		"",
		"Originals and converted markdown live in S3.",
		"",
		"<!-- slide: 3 -->",
		"## Retrieval",
		"",
		"Hybrid search combines FTS and vector cosine similarity.",
	}, "\n")

	chunks, pageCount := spaces.ChunkMarkdown(md, "Design Doc")
	if pageCount != 3 {
		t.Fatalf("expected pageCount=3, got %d", pageCount)
	}
	if len(chunks) < 3 {
		t.Fatalf("expected at least 3 chunks (one per page), got %d", len(chunks))
	}

	if chunks[0].PageNumber == nil || *chunks[0].PageNumber != 1 {
		t.Fatalf("chunk 0 expected page 1, got %v", chunks[0].PageNumber)
	}
	if chunks[0].HeadingPath == "" || !strings.Contains(chunks[0].HeadingPath, "Architecture") {
		t.Fatalf("chunk 0 expected heading path with Architecture, got %q", chunks[0].HeadingPath)
	}

	var sawStorageObject, sawRetrieval bool
	for _, c := range chunks {
		if c.TokenCount <= 0 {
			t.Fatalf("chunk %d expected positive token_count", c.ChunkIndex)
		}
		if c.CharEnd < c.CharStart {
			t.Fatalf("chunk %d invalid char span %d..%d", c.ChunkIndex, c.CharStart, c.CharEnd)
		}
		if c.HeadingPath == "Architecture > Storage > Object Store" && c.PageNumber != nil && *c.PageNumber == 2 {
			sawStorageObject = true
		}
		if c.HeadingPath == "Architecture > Retrieval" && c.PageNumber != nil && *c.PageNumber == 3 {
			sawRetrieval = true
		}
	}
	if !sawStorageObject {
		t.Fatalf("expected chunk with heading 'Architecture > Storage > Object Store' on page 2; got %+v", chunks)
	}
	if !sawRetrieval {
		t.Fatalf("expected chunk with heading 'Architecture > Retrieval' on page 3; got %+v", chunks)
	}

	// Test form-feed and sheet markers too.
	ffMD := "First page content.\fSecond page content.\n<!-- sheet: Financials -->\nRevenue row."
	ffChunks, ffPages := spaces.ChunkMarkdown(ffMD, "")
	if ffPages != 3 {
		t.Fatalf("expected 3 pages for form-feed + sheet, got %d", ffPages)
	}
	if len(ffChunks) < 2 {
		t.Fatalf("expected multiple chunks for form-feed + sheet, got %d", len(ffChunks))
	}
}

func TestChunkMarkdown_OversizeCodeTableAndProse(t *testing.T) {
	// 1. Oversize Markdown table must repeat header + separator on every split chunk.
	var tbl strings.Builder
	tbl.WriteString("# Inventory\n\n| ID | Name | Notes |\n| --- | --- | --- |\n")
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&tbl, "| %03d | Item %d | Detailed description for inventory item number %d with extra padding text |\n", i, i, i)
	}
	tblChunks, _ := spaces.ChunkMarkdown(tbl.String(), "Inventory")
	if len(tblChunks) < 2 {
		t.Fatalf("expected oversize table to split into >=2 chunks, got %d", len(tblChunks))
	}
	for i, c := range tblChunks {
		if !strings.Contains(c.Content, "| ID | Name | Notes |") {
			t.Fatalf("table chunk %d missing repeated header: %s", i, c.Content[:min(120, len(c.Content))])
		}
	}

	// 2. Oversize fenced code block must close and reopen fences cleanly.
	var code strings.Builder
	code.WriteString("# Code\n\n```go\n")
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&code, "func helper_%03d(x int) int { return x + %d } // padding comment for code block\n", i, i)
	}
	code.WriteString("```\n")
	codeChunks, _ := spaces.ChunkMarkdown(code.String(), "Code")
	if len(codeChunks) < 2 {
		t.Fatalf("expected oversize code block to split into >=2 chunks, got %d", len(codeChunks))
	}
	for i, c := range codeChunks {
		if !strings.Contains(c.Content, "```go") || !strings.HasSuffix(strings.TrimSpace(c.Content), "```") {
			t.Fatalf("code chunk %d missing balanced fence: %q", i, c.Content)
		}
	}

	// 3. Oversize prose must split cleanly and include overlap in subsequent chunks.
	sentence := "Distributed consensus protocols ensure deterministic state replication across nodes. "
	prose := "# Consensus\n\n" + strings.Repeat(sentence, 60)
	proseChunks, _ := spaces.ChunkMarkdown(prose, "Consensus")
	if len(proseChunks) < 2 {
		t.Fatalf("expected oversize prose to split into >=2 chunks, got %d", len(proseChunks))
	}
	// Verify consecutive chunks share trailing overlap.
	tailWords := strings.Fields(proseChunks[0].Content)
	lastFew := strings.Join(tailWords[max(0, len(tailWords)-4):], " ")
	if !strings.Contains(proseChunks[1].Content, lastFew) {
		t.Fatalf("expected chunk 1 to contain trailing overlap %q from chunk 0", lastFew)
	}
}

func TestConverter_NativeFormats(t *testing.T) {
	conv := spaces.NewConverter("", nil)
	ctx := context.Background()

	// Markdown pass-through (strips UTF-8 BOM and normalizes CRLF).
	res, err := conv.Convert(ctx, "org", "u", "notes.md", "text/markdown", []byte("\xEF\xBB\xBF# Hello\r\nWorld\r\n"), "")
	if err != nil {
		t.Fatalf("md convert: %v", err)
	}
	if res.Markdown != "# Hello\nWorld\n" || res.Engine != "native" {
		t.Fatalf("unexpected md output: %+v", res)
	}

	// Code file with embedded triple backticks uses 4-backtick fence.
	codeSrc := "package main\n// ```example```\nfunc main() {}\n"
	res, err = conv.Convert(ctx, "org", "u", "main.go", "text/plain", []byte(codeSrc), "")
	if err != nil {
		t.Fatalf("go convert: %v", err)
	}
	if !strings.HasPrefix(res.Markdown, "````go\n") || !strings.HasSuffix(res.Markdown, "\n````\n") {
		t.Fatalf("expected 4-backtick go fence, got %q", res.Markdown)
	}

	// CSV -> Markdown table.
	csvData := "Name,Role,Score\nAlice,Engineer,98\nBob,\"Lead | Ops\",95\n"
	res, err = conv.Convert(ctx, "org", "u", "team.csv", "text/csv", []byte(csvData), "")
	if err != nil {
		t.Fatalf("csv convert: %v", err)
	}
	if !strings.Contains(res.Markdown, "| Name | Role | Score |") || !strings.Contains(res.Markdown, "Lead \\| Ops") {
		t.Fatalf("unexpected csv markdown:\n%s", res.Markdown)
	}

	// HTML -> Markdown (strips scripts/styles, keeps headings, links, lists, tables, pre/code).
	htmlDoc := `<!doctype html><html><head><title>Portal</title><style>body{color:red}</style></head>
<body><script>alert(1)</script>
<h1>Welcome</h1>
<p>Read the <a href="https://example.com/docs">API Guide</a> and run <code>guild init</code>.</p>
<ul><li>Alpha</li><li>Beta</li></ul>
<table><tr><th>Key</th><th>Val</th></tr><tr><td>Env</td><td>Dev</td></tr></table>
<pre><code>echo ok</code></pre>
</body></html>`
	res, err = conv.Convert(ctx, "org", "u", "page.html", "text/html", []byte(htmlDoc), "")
	if err != nil {
		t.Fatalf("html convert: %v", err)
	}
	for _, forbidden := range []string{"alert(1)", "color:red"} {
		if strings.Contains(res.Markdown, forbidden) {
			t.Fatalf("html output leaked %q:\n%s", forbidden, res.Markdown)
		}
	}
	for _, want := range []string{"# Welcome", "[API Guide](https://example.com/docs)", "`guild init`", "- Alpha", "| Key | Val |", "| Env | Dev |", "```"} {
		if !strings.Contains(res.Markdown, want) {
			t.Fatalf("html output missing %q:\n%s", want, res.Markdown)
		}
	}
}

func TestConverter_SyntheticOfficeAndPDF(t *testing.T) {
	conv := spaces.NewConverter("", nil)
	ctx := context.Background()

	// 1. Synthetic DOCX.
	docxBytes := makeZipBytes(t, map[string]string{
		"word/document.xml": `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Quarterly Report</w:t></w:r></w:p>
    <w:p><w:r><w:t>Revenue grew 24% year over year.</w:t></w:r></w:p>
    <w:tbl>
      <w:tr><w:tc><w:p><w:r><w:t>Quarter</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>ARR</w:t></w:r></w:p></w:tc></w:tr>
      <w:tr><w:tc><w:p><w:r><w:t>Q1</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>$4.2M</w:t></w:r></w:p></w:tc></w:tr>
    </w:tbl>
  </w:body>
</w:document>`,
	})
	res, err := conv.Convert(ctx, "org", "u", "report.docx", "", docxBytes, "")
	if err != nil {
		t.Fatalf("docx convert: %v", err)
	}
	for _, want := range []string{"# Quarterly Report", "Revenue grew 24% year over year.", "| Quarter | ARR |", "| Q1 | $4.2M |"} {
		if !strings.Contains(res.Markdown, want) {
			t.Fatalf("docx output missing %q:\n%s", want, res.Markdown)
		}
	}

	// 2. Synthetic PPTX (tests slide numeric sorting: slide2 before slide10).
	pptxBytes := makeZipBytes(t, map[string]string{
		"ppt/slides/slide1.xml": `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <p:cSld><p:spTree>
    <p:sp><p:nvSpPr><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr><p:txBody><a:p><a:r><a:t>Kickoff</a:t></a:r></a:p></p:txBody></p:sp>
    <p:sp><p:txBody><a:p><a:r><a:t>Roadmap goals</a:t></a:r></a:p></p:txBody></p:sp>
  </p:spTree></p:cSld></p:sld>`,
		"ppt/slides/slide10.xml": `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Final slide</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
		"ppt/slides/slide2.xml": `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Second slide</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
	})
	res, err = conv.Convert(ctx, "org", "u", "deck.pptx", "", pptxBytes, "")
	if err != nil {
		t.Fatalf("pptx convert: %v", err)
	}
	if res.PageCount != 3 {
		t.Fatalf("expected 3 slides, got %d", res.PageCount)
	}
	idx2 := strings.Index(res.Markdown, "Second slide")
	idx10 := strings.Index(res.Markdown, "Final slide")
	if idx2 < 0 || idx10 < 0 || idx2 >= idx10 {
		t.Fatalf("expected slide2 before slide10 in:\n%s", res.Markdown)
	}
	if !strings.Contains(res.Markdown, "## Kickoff") || !strings.Contains(res.Markdown, "<!-- page: 1 -->") {
		t.Fatalf("unexpected pptx output:\n%s", res.Markdown)
	}

	// 3. Synthetic XLSX.
	xlsxBytes := makeZipBytes(t, map[string]string{
		"xl/workbook.xml":      `<workbook><sheets><sheet name="Summary" sheetId="1"/></sheets></workbook>`,
		"xl/sharedStrings.xml": `<sst><si><t>Metric</t></si><si><t>Value</t></si><si><t>Uptime</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData>
  <row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row>
  <row r="2"><c r="A2" t="s"><v>2</v></c><c r="B2"><v>99.95</v></c></row>
</sheetData></worksheet>`,
	})
	res, err = conv.Convert(ctx, "org", "u", "metrics.xlsx", "", xlsxBytes, "")
	if err != nil {
		t.Fatalf("xlsx convert: %v", err)
	}
	if res.PageCount != 1 {
		t.Fatalf("expected 1 sheet page, got %d", res.PageCount)
	}
	for _, want := range []string{"<!-- page: 1 -->", "## Summary", "| Metric | Value |", "| Uptime | 99.95 |"} {
		if !strings.Contains(res.Markdown, want) {
			t.Fatalf("xlsx output missing %q:\n%s", want, res.Markdown)
		}
	}

	// 4. Synthetic PDF (zlib-compressed text stream).
	var zbuf bytes.Buffer
	zw := zlib.NewWriter(&zbuf)
	_, _ = zw.Write([]byte("BT /F1 12 Tf (Hello Guild RAG PDF) Tj ET"))
	_ = zw.Close()
	pdfBytes := append([]byte("%PDF-1.4\n1 0 obj\n<< /Filter /FlateDecode >>\nstream\n"), zbuf.Bytes()...)
	pdfBytes = append(pdfBytes, []byte("\nendstream\nendobj\n%%EOF")...)
	res, err = conv.Convert(ctx, "org", "u", "doc.pdf", "application/pdf", pdfBytes, "")
	if err != nil {
		t.Fatalf("pdf convert: %v", err)
	}
	if !strings.Contains(res.Markdown, "Hello Guild RAG PDF") || res.PageCount != 1 {
		t.Fatalf("unexpected pdf output: %+v", res)
	}

	// Scanned/empty PDF without Docling returns actionable error.
	if _, err := conv.Convert(ctx, "org", "u", "scan.pdf", "application/pdf", []byte("%PDF-1.4\n%%EOF"), ""); err == nil || !strings.Contains(err.Error(), "Docling") {
		t.Fatalf("expected actionable Docling error for scanned PDF, got %v", err)
	}
}

func TestConverter_DoclingMockServerAndVision(t *testing.T) {
	var seenFields map[string]string
	var seenFormats []string
	var seenFilename string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/convert/file" || r.Method != http.MethodPost {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		seenFormats = append([]string(nil), r.MultipartForm.Value["to_formats"]...)
		seenFields = map[string]string{
			"do_ocr":                    r.FormValue("do_ocr"),
			"do_table_structure":        r.FormValue("do_table_structure"),
			"table_mode":                r.FormValue("table_mode"),
			"md_page_break_placeholder": r.FormValue("md_page_break_placeholder"),
		}
		if fh := r.MultipartForm.File["files"]; len(fh) > 0 {
			seenFilename = fh[0].Filename
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"document": map[string]any{
				"md_content": "# Page One\nAlpha<!-- page_break --># Page Two\nBeta<!-- page_break --># Page Three\nGamma",
			},
		})
	}))
	defer srv.Close()

	captioner := func(_ context.Context, _, _, route, ct string, _ []byte) (string, error) {
		return fmt.Sprintf("Architecture diagram (%s via %s)", ct, route), nil
	}
	conv := spaces.NewConverter(srv.URL, captioner)
	ctx := context.Background()

	res, err := conv.Convert(ctx, "org", "u", "spec.pdf", "application/pdf", []byte("%PDF-1.7"), "")
	if err != nil {
		t.Fatalf("docling convert: %v", err)
	}
	if res.Engine != "docling" || res.PageCount != 3 {
		t.Fatalf("unexpected docling result: %+v", res)
	}
	if seenFilename != "spec.pdf" || len(seenFormats) != 2 || seenFormats[0] != "md" || seenFormats[1] != "json" ||
		seenFields["do_ocr"] != "true" || seenFields["do_table_structure"] != "true" ||
		seenFields["table_mode"] != "fast" || seenFields["md_page_break_placeholder"] != "<!-- page_break -->" {
		t.Fatalf("unexpected docling multipart fields: file=%q formats=%v fields=%+v", seenFilename, seenFormats, seenFields)
	}
	for _, marker := range []string{"<!-- page: 1 -->", "<!-- page: 2 -->", "<!-- page: 3 -->"} {
		if !strings.Contains(res.Markdown, marker) {
			t.Fatalf("expected %q in:\n%s", marker, res.Markdown)
		}
	}

	// Image with BOTH Docling OCR + VisionCaptioner combines both sections.
	imgRes, err := conv.Convert(ctx, "org", "u", "diagram.png", "image/png", []byte{0x89, 'P', 'N', 'G'}, "vision-default")
	if err != nil {
		t.Fatalf("image convert: %v", err)
	}
	if imgRes.Engine != "docling+vision" {
		t.Fatalf("expected docling+vision engine, got %q", imgRes.Engine)
	}
	if !strings.Contains(imgRes.Markdown, "Visual Description") || !strings.Contains(imgRes.Markdown, "Extracted Text (OCR)") {
		t.Fatalf("expected combined image markdown, got:\n%s", imgRes.Markdown)
	}
}

func TestConverter_DoclingJSONBBoxesAutoOCRAndFigureCaptioning(t *testing.T) {
	ctx := context.Background()

	tinyIcon := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 512))
	largeChart := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x89}, 6000))

	var mu sync.Mutex
	var doOCRHistory []string
	var sawImageExportMode string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		doOCR := r.FormValue("do_ocr")
		imgMode := r.FormValue("image_export_mode")
		filename := ""
		if fh := r.MultipartForm.File["files"]; len(fh) > 0 {
			filename = fh[0].Filename
		}
		mu.Lock()
		doOCRHistory = append(doOCRHistory, doOCR)
		if imgMode != "" {
			sawImageExportMode = imgMode
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")

		// Case 1: scanned.pdf returns almost empty text when do_ocr=false, full text when do_ocr=true.
		if filename == "scanned.pdf" {
			if doOCR == "false" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "success",
					"document": map[string]any{
						"md_content": "<!-- image --><!-- page_break --><!-- image -->",
						"json_content": map[string]any{
							"pages": map[string]any{
								"1": map[string]any{"page_no": 1, "size": map[string]any{"width": 600.0, "height": 800.0}},
								"2": map[string]any{"page_no": 2, "size": map[string]any{"width": 600.0, "height": 800.0}},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"document": map[string]any{
					"md_content": "# Scanned Contract\n" + strings.Repeat("Executed agreement clause with terms and signatures. ", 4) + "<!-- page_break -->Appendix signature block.",
					"json_content": map[string]any{
						"pages": map[string]any{
							"1": map[string]any{"page_no": 1, "size": map[string]any{"width": 600.0, "height": 800.0}},
							"2": map[string]any{"page_no": 2, "size": map[string]any{"width": 600.0, "height": 800.0}},
						},
						"texts": []any{
							map[string]any{
								"text": "Scanned Contract",
								"prov": []any{
									map[string]any{
										"page_no": 1,
										"bbox": map[string]any{
											"l": 60.0, "t": 720.0, "r": 300.0, "b": 640.0, "coord_origin": "BOTTOMLEFT",
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}

		// Case 2: native-rich.pdf has dense text + BOTTOMLEFT bboxes + 2 embedded pictures (1 tiny icon, 1 real chart).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"document": map[string]any{
				"md_content": "# System Overview\n" +
					strings.Repeat("The distributed storage engine replicates write-ahead logs across three availability zones. ", 3) +
					"\n<!-- image -->\n<!-- page_break -->## Latency Benchmarks\n" +
					strings.Repeat("P99 query latency remains under 18 milliseconds at 10,000 queries per second. ", 3) +
					"\n<!-- image -->\n",
				"json_content": map[string]any{
					"pages": map[string]any{
						"1": map[string]any{"page_no": 1, "size": map[string]any{"width": 600.0, "height": 800.0}},
						"2": map[string]any{"page_no": 2, "size": map[string]any{"width": 600.0, "height": 800.0}},
					},
					"texts": []any{
						map[string]any{
							"text": "The distributed storage engine replicates write-ahead logs across three availability zones.",
							"prov": []any{
								map[string]any{
									"page_no": 1,
									"bbox": map[string]any{
										"l": 60.0, "t": 720.0, "r": 540.0, "b": 640.0, "coord_origin": "BOTTOMLEFT",
									},
								},
							},
						},
					},
					"pictures": []any{
						map[string]any{
							"prov":  []any{map[string]any{"page_no": 1}},
							"image": map[string]any{"uri": "data:image/png;base64," + tinyIcon},
						},
						map[string]any{
							"prov":  []any{map[string]any{"page_no": 2}},
							"image": map[string]any{"uri": "data:image/png;base64," + largeChart},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	captionCalls := 0
	captioner := func(_ context.Context, _, _, route, ct string, data []byte) (string, error) {
		captionCalls++
		return fmt.Sprintf("Bar chart showing p99 latency drop (%s, %d bytes via %s)", ct, len(data), route), nil
	}
	conv := spaces.NewConverter(srv.URL, captioner)

	// 1. Auto OCR on scanned PDF must try do_ocr=false then automatically retry with do_ocr=true.
	scannedRes, err := conv.ConvertWithOptions(ctx, "org", "u", "scanned.pdf", "application/pdf", []byte("%PDF-1.7"), spaces.ConvertOptions{
		OCRMode: spaces.OCRModeAuto,
	})
	if err != nil {
		t.Fatalf("scanned convert: %v", err)
	}
	if len(doOCRHistory) != 2 || doOCRHistory[0] != "false" || doOCRHistory[1] != "true" {
		t.Fatalf("expected auto OCR sequence [false, true], got %v", doOCRHistory)
	}
	if !strings.Contains(scannedRes.Markdown, "Scanned Contract") || scannedRes.PageCount != 2 {
		t.Fatalf("unexpected scanned OCR result: %+v", scannedRes)
	}
	if len(scannedRes.TextSpans) != 1 {
		t.Fatalf("expected 1 text span, got %d", len(scannedRes.TextSpans))
	}
	// BOTTOMLEFT (l=60, t=720, r=300, b=640) on 600x800 -> top-left normalized (l=0.1, t=0.1, r=0.5, b=0.2).
	bb := scannedRes.TextSpans[0].BBox
	if math.Abs(bb.L-0.1) > 1e-6 || math.Abs(bb.T-0.1) > 1e-6 || math.Abs(bb.R-0.5) > 1e-6 || math.Abs(bb.B-0.2) > 1e-6 {
		t.Fatalf("unexpected normalized BOTTOMLEFT bbox: %+v", bb)
	}

	// 2. Auto OCR on text-rich PDF with CaptionEmbeddedImages=true: single call (no OCR retry),
	// image_export_mode=embedded, tiny icon skipped, large chart captioned replacing only the 2nd <!-- image -->.
	doOCRHistory = nil
	richRes, err := conv.ConvertWithOptions(ctx, "org", "u", "native-rich.pdf", "application/pdf", []byte("%PDF-1.7"), spaces.ConvertOptions{
		VisionRoute:           "vision-default",
		OCRMode:               spaces.OCRModeAuto,
		CaptionEmbeddedImages: true,
	})
	if err != nil {
		t.Fatalf("rich convert: %v", err)
	}
	if len(doOCRHistory) != 1 || doOCRHistory[0] != "false" {
		t.Fatalf("expected single non-OCR call for text-rich PDF, got %v", doOCRHistory)
	}
	if sawImageExportMode != "embedded" {
		t.Fatalf("expected image_export_mode=embedded, got %q", sawImageExportMode)
	}
	if captionCalls != 1 {
		t.Fatalf("expected exactly 1 figure captioned (skipping tiny icon), got %d", captionCalls)
	}
	if richRes.Engine != "docling+vision" {
		t.Fatalf("expected docling+vision engine, got %q", richRes.Engine)
	}
	if !strings.Contains(richRes.Markdown, "> **[Figure (p. 2)]**: Bar chart showing p99 latency drop") {
		t.Fatalf("expected captioned figure in markdown:\n%s", richRes.Markdown)
	}
	// First <!-- image --> (tiny icon) remains intact while second was replaced.
	if strings.Count(richRes.Markdown, "<!-- image -->") != 1 {
		t.Fatalf("expected 1 uncaptioned tiny icon placeholder remaining, got:\n%s", richRes.Markdown)
	}

	// 3. OCRModeOff never retries even on scanned PDF.
	doOCRHistory = nil
	_, err = conv.ConvertWithOptions(ctx, "org", "u", "scanned.pdf", "application/pdf", []byte("%PDF-1.7"), spaces.ConvertOptions{
		OCRMode: spaces.OCRModeOff,
	})
	if err != nil {
		t.Fatalf("ocr_mode=off convert: %v", err)
	}
	if len(doOCRHistory) != 1 || doOCRHistory[0] != "false" {
		t.Fatalf("expected single do_ocr=false call when ocr_mode=off, got %v", doOCRHistory)
	}
}

func TestChunkMarkdownHierarchical_ParentChildAndBBoxes(t *testing.T) {
	paraA := strings.Repeat("Consensus replication guarantees linearizable reads across all Raft followers in the cluster. ", 18)
	paraB := strings.Repeat("Snapshot compaction truncates old write-ahead log segments once committed state is persisted to object storage. ", 18)
	md := strings.Join([]string{
		"<!-- page: 1 -->",
		"# Replication",
		"",
		paraA,
		"",
		paraB,
		"",
		"# Observability",
		"",
		"Prometheus scrapes metrics from every storage node every fifteen seconds.",
	}, "\n")

	spans := []spaces.TextSpanBBox{
		{
			Text: "Consensus replication guarantees linearizable reads across all Raft followers in the cluster.",
			Page: 1,
			BBox: spaces.ChunkBBox{Page: 1, L: 0.10, T: 0.15, R: 0.90, B: 0.19},
		},
		{
			// Immediately below the first span -> should merge cleanly into one highlight rectangle.
			Text: "Consensus replication guarantees linearizable reads",
			Page: 1,
			BBox: spaces.ChunkBBox{Page: 1, L: 0.10, T: 0.195, R: 0.88, B: 0.23},
		},
		{
			Text: "Prometheus scrapes metrics from every storage node every fifteen seconds.",
			Page: 2,
			BBox: spaces.ChunkBBox{Page: 2, L: 0.12, T: 0.40, R: 0.85, B: 0.45},
		},
	}

	chunks, pageCount := spaces.ChunkMarkdownHierarchical(md, "Storage Spec", spans)
	if len(chunks) < 3 {
		t.Fatalf("expected >= 3 hierarchical child chunks, got %d", len(chunks))
	}
	if pageCount < 1 {
		t.Fatalf("expected pageCount >= 1, got %d", pageCount)
	}

	// Verify two distinct parent sections (Replication = parent 0, Observability = parent 1).
	parentIndices := make(map[int]string)
	for _, c := range chunks {
		if c.ParentIndex < 0 {
			t.Fatalf("chunk %d expected non-negative parent_index, got %d", c.ChunkIndex, c.ParentIndex)
		}
		if strings.TrimSpace(c.ParentContent) == "" {
			t.Fatalf("chunk %d expected non-empty parent_content", c.ChunkIndex)
		}
		if len(c.ParentContent) > 8000 {
			t.Fatalf("chunk %d parent_content exceeded 8000 chars: %d", c.ChunkIndex, len(c.ParentContent))
		}
		parentIndices[c.ParentIndex] = c.ParentContent
	}
	if len(parentIndices) < 2 {
		t.Fatalf("expected >= 2 parent sections, got %d", len(parentIndices))
	}
	// First chunk should have merged the two vertically adjacent page-1 bboxes into 1 clean rectangle.
	if len(chunks[0].BBoxes) != 1 {
		t.Fatalf("expected 1 merged bbox on chunk 0, got %+v", chunks[0].BBoxes)
	}
	if chunks[0].BBoxes[0].Page != 1 || chunks[0].BBoxes[0].T >= chunks[0].BBoxes[0].B {
		t.Fatalf("invalid merged bbox on chunk 0: %+v", chunks[0].BBoxes[0])
	}

	// Verify PageNumber backfill when markdown has NO explicit page markers.
	noPageMD := "Prometheus scrapes metrics from every storage node every fifteen seconds."
	noPageChunks, detectedPages := spaces.ChunkMarkdownHierarchical(noPageMD, "Metrics", spans)
	if len(noPageChunks) != 1 || noPageChunks[0].PageNumber == nil || *noPageChunks[0].PageNumber != 2 {
		t.Fatalf("expected PageNumber=2 backfilled from text spans, got %+v", noPageChunks)
	}
	if detectedPages != 2 {
		t.Fatalf("expected detectedPages=2 after backfill, got %d", detectedPages)
	}
	if len(noPageChunks[0].BBoxes) != 1 || noPageChunks[0].BBoxes[0].Page != 2 {
		t.Fatalf("expected page 2 bbox attached, got %+v", noPageChunks[0].BBoxes)
	}
}

func TestAttachBBoxesToChunks_MultiPageSpanAndMidParagraphSplit(t *testing.T) {
	// Case 1: A paragraph starts near the bottom of page 1 (shorter tail) and continues
	// onto page 2 (longer body), joined in Markdown with no explicit page marker.
	page1Full := "Earlier opening sentence on page one that precedes the chunk boundary. " +
		"Distributed consensus protocols rely on quorum replication across failure domains"
	page2Full := "so that committed writes remain durable even when an entire availability zone becomes unreachable " +
		"during scheduled maintenance or unexpected hardware faults in production clusters."
	distantNoise := "Distributed consensus protocols" // short phrase on distant page 9 should NOT be included.

	spans := []spaces.TextSpanBBox{
		{
			Text: page1Full,
			Page: 1,
			BBox: spaces.ChunkBBox{Page: 1, L: 0.10, T: 0.82, R: 0.90, B: 0.92},
		},
		{
			Text: page2Full,
			Page: 2,
			BBox: spaces.ChunkBBox{Page: 2, L: 0.10, T: 0.08, R: 0.90, B: 0.22},
		},
		{
			Text: distantNoise,
			Page: 9,
			BBox: spaces.ChunkBBox{Page: 9, L: 0.10, T: 0.50, R: 0.40, B: 0.54},
		},
	}

	// Chunk begins mid-paragraph at the end of page 1 and continues onto page 2.
	crossPageMD := "Distributed consensus protocols rely on quorum replication across failure domains " + page2Full
	chunks, pageCount := spaces.ChunkMarkdownHierarchical(crossPageMD, "Architecture", spans)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
	if chunks[0].PageNumber == nil || *chunks[0].PageNumber != 1 {
		t.Fatalf("expected PageNumber=1 (first page of multi-page chunk), got %v", chunks[0].PageNumber)
	}
	if pageCount != 2 {
		t.Fatalf("expected pageCount=2 covering both matched pages, got %d", pageCount)
	}

	pages := make(map[int]bool)
	for _, b := range chunks[0].BBoxes {
		pages[b.Page] = true
	}
	if !pages[1] || !pages[2] {
		t.Fatalf("expected bboxes on both page 1 and page 2, got %+v", chunks[0].BBoxes)
	}
	if pages[9] {
		t.Fatalf("expected distant page 9 noise to be excluded, got %+v", chunks[0].BBoxes)
	}
}

func TestChunkMarkdown_StripsHTMLTagsAndPreservesCode(t *testing.T) {
	md := strings.Join([]string{
		"# Release Notes",
		"",
		"<!-- image -->",
		"Use <b>hybrid</b> search with <span class=\"note\">pgvector</span> and `List<String>` generics.<br/>Next line.",
		"",
		"```go",
		"func Map[T any](items []T) []T { return items }",
		"```",
	}, "\n")

	chunks, _ := spaces.ChunkMarkdown(md, "Release Notes")
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
	got := chunks[0].Content
	if strings.Contains(got, "<b>") || strings.Contains(got, "<span") || strings.Contains(got, "<!-- image -->") || strings.Contains(got, "<br") {
		t.Fatalf("expected HTML tags/comments stripped from indexed chunk content, got:\n%s", got)
	}
	if !strings.Contains(got, "Use hybrid search with pgvector") {
		t.Fatalf("expected prose text preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "`List<String>`") {
		t.Fatalf("expected inline code preserved, got:\n%s", got)
	}
}

func TestSplitRelativePathAndConflictRename(t *testing.T) {
	folders, leaf, err := spaces.SplitRelativePath("engineering/2026/rfc-01.pdf")
	if err != nil {
		t.Fatalf("SplitRelativePath: %v", err)
	}
	if len(folders) != 2 || folders[0] != "engineering" || folders[1] != "2026" || leaf != "rfc-01.pdf" {
		t.Fatalf("unexpected split: folders=%v leaf=%q", folders, leaf)
	}

	if _, _, err := spaces.SplitRelativePath("../secret/passwd"); err == nil {
		t.Fatal("expected traversal rejection for '..'")
	}

	taken := map[string]bool{
		"report.pdf":     true,
		"report (2).pdf": true,
	}
	renamed, err := spaces.ResolveRenameConflict("report.pdf", func(cand string) (bool, error) {
		return taken[cand], nil
	})
	if err != nil {
		t.Fatalf("ResolveRenameConflict: %v", err)
	}
	if renamed != "report (3).pdf" {
		t.Fatalf("expected 'report (3).pdf', got %q", renamed)
	}
}

func TestFuseRRF(t *testing.T) {
	fts := []spaces.SearchHit{
		{ChunkID: "c1", DocumentID: "d1", ChunkIndex: 0, Snippet: "fts snippet c1"},
		{ChunkID: "c2", DocumentID: "d1", ChunkIndex: 1, Snippet: "fts snippet c2"},
	}
	vec := []spaces.SearchHit{
		{ChunkID: "c2", DocumentID: "d1", ChunkIndex: 1, Snippet: "vec snippet c2"},
		{ChunkID: "c3", DocumentID: "d2", ChunkIndex: 0, Snippet: "vec snippet c3"},
	}

	hits := spaces.FuseRRF(fts, vec, 10)
	if len(hits) != 3 {
		t.Fatalf("expected 3 deduplicated hits, got %d", len(hits))
	}
	// c2 appears in both (rank 2 in FTS + rank 1 in vec) -> highest RRF score!
	if hits[0].ChunkID != "c2" || hits[0].MatchMode != "hybrid" {
		t.Fatalf("expected c2 hybrid first, got %+v", hits[0])
	}
	wantC2 := 1.0/62.0 + 1.0/61.0
	if math.Abs(hits[0].Score-wantC2) > 1e-9 {
		t.Fatalf("expected c2 score %.9f, got %.9f", wantC2, hits[0].Score)
	}
	if hits[0].Snippet != "fts snippet c2" {
		t.Fatalf("expected FTS headline snippet to be preserved, got %q", hits[0].Snippet)
	}
	// c1 (rank 1 FTS) and c3 (rank 2 vec) follow.
	if hits[1].ChunkID != "c1" || hits[1].MatchMode != "fts" {
		t.Fatalf("expected c1 fts second, got %+v", hits[1])
	}
	if hits[2].ChunkID != "c3" || hits[2].MatchMode != "vector" {
		t.Fatalf("expected c3 vector third, got %+v", hits[2])
	}
}

func TestFormatVectorLiteral(t *testing.T) {
	got := spaces.FormatVectorLiteral([]float32{0.5, -0.25, float32(math.NaN()), float32(math.Inf(1))})
	if got != "[0.5,-0.25,0,0]" {
		t.Fatalf("unexpected vector literal: %q", got)
	}
}

// --- Full PostgreSQL + S3 + NATS + HTTP Integration Test ---

type fakeEmbedder struct {
	mu    sync.Mutex
	calls int
}

func (f *fakeEmbedder) Embed(_ context.Context, _, _, _ string, inputs []string, dims int) ([][]float32, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if dims <= 0 {
		dims = 4
	}
	out := make([][]float32, len(inputs))
	for i, txt := range inputs {
		vec := make([]float32, dims)
		lower := strings.ToLower(txt)
		if strings.Contains(lower, "kubernetes") || strings.Contains(lower, "cluster") {
			vec[0] = 0.9
			vec[1] = 0.1
		} else if strings.Contains(lower, "payroll") || strings.Contains(lower, "benefits") {
			vec[0] = 0.1
			vec[1] = 0.9
		} else {
			vec[0] = 0.5
			vec[1] = 0.5
		}
		out[i] = vec
	}
	return out, nil
}

type syncDispatcher struct {
	svc *spaces.Service
}

func (d *syncDispatcher) DispatchIngest(ctx context.Context, job spaces.IngestJob) error {
	return d.svc.IngestVersion(ctx, job)
}

func (d *syncDispatcher) DispatchReindex(ctx context.Context, job spaces.ReindexJob) error {
	return d.svc.RunOrgReindex(ctx, job)
}

func TestSpaces_EndToEndStoreServiceHTTP(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	b, _ := bustest.Start(t)
	unbind := db.BindBus(pool, b)
	t.Cleanup(unbind)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}

	notifyCh := make(chan string, 64)
	unsub := nh.Subscribe(spaces.NotifyChannelSpaces, func(_, payload string) {
		select {
		case notifyCh <- payload:
		default:
		}
	})
	t.Cleanup(unsub)

	orgID, alice, bob, adminUser := seedLibraryUsers(t, pool)
	_ = orgID

	objects := s3.NewMemoryStore()
	store := spaces.NewStore(pool)
	embedder := &fakeEmbedder{}
	svc := spaces.NewService(store, objects, spaces.NewConverter("", nil)).
		WithEmbedder(embedder).
		WithJWTSecret("test-library-secret")
	svc.WithDispatcher(&syncDispatcher{svc: svc})

	var currentUserMu sync.RWMutex
	currentUser := alice
	setUser := func(u *auth.User) {
		currentUserMu.Lock()
		currentUser = u
		currentUserMu.Unlock()
	}
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			currentUserMu.RLock()
			u := currentUser
			currentUserMu.RUnlock()
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	requireAdmin := func(next http.Handler) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := auth.UserFromContext(r.Context())
			if u == nil || u.Role != "admin" {
				http.Error(w, `{"error":{"code":"forbidden","message":"admin required"}}`, http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		}))
	}

	mux := http.NewServeMux()
	spaces.NewHandler(svc, requireUser, requireAdmin).RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 0. Default creation_policy is "admins", so enable "members" for Alice's end-to-end member flow.
	setUser(adminUser)
	enableMembersResp := doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/org/spaces/settings", map[string]any{
		"creation_policy": spaces.CreationPolicyMembers,
	})
	if enableMembersResp.StatusCode != http.StatusOK {
		t.Fatalf("enable members creation_policy status=%d body=%s", enableMembersResp.StatusCode, readBody(t, enableMembersResp))
	}
	_ = enableMembersResp.Body.Close()
	// Drain settings_updated notification before checking library_created below.
	select {
	case <-notifyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for settings_updated notification")
	}

	// 1. Alice creates a private library via HTTP.
	setUser(alice)
	createResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":        "Engineering Handbook",
		"description": "Architecture specs and runbooks",
		"visibility":  "private",
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create library status=%d body=%s", createResp.StatusCode, readBody(t, createResp))
	}
	var lib spaces.SpaceSummary
	decodeBody(t, createResp, &lib)
	if lib.AccessLevel != "owner" || !lib.CanEdit || !lib.CanDelete {
		t.Fatalf("unexpected owner permissions: %+v", lib)
	}
	if lib.AgentWritable {
		t.Fatalf("expected agent_writable to default to false when omitted, got true")
	}

	// Verify guild_spaces notification fired.
	select {
	case payload := <-notifyCh:
		if !strings.Contains(payload, lib.ID) {
			t.Fatalf("unexpected notify payload: %s", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for guild_spaces notification")
	}

	// Verify agent_writable=true is persisted when explicitly requested at creation time.
	writableResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":           "Agent Scratchpad",
		"description":    "Writable by agents",
		"visibility":     "private",
		"agent_writable": true,
	})
	if writableResp.StatusCode != http.StatusCreated {
		t.Fatalf("create agent_writable space status=%d body=%s", writableResp.StatusCode, readBody(t, writableResp))
	}
	var writableSpace spaces.SpaceSummary
	decodeBody(t, writableResp, &writableSpace)
	if !writableSpace.AgentWritable {
		t.Fatalf("expected agent_writable=true to persist on create, got %+v", writableSpace)
	}
	// Drain the second space_created notification.
	select {
	case <-notifyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second space_created notification")
	}

	// 2. Bob cannot see Alice's private library.
	setUser(bob)
	bobListResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces", nil)
	var bobList struct {
		Spaces []spaces.SpaceSummary `json:"spaces"`
	}
	decodeBody(t, bobListResp, &bobList)
	if len(bobList.Spaces) != 0 {
		t.Fatalf("expected Bob to see 0 spaces, got %d", len(bobList.Spaces))
	}

	// 3. Alice creates folders + tests cycle detection.
	setUser(alice)
	f1Resp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/folders", map[string]any{"name": "Infra"})
	var f1 spaces.SpaceFolder
	decodeBody(t, f1Resp, &f1)

	f2Resp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/folders", map[string]any{"name": "K8s", "parent_id": f1.ID})
	var f2 spaces.SpaceFolder
	decodeBody(t, f2Resp, &f2)

	// Moving f1 inside its child f2 must fail with 400.
	cycleResp := doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+lib.ID+"/folders/"+f1.ID, map[string]any{"parent_id": f2.ID})
	if cycleResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on folder cycle, got %d body=%s", cycleResp.StatusCode, readBody(t, cycleResp))
	}
	_ = cycleResp.Body.Close()

	// 4. Alice uploads via multipart with relative_path (auto-creates nested folders) and conflict versioning.
	uploadDoc := func(filename, relPath, content, onConflict string) spaces.SpaceDocument {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", filename)
		_, _ = fw.Write([]byte(content))
		if relPath != "" {
			_ = mw.WriteField("relative_path", relPath)
		}
		if onConflict != "" {
			_ = mw.WriteField("on_conflict", onConflict)
		}
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("upload request: %v", err)
		}
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload status=%d body=%s", resp.StatusCode, readBody(t, resp))
		}
		var doc spaces.SpaceDocument
		decodeBody(t, resp, &doc)
		return doc
	}

	docV1 := uploadDoc("cluster.md", "runbooks/prod/cluster.md", "# Kubernetes Cluster\n\nRollout steps for production nodes.", "version")
	if docV1.CurrentVersionNum != 1 {
		t.Fatalf("expected v1, got %+v", docV1)
	}
	// Upload same relative_path with on_conflict=version -> same doc ID, v2!
	docV2 := uploadDoc("cluster.md", "runbooks/prod/cluster.md", "# Kubernetes Cluster\n\nUpdated rollout steps with canary verification.", "version")
	if docV2.ID != docV1.ID || docV2.CurrentVersionNum != 2 {
		t.Fatalf("expected v2 on same doc %s, got id=%s v=%d", docV1.ID, docV2.ID, docV2.CurrentVersionNum)
	}
	// Upload same relative_path with on_conflict=rename -> new doc "cluster (2).md"!
	docRenamed := uploadDoc("cluster.md", "runbooks/prod/cluster.md", "# Backup Cluster\n\nSecondary cluster notes.", "rename")
	if docRenamed.ID == docV1.ID || docRenamed.Filename != "cluster (2).md" {
		t.Fatalf("expected renamed copy 'cluster (2).md', got id=%s name=%q", docRenamed.ID, docRenamed.Filename)
	}

	// 5. Inline Markdown create + save content.
	mdResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/markdown", map[string]any{
		"title":     "Onboarding",
		"folder_id": f2.ID,
		"content":   "# Onboarding\n\nWelcome to the cluster team.",
	})
	var mdDoc spaces.SpaceDocument
	decodeBody(t, mdResp, &mdDoc)
	if mdDoc.Status != spaces.StatusReady || mdDoc.ChunkCount < 1 {
		t.Fatalf("expected inline markdown to be immediately ready with chunks, got %+v", mdDoc)
	}

	saveResp := doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+mdDoc.ID+"/content", map[string]any{
		"content": "# Onboarding\n\nUpdated onboarding guide with kubectl setup.",
		"note":    "Added kubectl section",
	})
	var mdDocV2 spaces.SpaceDocument
	decodeBody(t, saveResp, &mdDocV2)
	if mdDocV2.CurrentVersionNum != 2 || mdDocV2.Status != spaces.StatusReady {
		t.Fatalf("expected inline save v2 ready, got %+v", mdDocV2)
	}

	// 6. Search (Alice sees hits; Bob sees 0 until granted read access).
	searchResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "canary verification",
	})
	var aliceHits spaces.SearchResponse
	decodeBody(t, searchResp, &aliceHits)
	if len(aliceHits.Hits) == 0 || aliceHits.Hits[0].DocumentID != docV1.ID {
		t.Fatalf("expected Alice search to hit docV1 (%s), got %+v", docV1.ID, aliceHits)
	}

	// Folder-scoped search on parent folder f1 must find mdDoc inside child folder f2!
	folderSearchResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query":      "kubectl",
		"folder_ids": []string{f1.ID},
	})
	var folderHits spaces.SearchResponse
	decodeBody(t, folderSearchResp, &folderHits)
	if len(folderHits.Hits) == 0 || folderHits.Hits[0].DocumentID != mdDoc.ID {
		t.Fatalf("expected folder search on parent f1 to match child mdDoc, got %+v", folderHits)
	}

	// Bob searches before access -> 0 hits.
	setUser(bob)
	bobSearchResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "canary verification",
	})
	var bobHits spaces.SearchResponse
	decodeBody(t, bobSearchResp, &bobHits)
	if len(bobHits.Hits) != 0 {
		t.Fatalf("expected Bob to see 0 search hits before access grant, got %d", len(bobHits.Hits))
	}

	// Grant Bob read access directly in space_access -> Bob can search & read, but cannot edit.
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_access (space_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'read')`,
		lib.ID, bob.ID,
	); err != nil {
		t.Fatalf("grant bob read: %v", err)
	}
	bobSearchResp2 := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "canary verification",
	})
	decodeBody(t, bobSearchResp2, &bobHits)
	if len(bobHits.Hits) == 0 {
		t.Fatalf("expected Bob to find hit after read grant")
	}

	// Bob cannot upload into a read-only library.
	bobPatchResp := doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+lib.ID, map[string]any{"name": "Hijacked"})
	if bobPatchResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only Bob editing library, got %d", bobPatchResp.StatusCode)
	}
	_ = bobPatchResp.Body.Close()

	// 7. Signed preview token download works without session auth.
	tokResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/documents/"+docV1.ID+"/preview-token", nil)
	var tokBody struct {
		Token string `json:"token"`
	}
	decodeBody(t, tokResp, &tokBody)
	if tokBody.Token == "" {
		t.Fatal("expected non-empty preview token")
	}
	origResp, err := ts.Client().Get(ts.URL + "/api/v1/spaces/documents/" + docV1.ID + "/original?inline=1&token=" + tokBody.Token)
	if err != nil {
		t.Fatalf("preview download: %v", err)
	}
	origText := readBody(t, origResp)
	if origResp.StatusCode != http.StatusOK || !strings.Contains(origText, "canary verification") {
		t.Fatalf("unexpected original download status=%d body=%q", origResp.StatusCode, origText)
	}
	if origResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected nosniff header")
	}

	// 8. Admin settings + reindex endpoints.
	setUser(adminUser)
	putSettingsResp := doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/org/spaces/settings", map[string]any{
		"embedding_model_route": "embed-default",
		"embedding_dimensions":  4,
		"max_file_size_bytes":   10 * 1024 * 1024,
	})
	var st spaces.OrgSpaceSettings
	decodeBody(t, putSettingsResp, &st)
	if st.EmbeddingModelRoute != "embed-default" || st.EmbeddingDimensions != 4 {
		t.Fatalf("unexpected org settings: %+v", st)
	}

	reindexResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/org/spaces/reindex", map[string]any{})
	var reindexBody struct {
		Queued int `json:"queued"`
	}
	decodeBody(t, reindexResp, &reindexBody)
	if reindexBody.Queued < 3 {
		t.Fatalf("expected >=3 queued documents for reindex, got %d", reindexBody.Queued)
	}

	// 9. ReadDocumentMarkdown works for full and chunk-range reads.
	readRes, err := svc.ReadDocumentMarkdown(ctx, alice.OrgID, alice.ID, false, mdDoc.ID, nil, nil, 4000)
	if err != nil {
		t.Fatalf("ReadDocumentMarkdown: %v", err)
	}
	if !strings.Contains(readRes.Content, "kubectl setup") {
		t.Fatalf("unexpected read markdown content: %q", readRes.Content)
	}

	// 10. Restore v1 of docV1 -> creates v3 with v1 content, preserving document_id.
	setUser(alice)
	detailResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+docV1.ID, nil)
	var docDetail spaces.DocumentDetail
	decodeBody(t, detailResp, &docDetail)
	if len(docDetail.Versions) != 2 {
		t.Fatalf("expected 2 versions on docV1, got %d", len(docDetail.Versions))
	}
	var v1ID string
	for _, v := range docDetail.Versions {
		if v.VersionNum == 1 {
			v1ID = v.ID
		}
	}
	restoreResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+docV1.ID+"/versions/"+v1ID+"/restore", map[string]any{})
	var restored spaces.SpaceDocument
	decodeBody(t, restoreResp, &restored)
	if restored.CurrentVersionNum != 3 || restored.ID != docV1.ID {
		t.Fatalf("expected restored v3 on same doc, got %+v", restored)
	}

	// 11. Move mdDoc to library root with explicit "folder_id": null and rename title.
	moveResp := doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+mdDoc.ID, map[string]any{
		"title":     "Onboarding v2",
		"folder_id": nil,
	})
	var moved spaces.SpaceDocument
	decodeBody(t, moveResp, &moved)
	if moved.Title != "Onboarding v2" || moved.FolderID != nil {
		t.Fatalf("expected moved doc at root with new title, got %+v", moved)
	}

	// 12. Punctuation/code ILIKE fallback search (query with no FTS lexemes).
	codeDocResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/markdown", map[string]any{
		"title":   "Operators",
		"content": "Use `::` for type casting and `->` for JSON field extraction.",
	})
	var codeDoc spaces.SpaceDocument
	decodeBody(t, codeDocResp, &codeDoc)
	punctResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "::",
	})
	var punctHits spaces.SearchResponse
	decodeBody(t, punctResp, &punctHits)
	if len(punctHits.Hits) == 0 || punctHits.Hits[0].DocumentID != codeDoc.ID {
		t.Fatalf("expected punctuation fallback to hit codeDoc (%s), got %+v", codeDoc.ID, punctHits)
	}

	// 13. File size limit enforcement (set max_file_size_bytes = 64 -> larger upload returns 413).
	setUser(adminUser)
	smallLimitResp := doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/org/spaces/settings", map[string]any{
		"max_file_size_bytes": 64,
	})
	_ = smallLimitResp.Body.Close()

	setUser(alice)
	bigReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents?filename=big.txt", strings.NewReader(strings.Repeat("x", 128)))
	bigResp, err := ts.Client().Do(bigReq)
	if err != nil {
		t.Fatalf("big upload: %v", err)
	}
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized upload, got %d", bigResp.StatusCode)
	}
	_ = bigResp.Body.Close()

	// 14. Recursive folder delete & library delete succeed cleanly.
	delFolderResp := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+lib.ID+"/folders/"+f1.ID, nil)
	if delFolderResp.StatusCode != http.StatusOK {
		t.Fatalf("delete folder status=%d body=%s", delFolderResp.StatusCode, readBody(t, delFolderResp))
	}
	_ = delFolderResp.Body.Close()

	delLibResp := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+lib.ID, nil)
	if delLibResp.StatusCode != http.StatusOK {
		t.Fatalf("delete library status=%d body=%s", delLibResp.StatusCode, readBody(t, delLibResp))
	}
	_ = delLibResp.Body.Close()
}

func TestSpaces_CreationPolicy(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	_, alice, _, adminUser := seedLibraryUsers(t, pool)

	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	var currentUserMu sync.RWMutex
	currentUser := alice
	setUser := func(u *auth.User) {
		currentUserMu.Lock()
		currentUser = u
		currentUserMu.Unlock()
	}
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			currentUserMu.RLock()
			u := currentUser
			currentUserMu.RUnlock()
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	requireAdmin := func(next http.Handler) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := auth.UserFromContext(r.Context())
			if u == nil || u.Role != "admin" {
				http.Error(w, `{"error":{"code":"forbidden","message":"admin required"}}`, http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		}))
	}

	mux := http.NewServeMux()
	spaces.NewHandler(svc, requireUser, requireAdmin).RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Default creation_policy is "admins": non-admin gets can_create=false and 403 on POST /api/v1/spaces.
	setUser(alice)
	var pol spaces.SpacePolicy
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/policy", nil), &pol)
	if pol.CanCreate || pol.CreationPolicy != spaces.CreationPolicyAdmins {
		t.Fatalf("expected default member policy {can_create:false, creation_policy:admins}, got %+v", pol)
	}
	blockedResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":       "Blocked Member Library",
		"visibility": "private",
	})
	if blockedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin CreateSpace under default policy, got %d body=%s", blockedResp.StatusCode, readBody(t, blockedResp))
	}
	_ = blockedResp.Body.Close()

	// 2. Admin gets can_create=true and can create under default "admins" policy.
	setUser(adminUser)
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/policy", nil), &pol)
	if !pol.CanCreate || pol.CreationPolicy != spaces.CreationPolicyAdmins {
		t.Fatalf("expected default admin policy {can_create:true, creation_policy:admins}, got %+v", pol)
	}
	var adminSettings spaces.OrgSpaceSettings
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/org/spaces/settings", nil), &adminSettings)
	if adminSettings.CreationPolicy != spaces.CreationPolicyAdmins {
		t.Fatalf("expected default org settings creation_policy=admins, got %q", adminSettings.CreationPolicy)
	}
	adminCreateResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":       "Admin Library",
		"visibility": "org",
	})
	if adminCreateResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for admin CreateSpace, got %d body=%s", adminCreateResp.StatusCode, readBody(t, adminCreateResp))
	}
	_ = adminCreateResp.Body.Close()

	// 3. Invalid creation_policy is rejected with 400.
	badPolResp := doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/org/spaces/settings", map[string]any{
		"creation_policy": "everyone",
	})
	if badPolResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid creation_policy, got %d body=%s", badPolResp.StatusCode, readBody(t, badPolResp))
	}
	_ = badPolResp.Body.Close()

	// 4. Admin updates creation_policy to "members": non-admin gets can_create=true and CreateSpace succeeds.
	var updated spaces.OrgSpaceSettings
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/org/spaces/settings", map[string]any{
		"creation_policy": spaces.CreationPolicyMembers,
	}), &updated)
	if updated.CreationPolicy != spaces.CreationPolicyMembers {
		t.Fatalf("expected updated creation_policy=members, got %q", updated.CreationPolicy)
	}

	setUser(alice)
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/policy", nil), &pol)
	if !pol.CanCreate || pol.CreationPolicy != spaces.CreationPolicyMembers {
		t.Fatalf("expected member policy {can_create:true, creation_policy:members}, got %+v", pol)
	}
	memberCreateResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":       "Member Library",
		"visibility": "private",
	})
	if memberCreateResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for non-admin CreateSpace under members policy, got %d body=%s", memberCreateResp.StatusCode, readBody(t, memberCreateResp))
	}
	_ = memberCreateResp.Body.Close()

	// 5. Reverting creation_policy to "admins" blocks non-admin again.
	setUser(adminUser)
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/org/spaces/settings", map[string]any{
		"creation_policy": spaces.CreationPolicyAdmins,
	}), &updated)
	if updated.CreationPolicy != spaces.CreationPolicyAdmins {
		t.Fatalf("expected reverted creation_policy=admins, got %q", updated.CreationPolicy)
	}

	setUser(alice)
	blockedAgainResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":       "Blocked Again",
		"visibility": "private",
	})
	if blockedAgainResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 after reverting to admins policy, got %d", blockedAgainResp.StatusCode)
	}
	_ = blockedAgainResp.Body.Close()
}

type fakeReranker struct {
	mu    sync.Mutex
	calls int
	err   error
	score func(doc string, idx int) float64
}

func (f *fakeReranker) Rerank(_ context.Context, _, _, _, _ string, documents []string, _ int) ([]spaces.RerankResult, error) {
	f.mu.Lock()
	f.calls++
	err := f.err
	fn := f.score
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]spaces.RerankResult, len(documents))
	for i, doc := range documents {
		sc := 0.5
		if fn != nil {
			sc = fn(doc, i)
		}
		out[i] = spaces.RerankResult{Index: i, RelevanceScore: sc}
	}
	return out, nil
}

type fakeCompleter struct {
	mu    sync.Mutex
	calls int
	fn    func(sysPrompt, userPrompt string) (string, error)
}

func (f *fakeCompleter) CompleteText(_ context.Context, _, _, _, sysPrompt, userPrompt string, _ int) (string, error) {
	f.mu.Lock()
	f.calls++
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(sysPrompt, userPrompt)
	}
	return "", nil
}

func TestSpaces_SotaRerankContextEnrichmentAndChunkPagination(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	_, alice, bob, adminUser := seedLibraryUsers(t, pool)

	objects := s3.NewMemoryStore()
	store := spaces.NewStore(pool)
	reranker := &fakeReranker{
		score: func(doc string, _ int) float64 {
			if strings.Contains(strings.ToLower(doc), "canary rollback procedure") {
				return 0.94
			}
			return 0.15
		},
	}
	completer := &fakeCompleter{
		fn: func(sysPrompt, userPrompt string) (string, error) {
			if strings.Contains(sysPrompt, "search relevance judge") {
				// Return JSON wrapped in markdown fences to verify resilient parsing.
				lines := strings.Split(userPrompt, "\n")
				var scores []map[string]any
				for _, ln := range lines {
					if !strings.HasPrefix(ln, "[") {
						continue
					}
					closeBracket := strings.IndexByte(ln, ']')
					if closeBracket <= 1 {
						continue
					}
					var idx int
					if _, err := fmt.Sscanf(ln[1:closeBracket], "%d", &idx); err != nil {
						continue
					}
					sc := 0.20
					if strings.Contains(strings.ToLower(ln), "canary rollback procedure") {
						sc = 0.91
					}
					scores = append(scores, map[string]any{"index": idx, "score": sc})
				}
				raw, _ := json.Marshal(map[string]any{"scores": scores})
				return "```json\n" + string(raw) + "\n```", nil
			}
			return "This chunk explains deployment safety controls within the engineering handbook.", nil
		},
	}

	svc := spaces.NewService(store, objects, spaces.NewConverter("", nil)).
		WithReranker(reranker).
		WithTextCompleter(completer)
	svc.WithDispatcher(&syncDispatcher{svc: svc})

	var currentUserMu sync.RWMutex
	currentUser := adminUser
	setUser := func(u *auth.User) {
		currentUserMu.Lock()
		currentUser = u
		currentUserMu.Unlock()
	}
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			currentUserMu.RLock()
			u := currentUser
			currentUserMu.RUnlock()
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	requireAdmin := func(next http.Handler) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := auth.UserFromContext(r.Context())
			if u == nil || u.Role != "admin" {
				http.Error(w, `{"error":{"code":"forbidden","message":"admin required"}}`, http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		}))
	}

	mux := http.NewServeMux()
	spaces.NewHandler(svc, requireUser, requireAdmin).RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Validate new org settings fields & rejection of invalid values.
	badOCR := doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/org/spaces/settings", map[string]any{
		"ocr_mode": "invalid",
	})
	if badOCR.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid ocr_mode, got %d", badOCR.StatusCode)
	}
	_ = badOCR.Body.Close()

	badMin := doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/org/spaces/settings", map[string]any{
		"min_relevance_score": 1.5,
	})
	if badMin.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for min_relevance_score > 1, got %d", badMin.StatusCode)
	}
	_ = badMin.Body.Close()

	var settings spaces.OrgSpaceSettings
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/org/spaces/settings", map[string]any{
		"creation_policy":         spaces.CreationPolicyMembers,
		"rerank_model_route":      "bge-reranker-v2",
		"context_model_route":     "fast-context-llm",
		"min_relevance_score":     0.5,
		"ocr_mode":                spaces.OCRModeAuto,
		"caption_embedded_images": true,
	}), &settings)
	if settings.RerankModelRoute != "bge-reranker-v2" || settings.ContextModelRoute != "fast-context-llm" ||
		math.Abs(settings.MinRelevanceScore-0.5) > 1e-9 || settings.OCRMode != spaces.OCRModeAuto || !settings.CaptionEmbeddedImages {
		t.Fatalf("unexpected persisted SOTA org settings: %+v", settings)
	}

	// 2. Alice creates a library, folder, and multi-chunk document -> contextual prefix & parent-child stored.
	setUser(alice)
	var lib spaces.SpaceSummary
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":       "SRE Runbooks",
		"visibility": "private",
	}), &lib)

	var folder spaces.SpaceFolder
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/folders", map[string]any{
		"name": "Deployments",
	}), &folder)

	// Build a multi-chunk markdown document (4+ chunks) with distinct sections.
	pad := strings.Repeat("Deployment rollout guidelines apply to every microservice release pipeline. ", 25)
	longMD := strings.Join([]string{
		"# Overview",
		"",
		pad,
		"",
		"## Rollback",
		"",
		"The canary rollback procedure immediately shifts traffic back to the stable replica set during deployment failures. " + pad,
		"",
		"## Postmortem",
		"",
		"Every deployment incident requires a blameless timeline review within 48 hours. " + pad,
	}, "\n")

	var doc spaces.SpaceDocument
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/markdown", map[string]any{
		"title":     "Deployment Guide",
		"folder_id": folder.ID,
		"content":   longMD,
	}), &doc)
	if doc.ChunkCount < 3 {
		t.Fatalf("expected >= 3 chunks for multi-section doc, got %d", doc.ChunkCount)
	}

	// 3. Test paginated chunks endpoints (both library-scoped and direct-by-docId).
	var page1 spaces.ChunksPageResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID+"/chunks?offset=0&limit=2", nil), &page1)
	if page1.Total != doc.ChunkCount || page1.Offset != 0 || page1.Limit != 2 || len(page1.Chunks) != 2 {
		t.Fatalf("unexpected chunks page 1: total=%d offset=%d limit=%d len=%d", page1.Total, page1.Offset, page1.Limit, len(page1.Chunks))
	}
	if !strings.Contains(page1.Chunks[0].ContextPrefix, "Document: Deployment Guide") ||
		!strings.Contains(page1.Chunks[0].ContextPrefix, "Folder: Deployments") ||
		!strings.Contains(page1.Chunks[0].ContextPrefix, "deployment safety controls") {
		t.Fatalf("expected enriched context_prefix, got %q", page1.Chunks[0].ContextPrefix)
	}
	if page1.Chunks[0].ParentIndex < 0 || page1.Chunks[0].ParentContent == "" {
		t.Fatalf("expected parent_index and parent_content on chunk 0, got idx=%d len=%d", page1.Chunks[0].ParentIndex, len(page1.Chunks[0].ParentContent))
	}

	var page2 spaces.ChunksPageResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/documents/"+doc.ID+"/chunks?offset=2&limit=2", nil), &page2)
	if page2.Total != doc.ChunkCount || page2.Offset != 2 || len(page2.Chunks) == 0 || page2.Chunks[0].ChunkIndex != 2 {
		t.Fatalf("unexpected chunks page 2: %+v", page2)
	}

	// Unauthorized Bob cannot read chunks of Alice's private document.
	setUser(bob)
	bobChunksResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID+"/chunks", nil)
	if bobChunksResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for Bob reading private doc chunks, got %d", bobChunksResp.StatusCode)
	}
	_ = bobChunksResp.Body.Close()

	// 4. Dedicated second-stage reranker promotes the rollback chunk and filters below min_relevance_score (0.5).
	setUser(alice)
	var searchRes spaces.SearchResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "deployment",
		"limit": 10,
	}), &searchRes)
	if !strings.HasSuffix(searchRes.Mode, "+rerank") {
		t.Fatalf("expected +rerank mode, got %q", searchRes.Mode)
	}
	if len(searchRes.Hits) != 1 {
		t.Fatalf("expected min_relevance_score=0.5 to filter down to 1 hit, got %d (%+v)", len(searchRes.Hits), searchRes.Hits)
	}
	if searchRes.Hits[0].RerankScore == nil || math.Abs(*searchRes.Hits[0].RerankScore-0.94) > 1e-6 {
		t.Fatalf("expected rerank_score=0.94, got %+v", searchRes.Hits[0].RerankScore)
	}
	if !strings.Contains(strings.ToLower(searchRes.Hits[0].Content), "canary rollback procedure") {
		t.Fatalf("expected rollback chunk ranked first, got %q", searchRes.Hits[0].Content)
	}
	if searchRes.Hits[0].ParentContent == "" || searchRes.Hits[0].ContextPrefix == "" {
		t.Fatalf("expected parent_content and context_prefix on search hit")
	}

	// 5. LLM listwise fallback when dedicated /v1/rerank endpoint returns an error.
	reranker.mu.Lock()
	reranker.err = errors.New("route does not support /v1/rerank")
	reranker.mu.Unlock()

	var llmRerankRes spaces.SearchResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "deployment",
		"limit": 10,
	}), &llmRerankRes)
	if !strings.HasSuffix(llmRerankRes.Mode, "+rerank") {
		t.Fatalf("expected +rerank mode on LLM listwise fallback, got %q", llmRerankRes.Mode)
	}
	if len(llmRerankRes.Hits) != 1 {
		t.Fatalf("expected LLM listwise fallback + min_relevance_score=0.5 to yield 1 hit, got %d", len(llmRerankRes.Hits))
	}
	if llmRerankRes.Hits[0].RerankScore == nil || math.Abs(*llmRerankRes.Hits[0].RerankScore-0.91) > 1e-6 {
		t.Fatalf("expected LLM rerank_score=0.91, got %+v", llmRerankRes.Hits[0].RerankScore)
	}
}

func TestConverter_DoclingFastPDFFlags(t *testing.T) {
	ctx := context.Background()
	type capturedCall struct {
		doOCR                 string
		pdfBackend            string
		imagesScale           string
		doPDFHeadingHierarchy string
		includeImages         string
		imageExportMode       string
	}
	var mu sync.Mutex
	var calls []capturedCall

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		calls = append(calls, capturedCall{
			doOCR:                 r.FormValue("do_ocr"),
			pdfBackend:            r.FormValue("pdf_backend"),
			imagesScale:           r.FormValue("images_scale"),
			doPDFHeadingHierarchy: r.FormValue("do_pdf_heading_hierarchy"),
			includeImages:         r.FormValue("include_images"),
			imageExportMode:       r.FormValue("image_export_mode"),
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"document": map[string]any{
				"md_content": "# Heading One\n\n" + strings.Repeat("Digital PDF extracted body text with rich technical content. ", 4),
				"json_content": map[string]any{
					"pages": map[string]any{"1": map[string]any{"page_no": 1, "size": map[string]any{"width": 600.0, "height": 800.0}}},
				},
			},
		})
	}))
	defer srv.Close()

	conv := spaces.NewConverter(srv.URL, nil)

	// 1. Fast non-OCR path (OCRModeOff, CaptionEmbeddedImages=false)
	if _, err := conv.ConvertWithOptions(ctx, "org", "u", "digital.pdf", "application/pdf", []byte("%PDF-1.7"), spaces.ConvertOptions{
		OCRMode:               spaces.OCRModeOff,
		CaptionEmbeddedImages: false,
	}); err != nil {
		t.Fatalf("fast non-OCR convert: %v", err)
	}
	// 2. OCR path (OCRModeAlways, CaptionEmbeddedImages=true)
	if _, err := conv.ConvertWithOptions(ctx, "org", "u", "scanned.pdf", "application/pdf", []byte("%PDF-1.7"), spaces.ConvertOptions{
		OCRMode:               spaces.OCRModeAlways,
		CaptionEmbeddedImages: true,
	}); err != nil {
		t.Fatalf("OCR convert: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("expected 2 docling calls, got %d", len(calls))
	}
	fast := calls[0]
	if fast.doOCR != "false" || fast.pdfBackend != "pypdfium2" || fast.imagesScale != "1.0" ||
		fast.doPDFHeadingHierarchy != "true" || fast.includeImages != "false" {
		t.Fatalf("unexpected fast PDF flags: %+v", fast)
	}
	ocr := calls[1]
	if ocr.doOCR != "true" || ocr.pdfBackend != "" || ocr.imagesScale != "1.5" ||
		ocr.doPDFHeadingHierarchy != "true" || ocr.includeImages != "" {
		t.Fatalf("unexpected OCR PDF flags: %+v", ocr)
	}
}

func TestSpaces_WorkspaceV2_AccessSummaryCoalescingAssetsBacklinksAndAutoSearch(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	orgID, alice, bob, adminUser := seedLibraryUsers(t, pool)
	carolID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, 'carol@example.com', '', 'Carol', 'member')`,
		carolID, orgID,
	); err != nil {
		t.Fatalf("insert carol: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Platform')`, teamID, orgID); err != nil {
		t.Fatalf("insert team: %v", err)
	}

	objects := s3.NewMemoryStore()
	store := spaces.NewStore(pool)
	svc := spaces.NewService(store, objects, spaces.NewConverter("", nil))
	svc.WithDispatcher(&syncDispatcher{svc: svc})

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	var currentUserMu sync.RWMutex
	currentUser := alice
	setUser := func(u *auth.User) {
		currentUserMu.Lock()
		currentUser = u
		currentUserMu.Unlock()
	}
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			currentUserMu.RLock()
			u := currentUser
			currentUserMu.RUnlock()
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	mux := http.NewServeMux()
	spaces.NewHandler(svc, requireUser, requireUser).RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. access_summary, can_manage, agent_writable default & governance.
	setUser(alice)
	var lib spaces.SpaceSummary
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":       "Workspace v2 Docs",
		"visibility": "private",
	}), &lib)
	if !lib.CanManage || lib.AgentWritable || lib.AccessSummary != "Private" {
		t.Fatalf("unexpected initial library summary: can_manage=%v agent_writable=%v access_summary=%q",
			lib.CanManage, lib.AgentWritable, lib.AccessSummary)
	}

	// Grant Bob edit access, Carol read access, and Platform team read access.
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_access (space_id, user_id, level) VALUES ($1, $2, 'edit'), ($1, $3, 'read')`,
		lib.ID, bob.ID, carolID,
	); err != nil {
		t.Fatalf("grant user access: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_access (space_id, team_id, level) VALUES ($1, $2, 'read')`,
		lib.ID, teamID,
	); err != nil {
		t.Fatalf("grant team access: %v", err)
	}

	// Bob (non-owner edit collaborator) sees can_edit=true, can_manage=false, access_summary="1 team · 2 people".
	setUser(bob)
	var bobDetail spaces.SpaceDetail
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID, nil), &bobDetail)
	if !bobDetail.Space.CanEdit || bobDetail.Space.CanManage || bobDetail.Space.AccessSummary != "1 team · 2 people" {
		t.Fatalf("unexpected bob library detail: can_edit=%v can_manage=%v access_summary=%q",
			bobDetail.Space.CanEdit, bobDetail.Space.CanManage, bobDetail.Space.AccessSummary)
	}

	// Bob cannot toggle agent_writable or transfer ownership (403).
	bobWriteResp := doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+lib.ID, map[string]any{
		"agent_writable": true,
	})
	if bobWriteResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner editor toggling agent_writable, got %d body=%s", bobWriteResp.StatusCode, readBody(t, bobWriteResp))
	}
	_ = bobWriteResp.Body.Close()

	// Alice (owner) can toggle agent_writable, but cannot transfer ownership (admin only).
	setUser(alice)
	aliceTransferResp := doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+lib.ID, map[string]any{
		"owner_user_id": bob.ID,
	})
	if aliceTransferResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin owner transfer, got %d", aliceTransferResp.StatusCode)
	}
	_ = aliceTransferResp.Body.Close()

	var updatedLib spaces.SpaceSummary
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+lib.ID, map[string]any{
		"agent_writable": true,
	}), &updatedLib)
	if !updatedLib.AgentWritable {
		t.Fatalf("expected agent_writable=true after owner PATCH, got %+v", updatedLib)
	}

	// Admin can inspect can_manage=true and change visibility to org -> "Everyone in org".
	setUser(adminUser)
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+lib.ID, map[string]any{
		"visibility": "org",
	}), &updatedLib)
	if !updatedLib.CanManage || updatedLib.AccessSummary != "Everyone in org" {
		t.Fatalf("expected admin can_manage=true & Everyone in org, got %+v", updatedLib)
	}
	// Restore private visibility for asset access check below.
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+lib.ID, map[string]any{
		"visibility": "private",
	}), &updatedLib)

	// 2. 10-minute autosave coalescing + optimistic concurrency conflict (409).
	setUser(alice)
	var docA spaces.SpaceDocument
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/markdown", map[string]any{
		"title":   "Target Spec",
		"content": "# Target Spec\n\nAlpha baseline content for nebula calibration.",
	}), &docA)
	if docA.CurrentVersionNum != 1 {
		t.Fatalf("expected initial v1, got v%d", docA.CurrentVersionNum)
	}

	// Same author with coalesce=true and empty note coalesces into v1.
	var coalesced spaces.SpaceDocument
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+docA.ID+"/content", map[string]any{
		"content":             "# Target Spec\n\nAlpha updated content for nebula calibration.",
		"coalesce":            true,
		"expected_updated_at": docA.UpdatedAt,
	}), &coalesced)
	if coalesced.CurrentVersionNum != 1 {
		t.Fatalf("expected coalesced save to stay at v1, got v%d", coalesced.CurrentVersionNum)
	}
	var detailA spaces.DocumentDetail
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+docA.ID, nil), &detailA)
	if len(detailA.Versions) != 1 || !strings.Contains(detailA.MarkdownContent, "Alpha updated content") {
		t.Fatalf("expected 1 version with updated content, got versions=%d md=%q", len(detailA.Versions), detailA.MarkdownContent)
	}

	// Stale expected_updated_at returns 409 Conflict.
	staleResp := doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+docA.ID+"/content", map[string]any{
		"content":             "# Stale Write",
		"coalesce":            true,
		"expected_updated_at": "2020-01-01T00:00:00.000Z",
	})
	if staleResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for stale expected_updated_at, got %d body=%s", staleResp.StatusCode, readBody(t, staleResp))
	}
	_ = staleResp.Body.Close()

	// Named version note creates v2 even with coalesce=true.
	var namedV2 spaces.SpaceDocument
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+docA.ID+"/content", map[string]any{
		"content":  "# Target Spec\n\nMilestone v2 nebula calibration.",
		"note":     "Checkpoint v2",
		"coalesce": true,
	}), &namedV2)
	if namedV2.CurrentVersionNum != 2 {
		t.Fatalf("expected named note save to create v2, got v%d", namedV2.CurrentVersionNum)
	}

	// 3. Space & Project workspace document URL wiki-link extraction & Backlinks.
	fakeOtherDoc := crypto.UUIDv7()
	fakeProjectID := crypto.UUIDv7()
	projLinkedDoc := crypto.UUIDv7()
	extracted := spaces.ExtractWikiLinkDocIDs(fmt.Sprintf(
		"See [Spec](/spaces/%s/doc/%s?chunk=0&page=1) and duplicate [Spec](https://guild.example.com/spaces/%s/doc/%s) and project [Plan](/project/%s/workspace/doc/%s?chunk=2) and missing [Other](/spaces/%s/doc/%s).",
		lib.ID, docA.ID, lib.ID, docA.ID, fakeProjectID, projLinkedDoc, lib.ID, fakeOtherDoc,
	))
	if len(extracted) != 3 || extracted[0] != docA.ID || extracted[1] != projLinkedDoc || extracted[2] != fakeOtherDoc {
		t.Fatalf("unexpected ExtractWikiLinkDocIDs result: %v", extracted)
	}

	var docB spaces.SpaceDocument
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/markdown", map[string]any{
		"title":   "Caller Guide",
		"content": fmt.Sprintf("# Caller Guide\n\nRefer to [Target Spec](/spaces/%s/doc/%s?chunk=0) and non-existent [Ghost](/spaces/%s/doc/%s).", lib.ID, docA.ID, lib.ID, fakeOtherDoc),
	}), &docB)

	var targetDetail spaces.DocumentDetail
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+docA.ID, nil), &targetDetail)
	if len(targetDetail.Backlinks) != 1 || targetDetail.Backlinks[0].ID != docB.ID || targetDetail.Backlinks[0].Title != "Caller Guide" {
		t.Fatalf("expected 1 backlink from docB, got %+v", targetDetail.Backlinks)
	}

	// Removing the link from docB clears backlinks on docA.
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+docB.ID+"/content", map[string]any{
		"content":  "# Caller Guide\n\nNo longer linking anywhere.",
		"coalesce": true,
	}), &docB)
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/documents/"+docA.ID, nil), &targetDetail)
	if len(targetDetail.Backlinks) != 0 {
		t.Fatalf("expected 0 backlinks after removing link, got %+v", targetDetail.Backlinks)
	}

	// 4. Unscoped and scoped Search both find documents in accessible Spaces.
	var unscopedRes spaces.SearchResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "nebula calibration",
	}), &unscopedRes)
	if len(unscopedRes.Hits) == 0 || unscopedRes.Hits[0].DocumentID != docA.ID {
		t.Fatalf("expected hit in unscoped search, got %+v", unscopedRes)
	}
	var explicitRes spaces.SearchResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query":     "nebula calibration",
		"space_ids": []string{lib.ID},
	}), &explicitRes)
	if len(explicitRes.Hits) == 0 || explicitRes.Hits[0].DocumentID != docA.ID {
		t.Fatalf("expected hit when space_ids explicitly scopes library, got %+v", explicitRes)
	}

	// 5. Inline image asset upload + fetch (authorized read vs non-member 404, MIME validation, SVG CSP).
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("document_id", docA.ID)
	fw, _ := mw.CreateFormFile("file", "diagram.png")
	_, _ = fw.Write(pngBytes)
	_ = mw.Close()

	assetReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/assets", &mpBuf)
	assetReq.Header.Set("Content-Type", mw.FormDataContentType())
	assetResp, err := ts.Client().Do(assetReq)
	if err != nil {
		t.Fatalf("upload asset: %v", err)
	}
	var asset spaces.SpaceAsset
	decodeBody(t, assetResp, &asset)
	if asset.ContentType != "image/png" || asset.SizeBytes != int64(len(pngBytes)) || asset.URL != "/api/v1/spaces/"+lib.ID+"/assets/"+asset.ID {
		t.Fatalf("unexpected uploaded asset: %+v", asset)
	}

	// Unsupported MIME type rejected with 400.
	badAssetReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/assets?filename=evil.html&content_type=text/html", strings.NewReader("<script>alert(1)</script>"))
	badAssetResp, err := ts.Client().Do(badAssetReq)
	if err != nil {
		t.Fatalf("bad asset upload: %v", err)
	}
	if badAssetResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported asset MIME, got %d", badAssetResp.StatusCode)
	}
	_ = badAssetResp.Body.Close()

	// SVG upload allowed and served with sandbox CSP.
	svgReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/assets?filename=icon.svg&content_type=image/svg+xml", strings.NewReader(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
	svgResp, err := ts.Client().Do(svgReq)
	if err != nil {
		t.Fatalf("svg asset upload: %v", err)
	}
	var svgAsset spaces.SpaceAsset
	decodeBody(t, svgResp, &svgAsset)

	// Bob (authorized member) can GET PNG asset with immutable cache headers & SVG with CSP.
	setUser(bob)
	getAssetResp, err := ts.Client().Get(ts.URL + asset.URL)
	if err != nil {
		t.Fatalf("get asset: %v", err)
	}
	gotAssetBytes, _ := io.ReadAll(getAssetResp.Body)
	_ = getAssetResp.Body.Close()
	if getAssetResp.StatusCode != http.StatusOK || !bytes.Equal(gotAssetBytes, pngBytes) {
		t.Fatalf("unexpected asset GET: status=%d len=%d", getAssetResp.StatusCode, len(gotAssetBytes))
	}
	if getAssetResp.Header.Get("Cache-Control") != "private, max-age=31536000, immutable" ||
		getAssetResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected asset headers: cache=%q nosniff=%q",
			getAssetResp.Header.Get("Cache-Control"), getAssetResp.Header.Get("X-Content-Type-Options"))
	}

	getSVGResp, err := ts.Client().Get(ts.URL + svgAsset.URL)
	if err != nil {
		t.Fatalf("get svg asset: %v", err)
	}
	_ = getSVGResp.Body.Close()
	if !strings.Contains(getSVGResp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("expected sandbox CSP header on SVG asset, got %q", getSVGResp.Header.Get("Content-Security-Policy"))
	}

	// Non-member (fresh user with no access) gets 404.
	outsiderID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, 'outsider@example.com', '', 'Outsider', 'member')`,
		outsiderID, orgID,
	); err != nil {
		t.Fatalf("insert outsider: %v", err)
	}
	setUser(&auth.User{ID: outsiderID, OrgID: orgID, Email: "outsider@example.com", Role: "member"})
	outsiderResp, err := ts.Client().Get(ts.URL + asset.URL)
	if err != nil {
		t.Fatalf("outsider get asset: %v", err)
	}
	if outsiderResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for non-member asset GET, got %d", outsiderResp.StatusCode)
	}
	_ = outsiderResp.Body.Close()

	// Admin transfers ownership to Bob, then verifies Bob now has can_manage=true.
	setUser(adminUser)
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+lib.ID, map[string]any{
		"owner_user_id": bob.ID,
	}), &updatedLib)
	if updatedLib.OwnerUserID != bob.ID {
		t.Fatalf("expected owner_user_id=%s, got %s", bob.ID, updatedLib.OwnerUserID)
	}
	setUser(bob)
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID, nil), &bobDetail)
	if !bobDetail.Space.CanManage || bobDetail.Space.AccessLevel != "owner" {
		t.Fatalf("expected bob to be owner with can_manage=true after transfer, got %+v", bobDetail.Space)
	}
}

func TestDocumentDraftLifecycle(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	orgID, alice, bob, _ := seedLibraryUsers(t, pool)
	objects := s3.NewMemoryStore()
	store := spaces.NewStore(pool)
	svc := spaces.NewService(store, objects, spaces.NewConverter("", nil))
	svc.WithDispatcher(&syncDispatcher{svc: svc})

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	var currentUserMu sync.RWMutex
	currentUser := alice
	setUser := func(u *auth.User) {
		currentUserMu.Lock()
		currentUser = u
		currentUserMu.Unlock()
	}
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			currentUserMu.RLock()
			u := currentUser
			currentUserMu.RUnlock()
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	mux := http.NewServeMux()
	spaces.NewHandler(svc, requireUser, requireUser).RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	setUser(alice)
	var lib spaces.SpaceSummary
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":       "Drafts Lib",
		"visibility": "org",
	}), &lib)
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_access (space_id, user_id, level) VALUES ($1, $2, 'edit')`,
		lib.ID, bob.ID,
	); err != nil {
		t.Fatalf("grant bob edit access: %v", err)
	}

	var doc spaces.SpaceDocument
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/markdown", map[string]any{
		"title":   "Published Title",
		"content": "Published body content.",
	}), &doc)

	// 1. Alice autosaves a draft — live published version & content must stay untouched.
	var draft spaces.DocumentDraft
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID+"/draft", map[string]any{
		"title":            "Draft Title",
		"content":          "Draft body in progress.",
		"base_version_num": doc.CurrentVersionNum,
	}), &draft)
	if draft.Title != "Draft Title" || draft.Content != "Draft body in progress." {
		t.Fatalf("unexpected draft saved: %+v", draft)
	}

	var aliceDetail spaces.DocumentDetail
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID, nil), &aliceDetail)
	if aliceDetail.Document.Title != "Published Title" || aliceDetail.MarkdownContent != "Published body content." {
		t.Fatalf("draft must not overwrite published document: title=%q content=%q", aliceDetail.Document.Title, aliceDetail.MarkdownContent)
	}
	if aliceDetail.Draft == nil || aliceDetail.Draft.Title != "Draft Title" || aliceDetail.Draft.Content != "Draft body in progress." {
		t.Fatalf("expected alice's draft in DocumentDetail, got %+v", aliceDetail.Draft)
	}

	// 2. Bob does NOT see Alice's private draft.
	setUser(bob)
	var bobDetail spaces.DocumentDetail
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID, nil), &bobDetail)
	if bobDetail.Draft != nil {
		t.Fatalf("expected bob not to see alice's draft, got %+v", bobDetail.Draft)
	}

	// 3. Alice discards her draft.
	setUser(alice)
	resp := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID+"/draft", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 discarding draft, got %d: %s", resp.StatusCode, readBody(t, resp))
	}
	_ = resp.Body.Close()

	aliceDetail = spaces.DocumentDetail{}
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID, nil), &aliceDetail)
	if aliceDetail.Draft != nil {
		t.Fatalf("expected nil draft after discard, got %+v", aliceDetail.Draft)
	}

	// 4. Alice saves another draft, then publishes via PUT /content — draft is auto-cleared.
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID+"/draft", map[string]any{
		"title":   "Published Title",
		"content": "Final published body.",
	}), &draft)

	var published spaces.SpaceDocument
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID+"/content", map[string]any{
		"content":  "Final published body.",
		"coalesce": true,
	}), &published)

	aliceDetail = spaces.DocumentDetail{}
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/"+doc.ID, nil), &aliceDetail)
	if aliceDetail.MarkdownContent != "Final published body." {
		t.Fatalf("expected published markdown to update, got %q", aliceDetail.MarkdownContent)
	}
	if aliceDetail.Draft != nil {
		t.Fatalf("expected draft to be cleared on publish, got %+v", aliceDetail.Draft)
	}
}

func TestSpaceTreeReorderAndFolderReparenting(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	objects := s3.NewMemoryStore()
	store := spaces.NewStore(pool)
	svc := spaces.NewService(store, objects, spaces.NewConverter("", nil))
	svc.WithDispatcher(&syncDispatcher{svc: svc})

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), alice)))
		})
	}
	mux := http.NewServeMux()
	spaces.NewHandler(svc, requireUser, requireUser).RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	var lib spaces.SpaceSummary
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":       "Tree Lib",
		"visibility": "org",
	}), &lib)

	// Create 3 docs and 2 folders.
	createDoc := func(title string) spaces.SpaceDocument {
		var d spaces.SpaceDocument
		decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/documents/markdown", map[string]any{
			"title":   title,
			"content": title + " body",
		}), &d)
		return d
	}
	createFolder := func(name string) spaces.SpaceFolder {
		var f spaces.SpaceFolder
		decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/folders", map[string]any{
			"name": name,
		}), &f)
		return f
	}

	d1 := createDoc("Alpha")
	d2 := createDoc("Beta")
	d3 := createDoc("Gamma")
	f1 := createFolder("Folder A")
	f2 := createFolder("Folder B")

	// 1. Reorder docs in root: [d3, d1, d2].
	resp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/reorder", map[string]any{
		"kind":             "document",
		"id":               d3.ID,
		"target_parent_id": nil,
		"ordered_ids":      []string{d3.ID, d1.ID, d2.ID},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reorder root docs failed: %d %s", resp.StatusCode, readBody(t, resp))
	}
	_ = resp.Body.Close()

	var detail spaces.SpaceDetail
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+lib.ID, nil), &detail)
	if len(detail.Documents) != 3 || detail.Documents[0].ID != d3.ID || detail.Documents[1].ID != d1.ID || detail.Documents[2].ID != d2.ID {
		t.Fatalf("unexpected doc order after reorder: %v, %v, %v", detail.Documents[0].Title, detail.Documents[1].Title, detail.Documents[2].Title)
	}

	// 2. Move d2 into f1 and nest f2 inside f1.
	resp = doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/reorder", map[string]any{
		"kind":             "document",
		"id":               d2.ID,
		"target_parent_id": f1.ID,
		"ordered_ids":      []string{d2.ID},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("move doc to folder failed: %d %s", resp.StatusCode, readBody(t, resp))
	}
	_ = resp.Body.Close()

	resp = doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/reorder", map[string]any{
		"kind":             "folder",
		"id":               f2.ID,
		"target_parent_id": f1.ID,
		"ordered_ids":      []string{f2.ID},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("nest folder failed: %d %s", resp.StatusCode, readBody(t, resp))
	}
	_ = resp.Body.Close()

	// 3. Cycle guard: moving f1 into its own child f2 must fail with 400.
	cycleResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+lib.ID+"/reorder", map[string]any{
		"kind":             "folder",
		"id":               f1.ID,
		"target_parent_id": f2.ID,
		"ordered_ids":      []string{f1.ID},
	})
	if cycleResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for folder cycle, got %d: %s", cycleResp.StatusCode, readBody(t, cycleResp))
	}
	_ = cycleResp.Body.Close()
}

// --- Test Helpers ---

func makeZipBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func seedLibraryUsers(t *testing.T, pool *pgxpool.Pool) (string, *auth.User, *auth.User, *auth.User) {
	t.Helper()
	ctx := context.Background()
	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, "INSERT INTO orgs (id, name) VALUES ($1, $2)", orgID, "Example Org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	makeUser := func(email, display, role string) *auth.User {
		uid := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			"INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, $3, '', $4, $5)",
			uid, orgID, email, display, role,
		); err != nil {
			t.Fatalf("insert user %s: %v", email, err)
		}
		d := display
		return &auth.User{ID: uid, OrgID: orgID, Email: email, DisplayName: &d, Role: role}
	}
	alice := makeUser("alice@example.com", "Alice", "member")
	bob := makeUser("bob@example.com", "Bob", "member")
	admin := makeUser("admin@example.com", "Admin", "admin")
	return orgID, alice, bob, admin
}

func doJSON(t *testing.T, client *http.Client, method, url string, body any) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func decodeBody(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, string(b))
	}
	if err := json.Unmarshal(b, dst); err != nil {
		t.Fatalf("unmarshal %s: %v", string(b), err)
	}
}

func TestSpaces_KindProjectExclusionSearchScopingAndVersions(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, bob, adminUser := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	var mu sync.RWMutex
	curUser := adminUser
	setUser := func(u *auth.User) {
		mu.Lock()
		curUser = u
		mu.Unlock()
	}
	injectAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.RLock()
			u := curUser
			mu.RUnlock()
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	mux := http.NewServeMux()
	spaces.NewHandler(svc, injectAuth, injectAuth).RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Create one standalone org Space (auto_search=true) and one standalone opt-out Space (auto_search=false).
	adminViewer := spaces.Viewer{OrgID: orgID, UserID: adminUser.ID, Email: adminUser.Email, Role: adminUser.Role}
	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}

	orgSpace, err := svc.CreateSpace(ctx, adminViewer, "Company Wiki", "Org knowledge", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("create orgSpace: %v", err)
	}
	if orgSpace.Kind != spaces.KindStandalone {
		t.Fatalf("expected kind='standalone', got %q", orgSpace.Kind)
	}

	optOutSpace, err := svc.CreateSpace(ctx, adminViewer, "Archived Notes", "Additional org space", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("create optOutSpace: %v", err)
	}
	// Mark legacy auto_search=false in DB to verify unscoped search still includes every standalone Space.
	if _, err := pool.Exec(ctx, `UPDATE spaces SET auto_search = false WHERE id = $1::uuid`, optOutSpace.ID); err != nil {
		t.Fatalf("mark legacy auto_search=false: %v", err)
	}

	// Create a project-owned Space for Alice (kind='project', visibility='private', auto_search=false, agent_writable=true).
	aliceProjSpaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Alice Secret Project', '', 'private', false, true, 'project')`,
		aliceProjSpaceID, orgID, alice.ID,
	); err != nil {
		t.Fatalf("insert project space: %v", err)
	}

	// Seed a document with the shared keyword "quasar" in all three spaces.
	if _, err := svc.CreateMarkdownDocument(ctx, adminViewer, orgSpace.ID, spaces.CreateMarkdownInput{
		Title: "Org Quasar Spec", Content: "# Org\n\nGlobal quasar calibration protocol.",
	}); err != nil {
		t.Fatalf("seed org doc: %v", err)
	}
	if _, err := svc.CreateMarkdownDocument(ctx, adminViewer, optOutSpace.ID, spaces.CreateMarkdownInput{
		Title: "Archived Quasar", Content: "# Archive\n\nRetired quasar notes.",
	}); err != nil {
		t.Fatalf("seed optOut doc: %v", err)
	}
	projDoc, err := svc.CreateMarkdownDocument(ctx, aliceViewer, aliceProjSpaceID, spaces.CreateMarkdownInput{
		Title: "Project Quasar Plan", Content: "# Project\n\nPrivate project quasar roadmap.",
	})
	if err != nil {
		t.Fatalf("seed project doc: %v", err)
	}

	// 1. ListSpaces (HTTP GET /api/v1/spaces) and ListAllOrg (GET /api/v1/org/spaces) exclude kind='project'.
	setUser(alice)
	var aliceList struct {
		Spaces []spaces.SpaceSummary `json:"spaces"`
	}
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces", nil), &aliceList)
	for _, sp := range aliceList.Spaces {
		if sp.ID == aliceProjSpaceID || sp.Kind == spaces.KindProject {
			t.Fatalf("project space leaked into GET /api/v1/spaces: %+v", sp)
		}
	}
	if len(aliceList.Spaces) != 2 {
		t.Fatalf("expected 2 standalone spaces for Alice, got %d", len(aliceList.Spaces))
	}

	setUser(adminUser)
	var adminOrgList struct {
		Spaces []spaces.SpaceSummary `json:"spaces"`
	}
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/org/spaces", nil), &adminOrgList)
	if len(adminOrgList.Spaces) != 2 {
		t.Fatalf("expected 2 standalone spaces in GET /api/v1/org/spaces, got %d", len(adminOrgList.Spaces))
	}

	// 2. Project Space privacy: Alice (owner) can GET/edit; Bob AND even Admin get 404!
	setUser(alice)
	var projDetail spaces.SpaceDetail
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+aliceProjSpaceID, nil), &projDetail)
	if projDetail.Space.Kind != spaces.KindProject || !projDetail.Space.CanEdit {
		t.Fatalf("unexpected project space detail for owner: %+v", projDetail.Space)
	}

	// Test PUT .../markdown and GET .../versions on project space doc.
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPut, ts.URL+"/api/v1/spaces/"+aliceProjSpaceID+"/documents/"+projDoc.ID+"/markdown", map[string]any{
		"content": "# Project\n\nUpdated private project quasar roadmap v2.",
		"note":    "v2 edit",
	}), &projDoc)
	var versResp struct {
		Versions []spaces.SpaceDocumentVersion `json:"versions"`
	}
	decodeBody(t, doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+aliceProjSpaceID+"/documents/"+projDoc.ID+"/versions", nil), &versResp)
	if len(versResp.Versions) != 2 {
		t.Fatalf("expected 2 versions from GET .../versions, got %d", len(versResp.Versions))
	}

	setUser(bob)
	if resp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+aliceProjSpaceID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for Bob accessing Alice's project space, got %d", resp.StatusCode)
	}
	setUser(adminUser)
	if resp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+aliceProjSpaceID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for Admin accessing Alice's private project space, got %d", resp.StatusCode)
	}

	// 3. Search scoping:
	// 3a. Default unscoped search without ProjectSpaceID -> searches all accessible standalone Spaces (orgSpace + optOutSpace).
	setUser(alice)
	var autoRes spaces.SearchResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "quasar",
	}), &autoRes)
	if len(autoRes.Hits) != 2 {
		t.Fatalf("expected 2 standalone hits (orgSpace + optOutSpace) in default search, got %+v", autoRes.Hits)
	}

	// 3b. Search WITH project_space_id -> standalone Spaces PLUS Alice's legacy project space!
	var withProjRes spaces.SearchResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query":            "quasar",
		"project_space_id": aliceProjSpaceID,
	}), &withProjRes)
	if len(withProjRes.Hits) != 3 {
		t.Fatalf("expected 3 hits (orgSpace + optOutSpace + aliceProjSpace) with project_space_id, got %d: %+v", len(withProjRes.Hits), withProjRes.Hits)
	}

	// 3c. Explicit space_ids=[aliceProjSpaceID] -> searches only the project space for owner!
	var explicitProjRes spaces.SearchResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query":     "quasar",
		"space_ids": []string{aliceProjSpaceID},
	}), &explicitProjRes)
	if len(explicitProjRes.Hits) != 1 || explicitProjRes.Hits[0].SpaceID != aliceProjSpaceID {
		t.Fatalf("expected only project space hit for explicit space_ids, got %+v", explicitProjRes.Hits)
	}

	// 3d. Bob passing Alice's project_space_id or space_ids still enforces read access (cannot see Alice's project hits!).
	setUser(bob)
	var bobProjRes spaces.SearchResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query":            "quasar",
		"auto_search_only": true,
		"project_space_id": aliceProjSpaceID,
	}), &bobProjRes)
	for _, h := range bobProjRes.Hits {
		if h.SpaceID == aliceProjSpaceID {
			t.Fatalf("Bob received unauthorized hit from Alice's project space: %+v", h)
		}
	}
	var bobExplicit spaces.SearchResponse
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query":     "quasar",
		"space_ids": []string{aliceProjSpaceID},
	}), &bobExplicit)
	if len(bobExplicit.Hits) != 0 {
		t.Fatalf("expected 0 hits for Bob explicitly searching Alice's project space, got %+v", bobExplicit.Hits)
	}
}

type noopIngestDispatcher struct{}

func (noopIngestDispatcher) DispatchIngest(context.Context, spaces.IngestJob) error  { return nil }
func (noopIngestDispatcher) DispatchReindex(context.Context, spaces.ReindexJob) error { return nil }

func TestSpaces_ConcurrentWritesReserveDistinctS3Keys(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil)).WithDispatcher(noopIngestDispatcher{})

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Concurrent Docs", "", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}

	doc, err := svc.UploadDocument(ctx, aliceViewer, sp.ID, spaces.UploadDocumentInput{
		Filename:    "report.txt",
		ContentType: "text/plain",
		Data:        []byte("initial-v1"),
	})
	if err != nil {
		t.Fatalf("UploadDocument v1: %v", err)
	}

	// Launch two concurrent ReplaceDocument calls with distinct payloads.
	payloadA := []byte("concurrent-payload-alpha-11111")
	payloadB := []byte("concurrent-payload-beta-222222")
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, tc := range []struct {
		note string
		data []byte
	}{
		{"writer-a", payloadA},
		{"writer-b", payloadB},
	} {
		wg.Add(1)
		go func(note string, data []byte) {
			defer wg.Done()
			<-start
			_, err := svc.ReplaceDocument(ctx, aliceViewer, sp.ID, doc.ID, "report.txt", "text/plain", data, note)
			if err != nil {
				errs <- err
			}
		}(tc.note, tc.data)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ReplaceDocument failed: %v", err)
	}

	versions, err := store.ListVersions(ctx, orgID, sp.ID, doc.ID)
	if err != nil {
		t.Fatalf("ListVersions: %v", err)
	}
	if len(versions) != 3 {
		t.Fatalf("expected 3 versions after 2 concurrent replaces, got %d", len(versions))
	}

	seenKeys := make(map[string]string, len(versions))
	gotByNote := make(map[string]string, 2)
	for _, v := range versions {
		if prev, dup := seenKeys[v.OriginalS3Key]; dup {
			t.Fatalf("duplicate OriginalS3Key %q shared by versions %s and %s", v.OriginalS3Key, prev, v.ID)
		}
		seenKeys[v.OriginalS3Key] = v.ID
		raw, err := objStore.Get(ctx, v.OriginalS3Key)
		if err != nil {
			t.Fatalf("missing S3 object %q for version %d: %v", v.OriginalS3Key, v.VersionNum, err)
		}
		if v.Note != "" {
			gotByNote[v.Note] = string(raw)
		}
	}
	if gotByNote["writer-a"] != string(payloadA) {
		t.Fatalf("writer-a S3 object corrupted: got %q want %q", gotByNote["writer-a"], string(payloadA))
	}
	if gotByNote["writer-b"] != string(payloadB) {
		t.Fatalf("writer-b S3 object corrupted: got %q want %q", gotByNote["writer-b"], string(payloadB))
	}

	// Also verify concurrent SaveMarkdownContent writes produce distinct S3 keys with intact bodies.
	mdDoc, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Concurrent Note",
		Content: "# v1\n\ninitial body",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}
	mdStart := make(chan struct{})
	mdErrs := make(chan error, 2)
	for _, tc := range []struct {
		note, body string
	}{
		{"md-a", "# vA\n\nalpha content"},
		{"md-b", "# vB\n\nbeta content"},
	} {
		wg.Add(1)
		go func(note, body string) {
			defer wg.Done()
			<-mdStart
			_, err := svc.SaveMarkdownContent(ctx, aliceViewer, sp.ID, mdDoc.ID, spaces.SaveMarkdownInput{
				Content:  body,
				Note:     note,
				Coalesce: false,
			})
			if err != nil {
				mdErrs <- err
			}
		}(tc.note, tc.body)
	}
	close(mdStart)
	wg.Wait()
	close(mdErrs)
	for err := range mdErrs {
		t.Fatalf("concurrent SaveMarkdownContent failed: %v", err)
	}

	mdVersions, err := store.ListVersions(ctx, orgID, sp.ID, mdDoc.ID)
	if err != nil {
		t.Fatalf("ListVersions md: %v", err)
	}
	if len(mdVersions) != 3 {
		t.Fatalf("expected 3 md versions, got %d", len(mdVersions))
	}
	seenMDKeys := make(map[string]bool, 3)
	gotMDByNote := make(map[string]string, 2)
	for _, v := range mdVersions {
		if seenMDKeys[v.OriginalS3Key] {
			t.Fatalf("duplicate OriginalS3Key %q across markdown versions", v.OriginalS3Key)
		}
		seenMDKeys[v.OriginalS3Key] = true
		raw, err := objStore.Get(ctx, v.OriginalS3Key)
		if err != nil {
			t.Fatalf("missing md S3 object %q: %v", v.OriginalS3Key, err)
		}
		if v.Note != "" {
			gotMDByNote[v.Note] = string(raw)
		}
	}
	if gotMDByNote["md-a"] != "# vA\n\nalpha content" || gotMDByNote["md-b"] != "# vB\n\nbeta content" {
		t.Fatalf("concurrent markdown bodies corrupted: %+v", gotMDByNote)
	}
}

func TestSpaces_StaleVersionIngestionRejected(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Stale Test Space", "", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}

	docV1, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Runbook",
		Content: "# Runbook v1\n\nOld obsolete content from version one.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument v1: %v", err)
	}
	v1ID := *docV1.CurrentVersionID

	docV2, err := svc.SaveMarkdownContent(ctx, aliceViewer, sp.ID, docV1.ID, spaces.SaveMarkdownInput{
		Content:  "# Runbook v2\n\nFresh authoritative content from version two.",
		Note:     "v2",
		Coalesce: false,
	})
	if err != nil {
		t.Fatalf("SaveMarkdownContent v2: %v", err)
	}
	v2ID := *docV2.CurrentVersionID
	if v1ID == v2ID {
		t.Fatalf("expected distinct version IDs for v1 and v2")
	}

	// 1. Direct Store.SetDocumentStatus with stale v1ID must fail with ErrStaleVersion and leave v2 status intact.
	err = store.SetDocumentStatus(ctx, orgID, sp.ID, docV1.ID, spaces.StatusFailed, "obsolete failure", nil, nil, v1ID)
	if !errors.Is(err, spaces.ErrStaleVersion) {
		t.Fatalf("SetDocumentStatus(v1) err = %v, want ErrStaleVersion", err)
	}

	// 2. Direct Store.ReplaceDocumentChunks with stale v1ID must fail with ErrStaleVersion and leave v2 chunks intact.
	err = store.ReplaceDocumentChunks(ctx, orgID, sp.ID, docV1.ID, v1ID, "", []spaces.ChunkDraft{
		{ChunkIndex: 0, Content: "stale v1 chunk should never land"},
	}, 1, "", 0)
	if !errors.Is(err, spaces.ErrStaleVersion) {
		t.Fatalf("ReplaceDocumentChunks(v1) err = %v, want ErrStaleVersion", err)
	}

	// 2b. Direct Store.ReplaceDocumentChunks with current v2ID but stale content SHA256 (coalesced edit race) must fail with ErrStaleVersion.
	err = store.ReplaceDocumentChunks(ctx, orgID, sp.ID, docV1.ID, v2ID, crypto.SHA256Hex([]byte("older coalesced content")), []spaces.ChunkDraft{
		{ChunkIndex: 0, Content: "stale coalesced chunk should never land"},
	}, 1, "", 0)
	if !errors.Is(err, spaces.ErrStaleVersion) {
		t.Fatalf("ReplaceDocumentChunks(stale sha256) err = %v, want ErrStaleVersion", err)
	}

	// 2c. Uploaded Markdown containing UTF-8 BOM + CRLF line endings must still pass the SHA256 generation check and become StatusReady.
	bomCRLF := append([]byte{0xEF, 0xBB, 0xBF}, []byte("# Windows Note\r\n\r\nParagraph with CRLF line endings.\r\n")...)
	bomDoc, err := svc.UploadDocument(ctx, aliceViewer, sp.ID, spaces.UploadDocumentInput{
		Filename:    "bom-crlf.md",
		ContentType: "text/markdown",
		Data:        bomCRLF,
	})
	if err != nil {
		t.Fatalf("UploadDocument(bom+crlf): %v", err)
	}
	if bomDoc.CurrentVersionID == nil {
		t.Fatalf("expected CurrentVersionID for BOM+CRLF Markdown upload")
	}
	if _, err := svc.EmbedAndIndexVersion(ctx, spaces.IngestJob{
		OrgID:      orgID,
		SpaceID:    sp.ID,
		DocumentID: bomDoc.ID,
		VersionID:  *bomDoc.CurrentVersionID,
		VersionNum: bomDoc.CurrentVersionNum,
		UserID:     alice.ID,
	}, "", 0); err != nil {
		t.Fatalf("EmbedAndIndexVersion(bom+crlf): %v", err)
	}
	reloadedBOM, err := store.GetDocument(ctx, orgID, sp.ID, bomDoc.ID)
	if err != nil || reloadedBOM.Status != spaces.StatusReady || reloadedBOM.ChunkCount < 1 {
		t.Fatalf("expected BOM+CRLF Markdown upload to be ready with >=1 chunks, got doc=%+v err=%v", reloadedBOM, err)
	}

	// 3. Service.ConvertVersion / EmbedAndIndexVersion / IngestVersion for stale v1ID must be clean no-ops (nil error, not failed).
	staleJob := spaces.IngestJob{
		OrgID:      orgID,
		SpaceID:    sp.ID,
		DocumentID: docV1.ID,
		VersionID:  v1ID,
		VersionNum: 1,
		UserID:     alice.ID,
	}
	if _, err := svc.ConvertVersion(ctx, staleJob); err != nil {
		t.Fatalf("ConvertVersion(stale) returned unexpected error: %v", err)
	}
	if _, err := svc.EmbedAndIndexVersion(ctx, staleJob, "", 0); err != nil {
		t.Fatalf("EmbedAndIndexVersion(stale) returned unexpected error: %v", err)
	}
	if err := svc.IngestVersion(ctx, staleJob); err != nil {
		t.Fatalf("IngestVersion(stale) returned unexpected error: %v", err)
	}

	// Verify document remains ready on v2 with v2's chunks untouched.
	afterDoc, err := store.GetDocument(ctx, orgID, sp.ID, docV1.ID)
	if err != nil {
		t.Fatalf("GetDocument: %v", err)
	}
	if afterDoc.Status != spaces.StatusReady || afterDoc.StatusMessage != "" || afterDoc.CurrentVersionID == nil || *afterDoc.CurrentVersionID != v2ID {
		t.Fatalf("stale job corrupted document state: status=%q msg=%q curVer=%v", afterDoc.Status, afterDoc.StatusMessage, afterDoc.CurrentVersionID)
	}
	chunks, err := store.ListChunks(ctx, orgID, docV1.ID, nil, nil, 50)
	if err != nil {
		t.Fatalf("ListChunks: %v", err)
	}
	if len(chunks) == 0 {
		t.Fatalf("expected v2 chunks to remain intact")
	}
	for _, c := range chunks {
		if c.VersionID != v2ID || !strings.Contains(c.Content, "version two") {
			t.Fatalf("found non-v2 chunk after stale rejection: %+v", c)
		}
	}
}

func TestSpaces_VisibilityAuthzAndProjectSpaceIsolation(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, bob, adminUser := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	var mu sync.RWMutex
	curUser := alice
	setUser := func(u *auth.User) {
		mu.Lock()
		curUser = u
		mu.Unlock()
	}
	injectAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.RLock()
			u := curUser
			mu.RUnlock()
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	mux := http.NewServeMux()
	spaces.NewHandler(svc, injectAuth, injectAuth).RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Private Team Space", "", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	// Grant Bob edit access on Alice's standalone Space.
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_access (space_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'edit')`,
		sp.ID, bob.ID,
	); err != nil {
		t.Fatalf("grant bob edit: %v", err)
	}

	// (a) Regular edit collaborator Bob CANNOT widen visibility to 'org' (403).
	setUser(bob)
	bobVisResp := doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+sp.ID, map[string]any{
		"visibility": "org",
	})
	if bobVisResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner editor changing visibility, got %d body=%s", bobVisResp.StatusCode, readBody(t, bobVisResp))
	}
	_ = bobVisResp.Body.Close()

	// Verify visibility remained private.
	checkSP, err := store.GetVisible(ctx, orgID, sp.ID, alice.ID, false)
	if err != nil || checkSP.Visibility != spaces.VisibilityPrivate {
		t.Fatalf("expected visibility to stay private, got sp=%+v err=%v", checkSP, err)
	}

	// Owner Alice and Admin CAN change visibility on standalone Space.
	setUser(alice)
	var updated spaces.SpaceSummary
	decodeBody(t, doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+sp.ID, map[string]any{
		"visibility": "org",
	}), &updated)
	if updated.Visibility != spaces.VisibilityOrg {
		t.Fatalf("expected owner to widen visibility to org, got %q", updated.Visibility)
	}
	_ = adminUser

	// (b) Project Space rejects visibility mutations and direct DELETE.
	projSpaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Alice Project Space', '', 'private', false, true, 'project')`,
		projSpaceID, orgID, alice.ID,
	); err != nil {
		t.Fatalf("insert project space: %v", err)
	}

	setUser(alice)
	projVisResp := doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+projSpaceID, map[string]any{
		"visibility": "org",
	})
	if projVisResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 changing project space visibility, got %d body=%s", projVisResp.StatusCode, readBody(t, projVisResp))
	}
	_ = projVisResp.Body.Close()

	projDelResp := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+projSpaceID, nil)
	if projDelResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 directly deleting project space, got %d body=%s", projDelResp.StatusCode, readBody(t, projDelResp))
	}
	_ = projDelResp.Body.Close()

	// Project Space must still exist with original visibility='private'.
	projAfter, err := store.GetVisible(ctx, orgID, projSpaceID, alice.ID, false)
	if err != nil {
		t.Fatalf("project space should still exist: %v", err)
	}
	if projAfter.Visibility != spaces.VisibilityPrivate {
		t.Fatalf("project space invariants violated: %+v", projAfter)
	}
}

func TestSpaces_CanViewSpaceAndEventSnapshot(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, bob, adminUser := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	bobViewer := spaces.Viewer{OrgID: orgID, UserID: bob.ID, Email: bob.Email, Role: bob.Role}
	adminViewer := spaces.Viewer{OrgID: orgID, UserID: adminUser.ID, Email: adminUser.Email, Role: adminUser.Role}

	standalone, err := svc.CreateSpace(ctx, aliceViewer, "Standalone", "", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	projSpaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Proj Workspace', '', 'private', false, true, 'project')`,
		projSpaceID, orgID, alice.ID,
	); err != nil {
		t.Fatalf("insert project space: %v", err)
	}
	if _, err := svc.CreateFolder(ctx, aliceViewer, projSpaceID, nil, "Specs"); err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	projDoc, err := svc.CreateMarkdownDocument(ctx, aliceViewer, projSpaceID, spaces.CreateMarkdownInput{
		Title:   "Plan",
		Content: "# Plan\n\nLive markdown snapshot body.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}

	sharedStandalone, err := svc.CreateSpace(ctx, aliceViewer, "Shared Standalone", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace(shared): %v", err)
	}

	// CanViewSpace checks both standalone and project spaces properly.
	// Unshared private standalone spaces are strictly invisible to non-owners, including Org admins.
	for _, tc := range []struct {
		name    string
		userID  string
		isAdmin bool
		spaceID string
		want    bool
	}{
		{"standalone owner", alice.ID, false, standalone.ID, true},
		{"standalone unshared private admin denied", adminUser.ID, true, standalone.ID, false},
		{"standalone shared admin allowed", adminUser.ID, true, sharedStandalone.ID, true},
		{"standalone outsider", bob.ID, false, standalone.ID, false},
		{"project owner", alice.ID, false, projSpaceID, true},
		{"project admin denied", adminUser.ID, true, projSpaceID, false},
		{"project outsider denied", bob.ID, false, projSpaceID, false},
	} {
		got, err := svc.CanViewSpace(ctx, orgID, tc.userID, tc.isAdmin, tc.spaceID)
		if err != nil || got != tc.want {
			t.Fatalf("CanViewSpace(%s) = (%v, %v), want (%v, nil)", tc.name, got, err, tc.want)
		}
	}

	// BuildSpaceEventSnapshot for settings_updated.
	snap, err := svc.BuildSpaceEventSnapshot(ctx, adminViewer, "", "", "settings_updated")
	if err != nil || len(snap.Settings) == 0 {
		t.Fatalf("settings_updated snapshot = (%s, %v), want non-empty JSON", string(snap.Settings), err)
	}

	// BuildSpaceEventSnapshot for document_updated on Project Space includes space, doc, version, and markdown.
	snap, err = svc.BuildSpaceEventSnapshot(ctx, aliceViewer, projSpaceID, projDoc.ID, "document_updated")
	if err != nil {
		t.Fatalf("document_updated snapshot err: %v", err)
	}
	if len(snap.Space) == 0 || len(snap.Document) == 0 || len(snap.Version) == 0 ||
		snap.Markdown == nil || *snap.Markdown != "# Plan\n\nLive markdown snapshot body." {
		t.Fatalf("unexpected document_updated snapshot: space=%s doc=%s version=%s md=%v",
			string(snap.Space), string(snap.Document), string(snap.Version), snap.Markdown)
	}

	// Cleared/empty markdown document (0 bytes) produces non-nil *"" in BuildSpaceEventSnapshot.
	if _, err := svc.SaveMarkdownContent(ctx, aliceViewer, projSpaceID, projDoc.ID, spaces.SaveMarkdownInput{
		Content: "",
		Note:    "Clear body",
	}); err != nil {
		t.Fatalf("SaveMarkdownContent(empty): %v", err)
	}
	snap, err = svc.BuildSpaceEventSnapshot(ctx, aliceViewer, projSpaceID, projDoc.ID, "document_updated")
	if err != nil {
		t.Fatalf("document_updated(empty md) snapshot err: %v", err)
	}
	if snap.Markdown == nil || *snap.Markdown != "" {
		t.Fatalf("expected non-nil empty markdown snapshot for cleared doc, got %v", snap.Markdown)
	}

	// Converted non-markdown document (e.g. .xlsx with IsMarkdown=false and MarkdownS3Key set)
	// returns both version and converted markdown in BuildSpaceEventSnapshot.
	xlsxDocID := crypto.UUIDv7()
	xlsxVerID := crypto.UUIDv7()
	xlsxOrigKey := spaces.OriginalS3Key(orgID, projSpaceID, xlsxDocID, xlsxVerID, "budget.xlsx")
	xlsxMDKey := spaces.MarkdownS3Key(orgID, projSpaceID, xlsxDocID, xlsxVerID)
	convertedTable := "# Budget Q1\n\n| Item | Cost |\n|---|---|\n| Compute | $1200 |"
	if err := objStore.Put(ctx, xlsxOrigKey, []byte("PK\x03\x04fake-xlsx"), "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"); err != nil {
		t.Fatalf("put xlsx original: %v", err)
	}
	if err := objStore.Put(ctx, xlsxMDKey, []byte(convertedTable), "text/markdown"); err != nil {
		t.Fatalf("put xlsx converted md: %v", err)
	}
	xlsxDoc, xlsxVer, err := store.CreateDocumentVersion(ctx, spaces.CreateDocumentVersionInput{
		DocumentID:    xlsxDocID,
		VersionID:     xlsxVerID,
		OrgID:         orgID,
		SpaceID:       projSpaceID,
		Title:         "Budget Q1",
		Filename:      "budget.xlsx",
		ContentType:   "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		FileExt:       ".xlsx",
		IsMarkdown:    false,
		SizeBytes:     int64(len("PK\x03\x04fake-xlsx")),
		SHA256:        crypto.SHA256Hex([]byte("PK\x03\x04fake-xlsx")),
		OriginalS3Key: xlsxOrigKey,
		MarkdownS3Key: xlsxMDKey,
		Note:          "Initial spreadsheet upload",
		UserID:        alice.ID,
		InitialStatus: spaces.StatusReady,
	})
	if err != nil {
		t.Fatalf("CreateDocumentVersion(xlsx): %v", err)
	}
	snap, err = svc.BuildSpaceEventSnapshot(ctx, aliceViewer, projSpaceID, xlsxDoc.ID, "document_updated")
	if err != nil {
		t.Fatalf("document_updated(xlsx) snapshot err: %v", err)
	}
	if len(snap.Version) == 0 || !strings.Contains(string(snap.Version), xlsxVer.ID) {
		t.Fatalf("expected version %s on xlsx document_updated snapshot, got %s", xlsxVer.ID, string(snap.Version))
	}
	if snap.Markdown == nil || *snap.Markdown != convertedTable {
		t.Fatalf("expected converted markdown for non-markdown xlsx doc, got %v", snap.Markdown)
	}

	// Oversized converted markdown (> 512 KiB) is omitted cleanly (nil) while version is still included.
	bigMD := strings.Repeat("x", 512*1024+1)
	if err := objStore.Put(ctx, xlsxMDKey, []byte(bigMD), "text/markdown"); err != nil {
		t.Fatalf("put oversized xlsx md: %v", err)
	}
	snap, err = svc.BuildSpaceEventSnapshot(ctx, aliceViewer, projSpaceID, xlsxDoc.ID, "document_updated")
	if err != nil {
		t.Fatalf("document_updated(oversized xlsx) snapshot err: %v", err)
	}
	if len(snap.Version) == 0 || snap.Markdown != nil {
		t.Fatalf("expected version present and oversized markdown nil, got version=%s md=%v", string(snap.Version), snap.Markdown)
	}

	// BuildSpaceEventSnapshot for folder_updated includes space, folders, AND documents.
	snap, err = svc.BuildSpaceEventSnapshot(ctx, aliceViewer, projSpaceID, "", "folder_updated")
	if err != nil {
		t.Fatalf("folder_updated snapshot err: %v", err)
	}
	if len(snap.Space) == 0 || !strings.Contains(string(snap.Folders), `"Specs"`) {
		t.Fatalf("unexpected folder_updated snapshot: space=%s folders=%s", string(snap.Space), string(snap.Folders))
	}
	if !strings.Contains(string(snap.Documents), projDoc.ID) || !strings.Contains(string(snap.Documents), xlsxDoc.ID) {
		t.Fatalf("expected folder_updated snapshot documents to include space docs, got %s", string(snap.Documents))
	}

	// Invisible / missing space returns nil error and empty payloads.
	snap, err = svc.BuildSpaceEventSnapshot(ctx, bobViewer, projSpaceID, projDoc.ID, "document_updated")
	if err != nil || len(snap.Space) != 0 || len(snap.Document) != 0 || len(snap.Version) != 0 ||
		len(snap.Folders) != 0 || len(snap.Documents) != 0 || len(snap.Settings) != 0 || snap.Markdown != nil {
		t.Fatalf("expected empty nil-error snapshot for invisible space, got snap=%+v err=%v", snap, err)
	}
}

func TestSpaces_ReadDocumentMarkdownChunkZeroVsOmitted(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Chunk Range Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	doc, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Multi Chunk Guide",
		Content: "# Intro\n\nChunk zero alpha marker.\n\n## Second\n\nChunk one beta marker.\n\n## Third\n\nChunk two gamma marker.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}
	if doc.CurrentVersionID == nil {
		t.Fatalf("expected current_version_id")
	}
	// Replace with 3 explicit deterministic chunks so chunk 0 vs chunk 1 vs chunk 2 is unambiguous.
	if err := store.ReplaceDocumentChunks(ctx, orgID, sp.ID, doc.ID, *doc.CurrentVersionID, doc.SHA256, []spaces.ChunkDraft{
		{ChunkIndex: 0, HeadingPath: "Intro", Content: "Chunk zero alpha marker."},
		{ChunkIndex: 1, HeadingPath: "Second", Content: "Chunk one beta marker."},
		{ChunkIndex: 2, HeadingPath: "Third", Content: "Chunk two gamma marker."},
	}, 1, "", 0); err != nil {
		t.Fatalf("ReplaceDocumentChunks: %v", err)
	}

	// Explicit start_chunk=0, end_chunk=0 returns ONLY chunk 0 with end_chunk == 0.
	zero := 0
	onlyZero, err := svc.ReadDocumentMarkdown(ctx, orgID, alice.ID, false, doc.ID, &zero, &zero, 4000)
	if err != nil {
		t.Fatalf("ReadDocumentMarkdown(0,0): %v", err)
	}
	if onlyZero.StartChunk != 0 || onlyZero.EndChunk != 0 {
		t.Fatalf("expected StartChunk=0 EndChunk=0, got %d..%d", onlyZero.StartChunk, onlyZero.EndChunk)
	}
	if !strings.Contains(onlyZero.Content, "Chunk zero alpha marker.") {
		t.Fatalf("expected chunk 0 content, got %q", onlyZero.Content)
	}
	if strings.Contains(onlyZero.Content, "Chunk one beta marker.") || strings.Contains(onlyZero.Content, "Chunk two gamma marker.") {
		t.Fatalf("start_chunk=0,end_chunk=0 must not return subsequent chunks: %q", onlyZero.Content)
	}

	// Store.ListChunks with &0, &0 also returns strictly chunk 0.
	chunksZero, err := store.ListChunks(ctx, orgID, doc.ID, &zero, &zero, 50)
	if err != nil {
		t.Fatalf("ListChunks(0,0): %v", err)
	}
	if len(chunksZero) != 1 || chunksZero[0].ChunkIndex != 0 {
		t.Fatalf("expected only chunk 0 from ListChunks(&0,&0), got %+v", chunksZero)
	}

	// Omitted bounds (nil, nil) returns the full document.
	fullDoc, err := svc.ReadDocumentMarkdown(ctx, orgID, alice.ID, false, doc.ID, nil, nil, 4000)
	if err != nil {
		t.Fatalf("ReadDocumentMarkdown(nil,nil): %v", err)
	}
	if fullDoc.StartChunk != 0 || fullDoc.EndChunk != 2 {
		t.Fatalf("expected full doc range 0..2, got %d..%d", fullDoc.StartChunk, fullDoc.EndChunk)
	}
	if !strings.Contains(fullDoc.Content, "Chunk zero alpha marker.") || !strings.Contains(fullDoc.Content, "Chunk two gamma marker.") {
		t.Fatalf("expected full document content, got %q", fullDoc.Content)
	}
}

func TestSpaces_AssetStorageQuota(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	quotaBytes := int64(200)
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy:    &membersPolicy,
		StorageQuotaBytes: &quotaBytes,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Quota Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}

	// Minimal valid PNG bytes (~90 bytes) fits under 200-byte org quota.
	pngPrefix := []byte("\x89PNG\r\n\x1a\n")
	smallPNG := append(append([]byte{}, pngPrefix...), bytes.Repeat([]byte("a"), 80)...)
	asset1, err := svc.UploadAsset(ctx, aliceViewer, sp.ID, "", "small.png", "image/png", smallPNG)
	if err != nil {
		t.Fatalf("UploadAsset(small): %v", err)
	}

	// OrgStorageUsageBytes must include space_assets.
	used, err := store.OrgStorageUsageBytes(ctx, orgID)
	if err != nil {
		t.Fatalf("OrgStorageUsageBytes: %v", err)
	}
	if used != int64(len(smallPNG)) {
		t.Fatalf("expected OrgStorageUsageBytes=%d (counting asset %s), got %d", len(smallPNG), asset1.ID, used)
	}

	// Second asset pushing total over 200 bytes must be rejected with 413 before writing to S3.
	overQuotaPNG := append(append([]byte{}, pngPrefix...), bytes.Repeat([]byte("b"), 140)...)
	_, err = svc.UploadAsset(ctx, aliceViewer, sp.ID, "", "over.png", "image/png", overQuotaPNG)
	if err == nil {
		t.Fatalf("expected UploadAsset over org quota to fail")
	}
	var apiErr *spaces.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 APIError for quota exceeded, got %v", err)
	}

	// Usage must remain unchanged after rejected upload.
	usedAfter, err := store.OrgStorageUsageBytes(ctx, orgID)
	if err != nil {
		t.Fatalf("OrgStorageUsageBytes after rejection: %v", err)
	}
	if usedAfter != used {
		t.Fatalf("expected storage usage to remain %d after rejected asset, got %d", used, usedAfter)
	}
}

func TestSpaces_VectorSearchFiltersByEmbeddingModel(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Model Filter Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	docA, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Model A Note",
		Content: "# Model A\n\nQuantum flux capacitor calibration guide.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}
	if docA.CurrentVersionID == nil {
		t.Fatalf("expected current_version_id")
	}

	// Embed docA's chunk with "model-a" (4 dimensions).
	vec := []float32{0.9, 0.1, 0.0, 0.0}
	if err := store.ReplaceDocumentChunks(ctx, orgID, sp.ID, docA.ID, *docA.CurrentVersionID, docA.SHA256, []spaces.ChunkDraft{
		{
			ChunkIndex:  0,
			HeadingPath: "Model A",
			Content:     "Quantum flux capacitor calibration guide.",
			Embedding:   vec,
		},
	}, 1, "model-a", 4); err != nil {
		t.Fatalf("ReplaceDocumentChunks(model-a): %v", err)
	}

	// Verify stored chunk metadata carries model-a and dims=4.
	storedChunks, err := store.ListChunks(ctx, orgID, docA.ID, nil, nil, 10)
	if err != nil || len(storedChunks) != 1 || storedChunks[0].EmbeddingModel != "model-a" || storedChunks[0].EmbeddingDims != 4 {
		t.Fatalf("unexpected stored chunks: %+v err=%v", storedChunks, err)
	}

	// Hybrid search with "model-b" still matches lexically via FTS even though vector candidates exclude model-a.
	hybridB, err := store.Search(ctx, orgID, alice.ID, false, spaces.SearchRequest{
		Query:    "quantum flux capacitor",
		SpaceIDs: []string{sp.ID},
		Mode:     "hybrid",
	}, vec, "model-b")
	if err != nil {
		t.Fatalf("store.Search(hybrid, model-b): %v", err)
	}
	if len(hybridB.Hits) != 1 || hybridB.Hits[0].DocumentID != docA.ID || hybridB.Hits[0].MatchMode != "fts" {
		t.Fatalf("expected 1 FTS-only hit in hybrid search with mismatched embedding model, got %+v", hybridB.Hits)
	}

	if store.HasVectorExtension(ctx) {
		// Vector-only search with "model-b" (same 4 dimensions!) must exclude "model-a" chunks.
		vecOnlyB, err := store.Search(ctx, orgID, alice.ID, false, spaces.SearchRequest{
			Query:    "completely unrelated semantic probe",
			SpaceIDs: []string{sp.ID},
			Mode:     "vector",
		}, vec, "model-b")
		if err != nil {
			t.Fatalf("store.Search(vector, model-b): %v", err)
		}
		if len(vecOnlyB.Hits) != 0 {
			t.Fatalf("expected 0 vector hits when searching with model-b against model-a chunks, got %+v", vecOnlyB.Hits)
		}

		// Vector-only search with matching "model-a" finds the chunk.
		vecOnlyA, err := store.Search(ctx, orgID, alice.ID, false, spaces.SearchRequest{
			Query:    "completely unrelated semantic probe",
			SpaceIDs: []string{sp.ID},
			Mode:     "vector",
		}, vec, "model-a")
		if err != nil {
			t.Fatalf("store.Search(vector, model-a): %v", err)
		}
		if len(vecOnlyA.Hits) != 1 || vecOnlyA.Hits[0].DocumentID != docA.ID {
			t.Fatalf("expected 1 vector hit with model-a, got %+v", vecOnlyA.Hits)
		}
	} else {
		// Verify the exact embedding_model filter predicate against live Postgres rows even when pgvector is absent.
		var countModelB, countModelA int
		if err := pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM space_chunks c
			 WHERE c.org_id = $1::uuid AND c.document_id = $2::uuid
			   AND c.embedding_dims = $3
			   AND ($4::text = '' OR c.embedding_model = $4::text)`,
			orgID, docA.ID, 4, "model-b",
		).Scan(&countModelB); err != nil {
			t.Fatalf("query model-b filter: %v", err)
		}
		if err := pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM space_chunks c
			 WHERE c.org_id = $1::uuid AND c.document_id = $2::uuid
			   AND c.embedding_dims = $3
			   AND ($4::text = '' OR c.embedding_model = $4::text)`,
			orgID, docA.ID, 4, "model-a",
		).Scan(&countModelA); err != nil {
			t.Fatalf("query model-a filter: %v", err)
		}
		if countModelB != 0 || countModelA != 1 {
			t.Fatalf("expected model filter counts (model-b=0, model-a=1), got (%d, %d)", countModelB, countModelA)
		}
	}
}

func TestSpaces_SaveMarkdownExpectedVersionNumConflict(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Concurrency Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	docV1, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Spec",
		Content: "Initial v1 body",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}

	// Advance document to v2.
	v1 := docV1.CurrentVersionNum
	docV2, err := svc.SaveMarkdownContent(ctx, aliceViewer, sp.ID, docV1.ID, spaces.SaveMarkdownInput{
		Content:            "Updated v2 body",
		Note:               "v2",
		ExpectedVersionNum: &v1,
	})
	if err != nil {
		t.Fatalf("SaveMarkdownContent(v1->v2): %v", err)
	}
	if docV2.CurrentVersionNum != 2 {
		t.Fatalf("expected current_version_num=2, got %d", docV2.CurrentVersionNum)
	}

	// 1. Stale expected_version_num with expected_updated_at omitted returns ErrConflict (409).
	_, err = svc.SaveMarkdownContent(ctx, aliceViewer, sp.ID, docV1.ID, spaces.SaveMarkdownInput{
		Content:            "Stale write without updated_at",
		ExpectedVersionNum: &v1,
	})
	if !errors.Is(err, spaces.ErrConflict) {
		t.Fatalf("expected ErrConflict for stale expected_version_num (omitted updated_at), got %v", err)
	}
	var apiErr *spaces.APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus() != http.StatusConflict {
		t.Fatalf("expected HTTP 409 APIError, got %v", err)
	}

	// 2. Stale expected_version_num with stale expected_updated_at also returns ErrConflict (409).
	staleUpdatedAt := docV1.UpdatedAt
	_, err = svc.SaveMarkdownContent(ctx, aliceViewer, sp.ID, docV1.ID, spaces.SaveMarkdownInput{
		Content:            "Stale write with stale updated_at",
		ExpectedUpdatedAt:  &staleUpdatedAt,
		ExpectedVersionNum: &v1,
	})
	if !errors.Is(err, spaces.ErrConflict) {
		t.Fatalf("expected ErrConflict for stale expected_version_num + stale expected_updated_at, got %v", err)
	}

	// 3. Stale expected_version_num checked inside FOR UPDATE in store.CreateDocumentVersion and CoalesceLatestMarkdownVersion.
	_, _, err = store.CreateDocumentVersion(ctx, spaces.CreateDocumentVersionInput{
		DocumentID:         docV1.ID,
		OrgID:              orgID,
		SpaceID:            sp.ID,
		Title:              docV2.Title,
		Filename:           docV2.Filename,
		ContentType:        "text/markdown; charset=utf-8",
		FileExt:            ".md",
		IsMarkdown:         true,
		SizeBytes:          4,
		SHA256:             crypto.SHA256Hex([]byte("test")),
		OriginalS3Key:      "unused-orig",
		MarkdownS3Key:      "unused-md",
		UserID:             alice.ID,
		ExpectedVersionNum: &v1,
	})
	if !errors.Is(err, spaces.ErrConflict) {
		t.Fatalf("expected store.CreateDocumentVersion to return ErrConflict on stale ExpectedVersionNum, got %v", err)
	}
	_, _, _, err = store.CoalesceLatestMarkdownVersion(
		ctx, orgID, sp.ID, docV2.ID, *docV2.CurrentVersionID,
		docV2.Title, docV2.Filename, "text/markdown; charset=utf-8",
		4, crypto.SHA256Hex([]byte("test")), "unused-orig", "unused-md", alice.ID,
		&v1,
		nil,
	)
	if !errors.Is(err, spaces.ErrConflict) {
		t.Fatalf("expected store.CoalesceLatestMarkdownVersion to return ErrConflict on stale ExpectedVersionNum, got %v", err)
	}

	// 3b. Stale expected_updated_at checked inside FOR UPDATE in CoalesceLatestMarkdownVersion (same version_num & versionID).
	v2 := docV2.CurrentVersionNum
	origUpdatedAt := docV2.UpdatedAt
	coalesced, _, _, err := store.CoalesceLatestMarkdownVersion(
		ctx, orgID, sp.ID, docV2.ID, *docV2.CurrentVersionID,
		docV2.Title, docV2.Filename, "text/markdown; charset=utf-8",
		4, crypto.SHA256Hex([]byte("tab1")), "unused-orig-1", "unused-md-1", alice.ID,
		&v2,
		&origUpdatedAt,
	)
	if err != nil {
		t.Fatalf("first coalescing write with matching expected_updated_at failed: %v", err)
	}
	if coalesced.UpdatedAt == origUpdatedAt {
		t.Fatalf("expected coalesced updated_at to advance past %s, got %s", origUpdatedAt, coalesced.UpdatedAt)
	}
	_, _, _, err = store.CoalesceLatestMarkdownVersion(
		ctx, orgID, sp.ID, docV2.ID, *docV2.CurrentVersionID,
		docV2.Title, docV2.Filename, "text/markdown; charset=utf-8",
		4, crypto.SHA256Hex([]byte("tab2")), "unused-orig-2", "unused-md-2", alice.ID,
		&v2,
		&origUpdatedAt,
	)
	if !errors.Is(err, spaces.ErrConflict) {
		t.Fatalf("expected second coalescing write with stale expected_updated_at to return ErrConflict, got %v", err)
	}

	// 3c. RestoreVersion enforces org storage quota before copying objects.
	usedBefore, err := store.OrgStorageUsageBytes(ctx, orgID)
	if err != nil {
		t.Fatalf("OrgStorageUsageBytes: %v", err)
	}
	adminViewer := aliceViewer
	adminViewer.Role = "admin"
	tightQuota := usedBefore
	if _, err := svc.UpdateOrgSettings(ctx, adminViewer, spaces.UpdateOrgSettingsInput{
		StorageQuotaBytes: &tightQuota,
	}); err != nil {
		t.Fatalf("UpdateOrgSettings tight quota: %v", err)
	}
	if _, err := svc.RestoreVersion(ctx, aliceViewer, sp.ID, docV1.ID, *docV1.CurrentVersionID); err == nil {
		t.Fatalf("expected RestoreVersion to fail when org storage quota is reached")
	}
	unlimitedQuota := int64(0)
	if _, err := svc.UpdateOrgSettings(ctx, adminViewer, spaces.UpdateOrgSettingsInput{
		StorageQuotaBytes: &unlimitedQuota,
	}); err != nil {
		t.Fatalf("UpdateOrgSettings reset quota: %v", err)
	}

	// 4. HTTP PUT /api/v1/spaces/{id}/documents/{docId}/content parses expected_version_num and returns 409 on stale version.
	requireAlice := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), alice)))
		})
	}
	handler := spaces.NewHandler(svc, requireAlice, requireAlice)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/spaces/"+sp.ID+"/documents/"+docV1.ID+"/content",
		strings.NewReader(`{"content":"Stale HTTP publish","expected_version_num":1}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected HTTP 409 for stale expected_version_num, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. HTTP PUT with current expected_version_num=2 succeeds and advances to v3.
	reqOK := httptest.NewRequest(http.MethodPut, "/api/v1/spaces/"+sp.ID+"/documents/"+docV1.ID+"/content",
		strings.NewReader(`{"content":"Fresh HTTP publish","note":"v3","expected_version_num":2}`))
	reqOK.Header.Set("Content-Type", "application/json")
	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for matching expected_version_num=2, got %d body=%s", recOK.Code, recOK.Body.String())
	}
	var updatedDoc spaces.SpaceDocument
	if err := json.Unmarshal(recOK.Body.Bytes(), &updatedDoc); err != nil {
		t.Fatalf("decode updated doc: %v", err)
	}
	if updatedDoc.CurrentVersionNum != 3 {
		t.Fatalf("expected current_version_num=3, got %d", updatedDoc.CurrentVersionNum)
	}
}

func TestSpaces_PDFNativeFallbackPageTreeNumbering(t *testing.T) {
	ctx := context.Background()
	conv := spaces.NewConverter("", nil)

	// Compress stream 2 of page 2 to verify both uncompressed and FlateDecode streams are joined.
	var zbuf bytes.Buffer
	zw := zlib.NewWriter(&zbuf)
	_, _ = zw.Write([]byte("BT /F1 12 Tf (World) Tj ET"))
	_ = zw.Close()

	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	pdf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	pdf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>\nendobj\n")
	// Page 1: blank page with an empty content stream.
	pdf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /Contents 5 0 R >>\nendobj\n")
	// Page 2: two content streams ("Hello " uncompressed + "World" FlateDecode).
	pdf.WriteString("4 0 obj\n<< /Type /Page /Parent 2 0 R /Contents [6 0 R 7 0 R] >>\nendobj\n")
	pdf.WriteString("5 0 obj\n<< /Length 0 >>\nstream\nendstream\nendobj\n")
	pdf.WriteString("6 0 obj\n<< /Length 27 >>\nstream\nBT /F1 12 Tf (Hello ) Tj ET\nendstream\nendobj\n")
	fmt.Fprintf(&pdf, "7 0 obj\n<< /Length %d /Filter /FlateDecode >>\nstream\n", zbuf.Len())
	pdf.Write(zbuf.Bytes())
	pdf.WriteString("\nendstream\nendobj\n")
	pdf.WriteString("trailer\n<< /Root 1 0 R >>\n%%EOF\n")

	res, err := conv.Convert(ctx, "org", "u", "two-page.pdf", "application/pdf", pdf.Bytes(), "")
	if err != nil {
		t.Fatalf("Convert(two-page.pdf): %v", err)
	}
	if res.PageCount != 2 {
		t.Fatalf("expected PageCount=2, got %d (md=%q)", res.PageCount, res.Markdown)
	}
	if !strings.Contains(res.Markdown, "<!-- page: 2 -->") {
		t.Fatalf("expected output to contain <!-- page: 2 -->, got %q", res.Markdown)
	}
	if !strings.Contains(res.Markdown, "Hello") || !strings.Contains(res.Markdown, "World") {
		t.Fatalf("expected output to contain both Hello and World, got %q", res.Markdown)
	}
	if strings.Contains(res.Markdown, "<!-- page: 1 -->") || strings.Contains(res.Markdown, "<!-- page: 3 -->") {
		t.Fatalf("expected output NOT to contain page 1 or page 3 markers, got %q", res.Markdown)
	}
}

func TestSpaces_SingleCandidateRerankMinRelevanceCutoff(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()

	var crossScore float64 = 0.20
	reranker := &fakeReranker{
		score: func(_ string, _ int) float64 {
			return crossScore
		},
	}
	completer := &fakeCompleter{
		fn: func(_, _ string) (string, error) {
			return `{"scores":[{"index":0,"score":0.15}]}`, nil
		},
	}

	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil)).
		WithReranker(reranker).
		WithTextCompleter(completer)

	membersPolicy := spaces.CreationPolicyMembers
	rerankModel := "bge-reranker-v2"
	minScore := 0.60
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy:    &membersPolicy,
		RerankModelRoute:  &rerankModel,
		MinRelevanceScore: &minScore,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Single Candidate Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	if _, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Lonely Doc",
		Content: "Unique zebra quartz telemetry note.",
	}); err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}

	// 1. Cross-encoder reranker scores the lone candidate 0.20 (< 0.60) and drops it.
	res, err := svc.Search(ctx, aliceViewer, spaces.SearchRequest{
		Query:    "zebra quartz telemetry",
		SpaceIDs: []string{sp.ID},
		Mode:     "fts",
	})
	if err != nil {
		t.Fatalf("Search(cross-encoder below cutoff): %v", err)
	}
	if !strings.HasSuffix(res.Mode, "+rerank") {
		t.Fatalf("expected +rerank mode for single candidate with min_relevance_score>0, got %q", res.Mode)
	}
	if len(res.Hits) != 0 || res.Total != 0 {
		t.Fatalf("expected lone candidate below cutoff to be dropped, got %d hits (%+v)", len(res.Hits), res.Hits)
	}
	if reranker.calls == 0 {
		t.Fatalf("expected cross-encoder reranker to be invoked on single candidate")
	}

	// 2. When cross-encoder scores above cutoff (0.85 >= 0.60), the lone candidate is kept with rerank_score.
	crossScore = 0.85
	resKept, err := svc.Search(ctx, aliceViewer, spaces.SearchRequest{
		Query:    "zebra quartz telemetry",
		SpaceIDs: []string{sp.ID},
		Mode:     "fts",
	})
	if err != nil {
		t.Fatalf("Search(cross-encoder above cutoff): %v", err)
	}
	if len(resKept.Hits) != 1 || resKept.Hits[0].RerankScore == nil || math.Abs(*resKept.Hits[0].RerankScore-0.85) > 1e-6 {
		t.Fatalf("expected lone candidate above cutoff to be kept with rerank_score=0.85, got %+v", resKept.Hits)
	}

	// 3. LLM listwise fallback path also scores and drops the lone candidate when below cutoff.
	reranker.err = errors.New("rerank endpoint unavailable")
	resLLM, err := svc.Search(ctx, aliceViewer, spaces.SearchRequest{
		Query:    "zebra quartz telemetry",
		SpaceIDs: []string{sp.ID},
		Mode:     "fts",
	})
	if err != nil {
		t.Fatalf("Search(LLM fallback below cutoff): %v", err)
	}
	if !strings.HasSuffix(resLLM.Mode, "+rerank") {
		t.Fatalf("expected +rerank mode on LLM fallback, got %q", resLLM.Mode)
	}
	if len(resLLM.Hits) != 0 || resLLM.Total != 0 {
		t.Fatalf("expected lone candidate below LLM cutoff to be dropped, got %+v", resLLM.Hits)
	}
	if completer.calls == 0 {
		t.Fatalf("expected LLM completer to be invoked on single candidate fallback")
	}
}

func TestConverter_HTMLSafeLinkSchemes(t *testing.T) {
	conv := spaces.NewConverter("", nil)
	ctx := context.Background()

	htmlDoc := `<html><body>
<p><a href="https://example.com/docs">HTTPS Link</a></p>
<p><a href="http://example.org/info">HTTP Link</a></p>
<p><a href="mailto:alice@example.com">Mail Link</a></p>
<p><a href="tel:+15551234">Tel Link</a></p>
<p><a href="/relative/path">Root Relative</a></p>
<p><a href="#section-1">Fragment Link</a></p>
<p><a href="docs/guide.html">Bare Relative</a></p>
<p><a href="javascript:alert(1)">JS Link</a></p>
<p><a href="  JaVa&#x09;ScRiPt:alert(2)">Obfuscated JS</a></p>
<p><a href="data:text/html,&lt;script&gt;alert(1)&lt;/script&gt;">Data Link</a></p>
<p><a href="vbscript:msgbox(1)">VBS Link</a></p>
<p><a href="//evil.example.com/phish">Proto Relative</a></p>
<p><a href="file:///etc/passwd">File Link</a></p>
</body></html>`

	res, err := conv.Convert(ctx, "org", "u", "links.html", "text/html", []byte(htmlDoc), "")
	if err != nil {
		t.Fatalf("html convert: %v", err)
	}

	allowed := []string{
		"[HTTPS Link](https://example.com/docs)",
		"[HTTP Link](http://example.org/info)",
		"[Mail Link](mailto:alice@example.com)",
		"[Tel Link](tel:+15551234)",
		"[Root Relative](/relative/path)",
		"[Fragment Link](#section-1)",
		"[Bare Relative](docs/guide.html)",
	}
	for _, want := range allowed {
		if !strings.Contains(res.Markdown, want) {
			t.Fatalf("expected safe link %q in markdown:\n%s", want, res.Markdown)
		}
	}

	blockedLabels := []string{"JS Link", "Obfuscated JS", "Data Link", "VBS Link", "Proto Relative", "File Link"}
	for _, label := range blockedLabels {
		if !strings.Contains(res.Markdown, label) {
			t.Fatalf("expected plain text label %q preserved in markdown:\n%s", label, res.Markdown)
		}
		if strings.Contains(res.Markdown, "["+label+"](") {
			t.Fatalf("expected unsafe link for %q to be stripped, got:\n%s", label, res.Markdown)
		}
	}
	for _, forbidden := range []string{"javascript:", "data:text/html", "vbscript:", "file:///etc/passwd", "evil.example.com"} {
		if strings.Contains(strings.ToLower(res.Markdown), forbidden) {
			t.Fatalf("unexpected unsafe URL substring %q in markdown:\n%s", forbidden, res.Markdown)
		}
	}
}

func TestConverter_XLSXReorderedSheetRelationships(t *testing.T) {
	conv := spaces.NewConverter("", nil)
	ctx := context.Background()

	xlsxBytes := makeZipBytes(t, map[string]string{
		"xl/workbook.xml": `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets>
    <sheet name="Costs" sheetId="2" r:id="rId2"/>
    <sheet name="Revenue" sheetId="1" r:id="rId1"/>
  </sheets>
</workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="/xl/worksheets/sheet1.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/>
</Relationships>`,
		"xl/sharedStrings.xml": `<sst><si><t>Category</t></si><si><t>CostsValue</t></si><si><t>RevenueValue</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData>
  <row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>2</v></c></row>
</sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml": `<worksheet><sheetData>
  <row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row>
</sheetData></worksheet>`,
	})

	res, err := conv.Convert(ctx, "org", "u", "reordered.xlsx", "", xlsxBytes, "")
	if err != nil {
		t.Fatalf("xlsx convert: %v", err)
	}
	if res.PageCount != 2 {
		t.Fatalf("expected 2 sheets, got %d", res.PageCount)
	}

	costsIdx := strings.Index(res.Markdown, "## Costs")
	revIdx := strings.Index(res.Markdown, "## Revenue")
	if costsIdx < 0 || revIdx < 0 || costsIdx >= revIdx {
		t.Fatalf("expected '## Costs' before '## Revenue' in tab order:\n%s", res.Markdown)
	}
	costsSection := res.Markdown[costsIdx:revIdx]
	revSection := res.Markdown[revIdx:]
	if !strings.Contains(costsSection, "CostsValue") || strings.Contains(costsSection, "RevenueValue") {
		t.Fatalf("expected CostsValue under ## Costs:\n%s", costsSection)
	}
	if !strings.Contains(revSection, "RevenueValue") || strings.Contains(revSection, "CostsValue") {
		t.Fatalf("expected RevenueValue under ## Revenue:\n%s", revSection)
	}
}

func TestChunkMarkdown_PreservesHTMLCommentsInCode(t *testing.T) {
	md := strings.Join([]string{
		"# Billing Template",
		"",
		"<!-- strip top-level prose comment -->",
		"Use `<!-- inline -->` as a marker in templates.",
		"",
		"<!--",
		"strip multi-line prose comment",
		"-->",
		"",
		"```html",
		"<!-- Keep billing id -->",
		"<div>hi</div>",
		"```",
	}, "\n")

	chunks, _ := spaces.ChunkMarkdown(md, "Billing Template")
	if len(chunks) == 0 {
		t.Fatalf("expected at least 1 chunk")
	}

	var allContent, allParent strings.Builder
	for _, c := range chunks {
		allContent.WriteString(c.Content)
		allContent.WriteByte('\n')
		allParent.WriteString(c.ParentContent)
		allParent.WriteByte('\n')
	}

	for label, text := range map[string]string{"content": allContent.String(), "parent_content": allParent.String()} {
		for _, want := range []string{"<!-- Keep billing id -->", "<div>hi</div>", "`<!-- inline -->`"} {
			if !strings.Contains(text, want) {
				t.Fatalf("expected %s to preserve %q, got:\n%s", label, want, text)
			}
		}
		for _, forbidden := range []string{"strip top-level prose comment", "strip multi-line prose comment"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("expected %s to strip prose comment %q, got:\n%s", label, forbidden, text)
			}
		}
	}
}

func TestStore_ConcurrentOppositeFolderMovesNoCycle(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)

	sp, err := store.Create(ctx, orgID, alice.ID, "Concurrent Folder Moves", "", spaces.VisibilityOrg, true)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	runRace := func(name string, moveAIntoB, moveBIntoA func(aID, bID string) error) {
		t.Helper()
		for round := 0; round < 5; round++ {
			folderA, err := store.CreateFolder(ctx, orgID, sp.ID, nil, fmt.Sprintf("%s-A-%d", name, round), alice.ID)
			if err != nil {
				t.Fatalf("create folder A: %v", err)
			}
			folderB, err := store.CreateFolder(ctx, orgID, sp.ID, nil, fmt.Sprintf("%s-B-%d", name, round), alice.ID)
			if err != nil {
				t.Fatalf("create folder B: %v", err)
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			errs := make([]error, 2)
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				errs[0] = moveAIntoB(folderA.ID, folderB.ID)
			}()
			go func() {
				defer wg.Done()
				<-start
				errs[1] = moveBIntoA(folderA.ID, folderB.ID)
			}()
			close(start)
			wg.Wait()

			succeeded := 0
			for _, e := range errs {
				if e == nil {
					succeeded++
				}
			}
			if succeeded > 1 {
				t.Fatalf("%s round %d: expected at most 1 move to succeed, got both nil errors", name, round)
			}

			gotA, err := store.GetFolder(ctx, orgID, sp.ID, folderA.ID)
			if err != nil {
				t.Fatalf("GetFolder A: %v", err)
			}
			gotB, err := store.GetFolder(ctx, orgID, sp.ID, folderB.ID)
			if err != nil {
				t.Fatalf("GetFolder B: %v", err)
			}
			aUnderB := gotA.ParentID != nil && *gotA.ParentID == folderB.ID
			bUnderA := gotB.ParentID != nil && *gotB.ParentID == folderA.ID
			if aUnderB && bUnderA {
				t.Fatalf("%s round %d: folder cycle formed between %s and %s", name, round, folderA.ID, folderB.ID)
			}
			if _, err := store.GetFolderPath(ctx, orgID, sp.ID, folderA.ID); err != nil {
				t.Fatalf("GetFolderPath A: %v", err)
			}
			if _, err := store.GetFolderPath(ctx, orgID, sp.ID, folderB.ID); err != nil {
				t.Fatalf("GetFolderPath B: %v", err)
			}
		}
	}

	runRace("UpdateFolder",
		func(aID, bID string) error {
			_, err := store.UpdateFolder(ctx, orgID, sp.ID, aID, nil, &bID, true)
			return err
		},
		func(aID, bID string) error {
			_, err := store.UpdateFolder(ctx, orgID, sp.ID, bID, nil, &aID, true)
			return err
		},
	)

	runRace("ReorderTreeItem",
		func(aID, bID string) error {
			return store.ReorderTreeItem(ctx, orgID, sp.ID, alice.ID, "folder", aID, &bID, []string{aID})
		},
		func(aID, bID string) error {
			return store.ReorderTreeItem(ctx, orgID, sp.ID, alice.ID, "folder", bID, &aID, []string{bID})
		},
	)

	runRace("Mixed",
		func(aID, bID string) error {
			_, err := store.UpdateFolder(ctx, orgID, sp.ID, aID, nil, &bID, true)
			return err
		},
		func(aID, bID string) error {
			return store.ReorderTreeItem(ctx, orgID, sp.ID, alice.ID, "folder", bID, &aID, []string{bID})
		},
	)
}

type failingDeleteS3Store struct {
	*s3.MemoryStore
	err error
}

func (f *failingDeleteS3Store) Delete(_ context.Context, _ string) error {
	return f.err
}

type captureLogHandler struct {
	mu      sync.Mutex
	records []map[string]string
	done    chan struct{}
}

func (h *captureLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	rec := map[string]string{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool {
		rec[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
	select {
	case h.done <- struct{}{}:
	default:
	}
	return nil
}
func (h *captureLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureLogHandler) WithGroup(_ string) slog.Handler      { return h }

func TestService_PurgeObjectKeysSanitizesLogValues(t *testing.T) {
	handler := &captureLogHandler{done: make(chan struct{}, 1)}
	objStore := &failingDeleteS3Store{
		MemoryStore: s3.NewMemoryStore(),
		err:         errors.New("delete failed\r\ninjected=true"),
	}
	svc := spaces.NewService(nil, objStore, spaces.NewConverter("", nil)).
		WithLogger(slog.New(handler))

	svc.PurgeObjectKeys(context.Background(), []string{"spaces/org/space/doc/ver/bad\r\nname.txt"})

	select {
	case <-handler.done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for purgeS3Keys warning log")
	}

	handler.mu.Lock()
	defer handler.mu.Unlock()
	if len(handler.records) == 0 {
		t.Fatal("expected at least 1 logged record")
	}
	rec := handler.records[0]
	for _, field := range []string{"key", "err"} {
		val := rec[field]
		if val == "" {
			t.Fatalf("expected non-empty %q log field, got %+v", field, rec)
		}
		if strings.ContainsAny(val, "\r\n") {
			t.Fatalf("expected %q log field to strip CR/LF, got %q", field, val)
		}
	}
}

func TestSpaces_ReindexStatusUpdatesPreserveDraftBaseline(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Reindex Baseline Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	doc, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Runbook",
		Content: "Initial published body",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}
	if doc.CurrentVersionID == nil {
		t.Fatal("expected current_version_id to be set")
	}

	initialUpdatedAt := doc.UpdatedAt
	draft, err := svc.SaveDocumentDraft(ctx, aliceViewer, sp.ID, doc.ID, spaces.SaveDraftInput{
		Title:          "Runbook",
		Content:        "Unpublished draft edits",
		BaseVersionNum: doc.CurrentVersionNum,
		BaseUpdatedAt:  initialUpdatedAt,
	})
	if err != nil {
		t.Fatalf("SaveDocumentDraft: %v", err)
	}
	if draft.BaseUpdatedAt != initialUpdatedAt {
		t.Fatalf("draft.BaseUpdatedAt = %q, want %q", draft.BaseUpdatedAt, initialUpdatedAt)
	}

	time.Sleep(5 * time.Millisecond)

	// Operational status transitions and reindexing must not advance space_documents.updated_at.
	if err := store.SetDocumentStatus(ctx, orgID, sp.ID, doc.ID, spaces.StatusEmbedding, "", nil, nil, *doc.CurrentVersionID); err != nil {
		t.Fatalf("SetDocumentStatus: %v", err)
	}
	if err := store.ReplaceDocumentChunks(ctx, orgID, sp.ID, doc.ID, *doc.CurrentVersionID, doc.SHA256, []spaces.ChunkDraft{
		{Content: "Initial published body", TokenCount: 3},
	}, 1, "", 0); err != nil {
		t.Fatalf("ReplaceDocumentChunks: %v", err)
	}

	afterReindex, err := svc.GetDocumentDetail(ctx, aliceViewer, sp.ID, doc.ID)
	if err != nil {
		t.Fatalf("GetDocumentDetail: %v", err)
	}
	if afterReindex.Document.UpdatedAt != initialUpdatedAt {
		t.Fatalf("document.UpdatedAt changed on reindex: got %q, want %q", afterReindex.Document.UpdatedAt, initialUpdatedAt)
	}

	// Publishing the draft against the saved baseline must still succeed without false conflict.
	vNum := draft.BaseVersionNum
	baseUpdatedAt := draft.BaseUpdatedAt
	published, err := svc.SaveMarkdownContent(ctx, aliceViewer, sp.ID, doc.ID, spaces.SaveMarkdownInput{
		Content:            draft.Content,
		Coalesce:           true,
		ExpectedVersionNum: &vNum,
		ExpectedUpdatedAt:  &baseUpdatedAt,
	})
	if err != nil {
		t.Fatalf("SaveMarkdownContent after reindex: %v", err)
	}
	if published.UpdatedAt == initialUpdatedAt {
		t.Fatalf("expected coalesced publish to advance UpdatedAt beyond %q", initialUpdatedAt)
	}
}

func TestSpaces_ReadDocumentMarkdownHistoricalVersion(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, _, _ := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "History Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	docV1, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Changelog",
		Content: "# Version 1\nOriginal content",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument: %v", err)
	}
	v1Num := docV1.CurrentVersionNum
	docV2, err := svc.SaveMarkdownContent(ctx, aliceViewer, sp.ID, docV1.ID, spaces.SaveMarkdownInput{
		Content:            "# Version 2\nUpdated content",
		Note:               "v2 checkpoint",
		ExpectedVersionNum: &v1Num,
	})
	if err != nil {
		t.Fatalf("SaveMarkdownContent: %v", err)
	}
	if docV2.CurrentVersionNum != 2 {
		t.Fatalf("expected v2, got %d", docV2.CurrentVersionNum)
	}

	// Reading without version returns latest (v2).
	latest, err := svc.ReadDocumentMarkdownVersion(ctx, orgID, alice.ID, false, docV1.ID, 0, nil, nil, 200000)
	if err != nil {
		t.Fatalf("ReadDocumentMarkdownVersion(latest): %v", err)
	}
	if latest.VersionNum != 2 || !strings.Contains(latest.Content, "Version 2") {
		t.Fatalf("expected v2 content, got v%d %q", latest.VersionNum, latest.Content)
	}

	// Reading explicit version=1 returns historical v1 content.
	hist, err := svc.ReadDocumentMarkdownVersion(ctx, orgID, alice.ID, false, docV1.ID, 1, nil, nil, 200000)
	if err != nil {
		t.Fatalf("ReadDocumentMarkdownVersion(v1): %v", err)
	}
	if hist.VersionNum != 1 || !strings.Contains(hist.Content, "Version 1") || strings.Contains(hist.Content, "Version 2") {
		t.Fatalf("expected v1 content, got v%d %q", hist.VersionNum, hist.Content)
	}

	// Missing version returns 404 APIError.
	var apiErr *spaces.APIError
	if _, err := svc.ReadDocumentMarkdownVersion(ctx, orgID, alice.ID, false, docV1.ID, 99, nil, nil, 200000); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 APIError for version 99, got %v", err)
	}
}

func TestSpaces_UnsharedPrivateHiddenFromAdmin(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID, alice, bob, adminUser := seedLibraryUsers(t, pool)
	store := spaces.NewStore(pool)
	objStore := s3.NewMemoryStore()
	svc := spaces.NewService(store, objStore, spaces.NewConverter("", nil))

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	adminViewer := spaces.Viewer{OrgID: orgID, UserID: adminUser.ID, Email: adminUser.Email, Role: adminUser.Role}

	// Alice creates three standalone Spaces:
	// 1. Unshared private Space
	// 2. Private Space shared with Bob via space_access (not directly with admin)
	// 3. Org-wide Space
	privSpace, err := svc.CreateSpace(ctx, aliceViewer, "Alice Secret Notes", "Unshared", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace(private): %v", err)
	}
	grantSpace, err := svc.CreateSpace(ctx, aliceViewer, "Alice Shared With Bob", "Granted", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace(grant): %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_access (space_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'read')`,
		grantSpace.ID, bob.ID,
	); err != nil {
		t.Fatalf("grant bob read on grantSpace: %v", err)
	}
	orgSpace, err := svc.CreateSpace(ctx, aliceViewer, "Alice Org Space", "Org-wide", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace(org): %v", err)
	}

	// Add searchable documents to each space.
	if _, err := svc.CreateMarkdownDocument(ctx, aliceViewer, privSpace.ID, spaces.CreateMarkdownInput{
		Title:   "Secret Doc",
		Content: "unsharedprivatetoken999 secret content",
	}); err != nil {
		t.Fatalf("CreateMarkdownDocument(priv): %v", err)
	}
	if _, err := svc.CreateMarkdownDocument(ctx, aliceViewer, grantSpace.ID, spaces.CreateMarkdownInput{
		Title:   "Grant Doc",
		Content: "sharedgranttoken999 shared content",
	}); err != nil {
		t.Fatalf("CreateMarkdownDocument(grant): %v", err)
	}
	if _, err := svc.CreateMarkdownDocument(ctx, aliceViewer, orgSpace.ID, spaces.CreateMarkdownInput{
		Title:   "Org Doc",
		Content: "sharedorgtoken999 org content",
	}); err != nil {
		t.Fatalf("CreateMarkdownDocument(org): %v", err)
	}

	// 1. ListSpaces & ListAllOrg: admin sees grantSpace and orgSpace, NOT privSpace.
	listed, err := svc.ListSpaces(ctx, adminViewer)
	if err != nil {
		t.Fatalf("admin ListSpaces: %v", err)
	}
	seenListed := map[string]bool{}
	for _, sp := range listed {
		seenListed[sp.ID] = true
	}
	if seenListed[privSpace.ID] {
		t.Fatalf("admin ListSpaces must not include Alice's unshared private Space")
	}
	if !seenListed[grantSpace.ID] || !seenListed[orgSpace.ID] {
		t.Fatalf("admin ListSpaces must include Alice's shared Spaces, got %+v", seenListed)
	}

	allOrg, err := svc.ListAllOrg(ctx, adminViewer)
	if err != nil {
		t.Fatalf("admin ListAllOrg: %v", err)
	}
	seenOrg := map[string]bool{}
	for _, sp := range allOrg {
		seenOrg[sp.ID] = true
	}
	if seenOrg[privSpace.ID] {
		t.Fatalf("admin ListAllOrg must not include Alice's unshared private Space")
	}
	if !seenOrg[grantSpace.ID] || !seenOrg[orgSpace.ID] {
		t.Fatalf("admin ListAllOrg must include Alice's shared Spaces, got %+v", seenOrg)
	}

	// 2. CanViewSpace & GetSummary: admin denied on privSpace (false / 404), allowed on shared Spaces.
	if ok, err := svc.CanViewSpace(ctx, orgID, adminUser.ID, true, privSpace.ID); err != nil || ok {
		t.Fatalf("admin CanViewSpace(privSpace) = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := svc.CanViewSpace(ctx, orgID, adminUser.ID, true, grantSpace.ID); err != nil || !ok {
		t.Fatalf("admin CanViewSpace(grantSpace) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := svc.CanViewSpace(ctx, orgID, adminUser.ID, true, orgSpace.ID); err != nil || !ok {
		t.Fatalf("admin CanViewSpace(orgSpace) = (%v, %v), want (true, nil)", ok, err)
	}
	var apiErr *spaces.APIError
	if _, err := svc.GetSummary(ctx, adminViewer, privSpace.ID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("admin GetSummary(privSpace) = %v, want 404", err)
	}
	if got, err := svc.GetSummary(ctx, adminViewer, grantSpace.ID); err != nil || !got.CanEdit || !got.CanManage || !got.CanDelete {
		t.Fatalf("admin GetSummary(grantSpace) = (%+v, %v), want editable/manageable/deletable", got, err)
	}

	// 3. Search: admin search does not return privSpace hits, does return grantSpace & orgSpace hits.
	privHits, err := svc.Search(ctx, adminViewer, spaces.SearchRequest{Query: "unsharedprivatetoken999"})
	if err != nil {
		t.Fatalf("admin Search(priv): %v", err)
	}
	if len(privHits.Hits) != 0 {
		t.Fatalf("admin Search must not return hits from unshared private Space, got %+v", privHits.Hits)
	}
	grantHits, err := svc.Search(ctx, adminViewer, spaces.SearchRequest{Query: "sharedgranttoken999"})
	if err != nil || len(grantHits.Hits) == 0 {
		t.Fatalf("admin Search(grant) = (%+v, %v), want hit", grantHits, err)
	}

	// 4. UpdateSpace, SoftDeleteSpace, HardDeleteSpace: admin gets 404 on privSpace, succeeds on grantSpace.
	renamed := "Admin Rename"
	if _, err := svc.UpdateSpace(ctx, adminViewer, privSpace.ID, spaces.UpdateSpaceInput{Name: &renamed}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("admin UpdateSpace(privSpace) = %v, want 404", err)
	}
	if err := svc.DeleteSpace(ctx, adminViewer, privSpace.ID, false); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("admin SoftDelete(privSpace) = %v, want 404", err)
	}
	if err := svc.DeleteSpace(ctx, adminViewer, privSpace.ID, true); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("admin HardDelete(privSpace) = %v, want 404", err)
	}

	// Alice soft-deletes privSpace -> admin does NOT see it in Trash (ListDeletedVisibleJSON) and cannot Restore or HardDelete it.
	if err := svc.DeleteSpace(ctx, aliceViewer, privSpace.ID, false); err != nil {
		t.Fatalf("alice SoftDelete(privSpace): %v", err)
	}
	adminTrashRaw, err := svc.ListDeletedVisibleJSON(ctx, orgID, adminUser.ID, true)
	if err != nil {
		t.Fatalf("admin ListDeletedVisibleJSON: %v", err)
	}
	var adminTrash []spaces.SpaceSummary
	if err := json.Unmarshal(adminTrashRaw, &adminTrash); err != nil {
		t.Fatalf("unmarshal adminTrash: %v", err)
	}
	for _, sp := range adminTrash {
		if sp.ID == privSpace.ID {
			t.Fatalf("admin Trash must not include Alice's unshared private Space")
		}
	}
	if _, err := svc.RestoreSpace(ctx, adminViewer, privSpace.ID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("admin RestoreSpace(privSpace) = %v, want 404", err)
	}
	if err := svc.DeleteSpace(ctx, adminViewer, privSpace.ID, true); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("admin HardDelete(trashed privSpace) = %v, want 404", err)
	}

	// Admin CAN edit, soft-delete, restore, and permanently delete Alice's shared grantSpace.
	if _, err := svc.UpdateSpace(ctx, adminViewer, grantSpace.ID, spaces.UpdateSpaceInput{Name: &renamed}); err != nil {
		t.Fatalf("admin UpdateSpace(grantSpace): %v", err)
	}
	if err := svc.DeleteSpace(ctx, adminViewer, grantSpace.ID, false); err != nil {
		t.Fatalf("admin SoftDelete(grantSpace): %v", err)
	}
	if _, err := svc.RestoreSpace(ctx, adminViewer, grantSpace.ID); err != nil {
		t.Fatalf("admin RestoreSpace(grantSpace): %v", err)
	}
	if err := svc.DeleteSpace(ctx, adminViewer, grantSpace.ID, true); err != nil {
		t.Fatalf("admin HardDelete(grantSpace): %v", err)
	}

	// 5. Authorized admin updates that revoke the admin's own visibility return 200 with the updated summary,
	// and subsequent GetSummary returns 404.
	// Case A: admin transfers their own unshared private Space to Alice.
	adminPriv, err := svc.CreateSpace(ctx, adminViewer, "Admin Private Handover", "", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("admin CreateSpace(private): %v", err)
	}
	transferred, err := svc.UpdateSpace(ctx, adminViewer, adminPriv.ID, spaces.UpdateSpaceInput{
		OwnerUserID: &alice.ID,
	})
	if err != nil {
		t.Fatalf("admin ownership transfer of unshared private Space failed: %v", err)
	}
	if transferred.OwnerUserID != alice.ID || transferred.CanEdit || transferred.CanManage {
		t.Fatalf("unexpected transferred summary: %+v", transferred)
	}
	if _, err := svc.GetSummary(ctx, adminViewer, adminPriv.ID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("admin GetSummary after ownership transfer = %v, want 404", err)
	}

	// Case B: non-owner admin changes Alice's ungranted org-wide Space to private.
	privVis := spaces.VisibilityPrivate
	madePrivate, err := svc.UpdateSpace(ctx, adminViewer, orgSpace.ID, spaces.UpdateSpaceInput{
		Visibility: &privVis,
	})
	if err != nil {
		t.Fatalf("admin making org-wide Space private failed: %v", err)
	}
	if madePrivate.Visibility != spaces.VisibilityPrivate || madePrivate.CanEdit || madePrivate.CanManage {
		t.Fatalf("unexpected madePrivate summary: %+v", madePrivate)
	}
	if _, err := svc.GetSummary(ctx, adminViewer, orgSpace.ID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("admin GetSummary after making orgSpace private = %v, want 404", err)
	}
}
