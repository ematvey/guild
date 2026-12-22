package spaces

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	doclingPageBreakPlaceholder = "<!-- page_break -->"
	doclingImagePlaceholder     = "<!-- image -->"
	csvRowsPerTableChunk        = 60
	autoOCRMinCharsPerPage      = 80
	maxEmbeddedFigureCaptions   = 12
	minEmbeddedFigureBytes      = 4096
)

// Converter transforms uploaded files into clean, page-annotated Markdown for chunking and search.
type Converter struct {
	DoclingURL      string
	HTTPClient      *http.Client
	VisionCaptioner VisionCaptioner
	Logger          *slog.Logger
}

// ConvertOptions configures document conversion behavior such as PDF OCR mode and figure captioning.
type ConvertOptions struct {
	VisionRoute           string
	OCRMode               string // "auto" (default) | "always" | "off"
	CaptionEmbeddedImages bool
}

// ConvertResult holds the Markdown output and metadata produced by Converter.Convert.
type ConvertResult struct {
	Markdown  string
	PageCount int
	Engine    string // "native" | "docling" | "vision" | "docling+vision"
	TextSpans []TextSpanBBox
}

// NewConverter constructs a Converter with sensible HTTP client defaults.
func NewConverter(doclingURL string, captioner VisionCaptioner) *Converter {
	return &Converter{
		DoclingURL:      strings.TrimRight(strings.TrimSpace(doclingURL), "/"),
		HTTPClient:      &http.Client{Timeout: 5 * time.Minute},
		VisionCaptioner: captioner,
		Logger:          slog.Default(),
	}
}

// FileExt returns the normalized lowercase extension without a leading dot (e.g. "pdf", "md").
func FileExt(filename string) string {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(strings.TrimSpace(filename)), "."))
	return ext
}

// IsMarkdownFile reports whether filename or contentType denotes a native Markdown document.
func IsMarkdownFile(filename, contentType string) bool {
	ext := FileExt(filename)
	if ext == "md" || ext == "markdown" || ext == "mdx" {
		return true
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	return ct == "text/markdown" || ct == "text/x-markdown"
}

// IsImageFile reports whether filename or contentType denotes a raster image format.
func IsImageFile(filename, contentType string) bool {
	switch FileExt(filename) {
	case "png", "jpg", "jpeg", "webp", "gif", "bmp", "tiff", "tif":
		return true
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	return strings.HasPrefix(ct, "image/") && ct != "image/svg+xml"
}

var codeLangByExt = map[string]string{
	"go":         "go",
	"ts":         "ts",
	"tsx":        "tsx",
	"js":         "js",
	"jsx":        "jsx",
	"mjs":        "js",
	"cjs":        "js",
	"py":         "python",
	"rs":         "rust",
	"java":       "java",
	"kt":         "kotlin",
	"c":          "c",
	"cpp":        "cpp",
	"cc":         "cpp",
	"cxx":        "cpp",
	"h":          "c",
	"hpp":        "cpp",
	"sh":         "sh",
	"bash":       "bash",
	"zsh":        "zsh",
	"sql":        "sql",
	"yaml":       "yaml",
	"yml":        "yaml",
	"toml":       "toml",
	"json":       "json",
	"xml":        "xml",
	"css":        "css",
	"scss":       "scss",
	"rb":         "ruby",
	"php":        "php",
	"swift":      "swift",
	"proto":      "protobuf",
	"tf":         "hcl",
	"dockerfile": "dockerfile",
}

// Convert transforms raw file bytes into clean Markdown using default conversion options.
func (c *Converter) Convert(
	ctx context.Context,
	orgID, userID, filename, contentType string,
	data []byte,
	visionRoute string,
) (*ConvertResult, error) {
	return c.ConvertWithOptions(ctx, orgID, userID, filename, contentType, data, ConvertOptions{
		VisionRoute: visionRoute,
		OCRMode:     OCRModeAuto,
	})
}

// ConvertWithOptions transforms raw file bytes into clean Markdown with explicit OCR and captioning options.
func (c *Converter) ConvertWithOptions(
	ctx context.Context,
	orgID, userID, filename, contentType string,
	data []byte,
	opts ConvertOptions,
) (*ConvertResult, error) {
	ext := FileExt(filename)
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))

	// 1. Native Markdown pass-through.
	if IsMarkdownFile(filename, ct) {
		md := cleanUTF8(data)
		return &ConvertResult{Markdown: md, PageCount: countPageMarkers(md), Engine: "native"}, nil
	}

	// 2. Plain text prose formats.
	if ext == "txt" || ext == "log" || ext == "ini" || ext == "env" || ext == "cfg" || ext == "conf" ||
		(ext == "" && ct == "text/plain") {
		md := cleanUTF8(data)
		return &ConvertResult{Markdown: md, PageCount: countPageMarkers(md), Engine: "native"}, nil
	}

	// 3. CSV / TSV -> Markdown table(s).
	if ext == "csv" || ext == "tsv" || ct == "text/csv" || ct == "text/tab-separated-values" {
		sep := ','
		if ext == "tsv" || ct == "text/tab-separated-values" {
			sep = '\t'
		}
		md, err := convertDelimitedToMarkdown(data, sep)
		if err != nil {
			return nil, fmt.Errorf("convert %s: %w", ext, err)
		}
		return &ConvertResult{Markdown: md, PageCount: 0, Engine: "native"}, nil
	}

	// 4. HTML -> Markdown.
	if ext == "html" || ext == "htm" || ext == "xhtml" || ct == "text/html" || ct == "application/xhtml+xml" {
		md := convertHTMLToMarkdown(cleanUTF8(data))
		return &ConvertResult{Markdown: md, PageCount: 0, Engine: "native"}, nil
	}

	// 5. Source code & structured text -> fenced code block.
	if lang, ok := codeLangByExt[ext]; ok || (ext == "" && isCodeContentType(ct)) {
		if lang == "" {
			lang = langFromContentType(ct)
		}
		md := wrapCodeBlock(cleanUTF8(data), lang)
		return &ConvertResult{Markdown: md, PageCount: 0, Engine: "native"}, nil
	}

	// 6. Images: Docling OCR (if configured) + VisionCaptioner (if configured).
	if IsImageFile(filename, ct) {
		return c.convertImage(ctx, orgID, userID, filename, ct, data, opts)
	}

	// 7. Rich documents (PDF, Office, ODF, RTF, EPUB).
	if isRichFormat(ext, ct) {
		if c != nil && c.DoclingURL != "" {
			res, err := c.convertRichWithDocling(ctx, orgID, userID, filename, ext, ct, data, opts)
			if err == nil {
				return res, nil
			}
			// If Docling fails, try pure-Go fallback for formats that have one; otherwise return the Docling error.
			if fallback, ferr := convertRichNativeFallback(ext, data); ferr == nil && strings.TrimSpace(fallback.Markdown) != "" {
				c.logWarn("docling conversion failed; used pure-Go fallback", "filename", filename, "err", err)
				return fallback, nil
			}
			return nil, fmt.Errorf("docling conversion failed for %s: %w", filename, err)
		}
		return convertRichNativeFallback(ext, data)
	}

	// 8. Generic UTF-8 fallback for unknown text-like files.
	if utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
		md := cleanUTF8(data)
		return &ConvertResult{Markdown: md, PageCount: countPageMarkers(md), Engine: "native"}, nil
	}

	return nil, fmt.Errorf("unsupported file format %q (%s); configure Docling Serve for binary document conversion", ext, ct)
}

func normalizeOCRMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case OCRModeAlways:
		return OCRModeAlways
	case OCRModeOff:
		return OCRModeOff
	default:
		return OCRModeAuto
	}
}

func (c *Converter) convertImage(
	ctx context.Context,
	orgID, userID, filename, contentType string,
	data []byte,
	opts ConvertOptions,
) (*ConvertResult, error) {
	var ocrText string
	var visionText string
	var doclingErr, visionErr error

	ocrMode := normalizeOCRMode(opts.OCRMode)
	if c != nil && c.DoclingURL != "" && ocrMode != OCRModeOff {
		res, err := c.convertWithDocling(ctx, orgID, userID, filename, data, true, false, opts)
		if err != nil {
			doclingErr = err
			c.logWarn("docling image OCR failed", "filename", filename, "err", err)
		} else {
			ocrText = strings.TrimSpace(res.Markdown)
		}
	}

	visionRoute := strings.TrimSpace(opts.VisionRoute)
	if c != nil && c.VisionCaptioner != nil && visionRoute != "" {
		if contentType == "" {
			contentType = contentTypeForExt(FileExt(filename))
		}
		caption, err := c.VisionCaptioner(ctx, orgID, userID, visionRoute, contentType, data)
		if err != nil {
			visionErr = err
			c.logWarn("vision captioning failed", "filename", filename, "err", err)
		} else {
			visionText = strings.TrimSpace(caption)
		}
	}

	switch {
	case ocrText != "" && visionText != "":
		md := fmt.Sprintf("# %s\n\n## Visual Description\n\n%s\n\n## Extracted Text (OCR)\n\n%s\n",
			filename, visionText, ocrText)
		return &ConvertResult{Markdown: md, PageCount: 1, Engine: "docling+vision"}, nil
	case visionText != "":
		md := fmt.Sprintf("# %s\n\n%s\n", filename, visionText)
		return &ConvertResult{Markdown: md, PageCount: 1, Engine: "vision"}, nil
	case ocrText != "":
		return &ConvertResult{Markdown: ocrText, PageCount: 1, Engine: "docling"}, nil
	default:
		if doclingErr != nil {
			return nil, fmt.Errorf("image conversion failed (docling: %w)", doclingErr)
		}
		if visionErr != nil {
			return nil, fmt.Errorf("image captioning failed: %w", visionErr)
		}
		return nil, errors.New("image indexing requires Docling Serve OCR or an organization vision_model_route")
	}
}

func (c *Converter) convertRichWithDocling(
	ctx context.Context,
	orgID, userID, filename, ext, contentType string,
	data []byte,
	opts ConvertOptions,
) (*ConvertResult, error) {
	ocrMode := normalizeOCRMode(opts.OCRMode)
	isPDF := ext == "pdf" || contentType == "application/pdf"
	embedImages := opts.CaptionEmbeddedImages && strings.TrimSpace(opts.VisionRoute) != "" && c.VisionCaptioner != nil

	doOCR := ocrMode == OCRModeAlways
	res, err := c.convertWithDocling(ctx, orgID, userID, filename, data, doOCR, embedImages, opts)
	if err != nil {
		return nil, err
	}

	// Smart auto OCR for PDFs: fast native text pass first; retry once with OCR if text density indicates a scanned PDF.
	if isPDF && ocrMode == OCRModeAuto {
		nonWS := countMeaningfulNonWSChars(res.Markdown)
		denom := max(res.PageCount, 1)
		density := nonWS / denom
		if (res.PageCount > 0 && density < autoOCRMinCharsPerPage) || (res.PageCount == 0 && nonWS < autoOCRMinCharsPerPage) {
			retryRes, retryErr := c.convertWithDocling(ctx, orgID, userID, filename, data, true, embedImages, opts)
			if retryErr != nil {
				c.logWarn("docling auto-OCR retry failed; keeping non-OCR output", "filename", filename, "err", retryErr)
			} else if countMeaningfulNonWSChars(retryRes.Markdown) >= nonWS {
				res = retryRes
			}
		}
	}

	return res, nil
}

func (c *Converter) convertWithDocling(
	ctx context.Context,
	orgID, userID, filename string,
	data []byte,
	doOCR bool,
	embedImages bool,
	opts ConvertOptions,
) (*ConvertResult, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	fw, err := mw.CreateFormFile("files", filename)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, err
	}

	type kv struct{ k, v string }
	orderedFields := []kv{
		{"to_formats", "md"},
		{"to_formats", "json"},
		{"do_ocr", strconv.FormatBool(doOCR)},
		{"do_table_structure", "true"},
		{"table_mode", "fast"},
		{"do_pdf_heading_hierarchy", "true"},
		{"md_page_break_placeholder", doclingPageBreakPlaceholder},
	}
	if !doOCR {
		orderedFields = append(orderedFields,
			kv{"pdf_backend", "pypdfium2"},
			kv{"images_scale", "1.0"},
		)
	} else {
		orderedFields = append(orderedFields,
			kv{"images_scale", "1.5"},
		)
	}
	if embedImages {
		orderedFields = append(orderedFields, kv{"image_export_mode", "embedded"})
	}
	if !opts.CaptionEmbeddedImages {
		orderedFields = append(orderedFields, kv{"include_images", "false"})
	}
	for _, f := range orderedFields {
		if err := mw.WriteField(f.k, f.v); err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	endpoint := c.DoclingURL + "/v1/convert/file"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 128<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBytes))
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return nil, fmt.Errorf("docling HTTP %d: %s", resp.StatusCode, msg)
	}

	var parsed struct {
		Document struct {
			MDContent   string          `json:"md_content"`
			JSONContent json.RawMessage `json:"json_content"`
		} `json:"document"`
		MDContent   string          `json:"md_content"`
		JSONContent json.RawMessage `json:"json_content"`
		Status      string          `json:"status"`
		Errors      []any           `json:"errors"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("decode docling response: %w", err)
	}
	rawMD := parsed.Document.MDContent
	if rawMD == "" {
		rawMD = parsed.MDContent
	}
	rawJSON := parsed.Document.JSONContent
	if len(rawJSON) == 0 || string(rawJSON) == "null" {
		rawJSON = parsed.JSONContent
	}
	if strings.TrimSpace(rawMD) == "" && strings.EqualFold(parsed.Status, "failure") {
		return nil, fmt.Errorf("docling reported conversion failure")
	}

	jsonPages, textSpans, pictures := parseDoclingJSON(rawJSON)

	md, mdPages := numberDoclingPageBreaks(normalizeNewlines(rawMD))
	pageCount := max(mdPages, jsonPages)
	if pageCount == 1 && strings.TrimSpace(md) != "" && countPageMarkers(md) == 0 {
		md = "<!-- page: 1 -->\n\n" + strings.TrimSpace(md) + "\n"
	}

	engine := "docling"
	if embedImages && len(pictures) > 0 && strings.Contains(md, doclingImagePlaceholder) {
		captionedMD, captionedCount := c.captionEmbeddedFigures(ctx, orgID, userID, strings.TrimSpace(opts.VisionRoute), md, pictures)
		if captionedCount > 0 {
			md = captionedMD
			engine = "docling+vision"
		}
	}

	return &ConvertResult{
		Markdown:  md,
		PageCount: pageCount,
		Engine:    engine,
		TextSpans: textSpans,
	}, nil
}

type doclingPictureInfo struct {
	PageNo int
	URI    string
}

type doclingDocJSON struct {
	Pages map[string]struct {
		PageNo int `json:"page_no"`
		Size   struct {
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
		} `json:"size"`
	} `json:"pages"`
	Texts []struct {
		Text string `json:"text"`
		Prov []struct {
			PageNo int `json:"page_no"`
			BBox   struct {
				L           float64 `json:"l"`
				T           float64 `json:"t"`
				R           float64 `json:"r"`
				B           float64 `json:"b"`
				CoordOrigin string  `json:"coord_origin"`
			} `json:"bbox"`
		} `json:"prov"`
	} `json:"texts"`
	Tables []struct {
		Text string `json:"text"`
		Data struct {
			TableCells []struct {
				Text string `json:"text"`
			} `json:"table_cells"`
		} `json:"data"`
		Prov []struct {
			PageNo int `json:"page_no"`
			BBox   struct {
				L           float64 `json:"l"`
				T           float64 `json:"t"`
				R           float64 `json:"r"`
				B           float64 `json:"b"`
				CoordOrigin string  `json:"coord_origin"`
			} `json:"bbox"`
		} `json:"prov"`
	} `json:"tables"`
	Pictures []struct {
		Prov []struct {
			PageNo int `json:"page_no"`
		} `json:"prov"`
		Image struct {
			URI string `json:"uri"`
		} `json:"image"`
	} `json:"pictures"`
}

func parseDoclingJSON(raw json.RawMessage) (int, []TextSpanBBox, []doclingPictureInfo) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, nil, nil
	}
	// Handle case where json_content is returned as a JSON-encoded string.
	if trimmed[0] == '"' {
		var unquoted string
		if err := json.Unmarshal(trimmed, &unquoted); err == nil {
			trimmed = bytes.TrimSpace([]byte(unquoted))
		}
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return 0, nil, nil
	}

	var doc doclingDocJSON
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return 0, nil, nil
	}

	type pageDim struct{ w, h float64 }
	pageDims := make(map[int]pageDim, len(doc.Pages))
	pageCount := len(doc.Pages)
	for k, p := range doc.Pages {
		pno := p.PageNo
		if pno <= 0 {
			pno, _ = strconv.Atoi(k)
		}
		if pno > pageCount {
			pageCount = pno
		}
		if pno > 0 && p.Size.Width > 0 && p.Size.Height > 0 {
			pageDims[pno] = pageDim{w: p.Size.Width, h: p.Size.Height}
		}
	}

	normalizeBBox := func(pageNo int, l, t, r, b float64, coordOrigin string) (ChunkBBox, bool) {
		dim, ok := pageDims[pageNo]
		if !ok || dim.w <= 0 || dim.h <= 0 {
			return ChunkBBox{}, false
		}
		lNorm := clamp01(l / dim.w)
		rNorm := clamp01(r / dim.w)
		if lNorm > rNorm {
			lNorm, rNorm = rNorm, lNorm
		}
		var tNorm, bNorm float64
		if strings.EqualFold(coordOrigin, "BOTTOMLEFT") {
			tNorm = clamp01(1.0 - t/dim.h)
			bNorm = clamp01(1.0 - b/dim.h)
		} else {
			tNorm = clamp01(t / dim.h)
			bNorm = clamp01(b / dim.h)
		}
		if tNorm > bNorm {
			tNorm, bNorm = bNorm, tNorm
		}
		if rNorm <= lNorm || bNorm <= tNorm {
			return ChunkBBox{}, false
		}
		return ChunkBBox{
			Page: pageNo,
			L:    lNorm,
			T:    tNorm,
			R:    rNorm,
			B:    bNorm,
		}, true
	}

	var spans []TextSpanBBox
	for _, item := range doc.Texts {
		txt := strings.TrimSpace(item.Text)
		if txt == "" {
			continue
		}
		for _, pr := range item.Prov {
			if cb, ok := normalizeBBox(pr.PageNo, pr.BBox.L, pr.BBox.T, pr.BBox.R, pr.BBox.B, pr.BBox.CoordOrigin); ok {
				spans = append(spans, TextSpanBBox{
					Text: txt,
					Page: pr.PageNo,
					BBox: cb,
				})
			}
		}
	}

	for _, tbl := range doc.Tables {
		var parts []string
		if t := strings.TrimSpace(tbl.Text); t != "" {
			parts = append(parts, t)
		}
		for _, cell := range tbl.Data.TableCells {
			if ct := strings.TrimSpace(cell.Text); ct != "" {
				parts = append(parts, ct)
				if len(parts) >= 40 {
					break
				}
			}
		}
		txt := strings.TrimSpace(strings.Join(parts, " "))
		if len(txt) > 600 {
			txt = txt[:600]
		}
		if txt == "" {
			continue
		}
		for _, pr := range tbl.Prov {
			if cb, ok := normalizeBBox(pr.PageNo, pr.BBox.L, pr.BBox.T, pr.BBox.R, pr.BBox.B, pr.BBox.CoordOrigin); ok {
				spans = append(spans, TextSpanBBox{
					Text: txt,
					Page: pr.PageNo,
					BBox: cb,
				})
			}
		}
	}

	var pictures []doclingPictureInfo
	for _, pic := range doc.Pictures {
		pno := 0
		if len(pic.Prov) > 0 {
			pno = pic.Prov[0].PageNo
		}
		pictures = append(pictures, doclingPictureInfo{
			PageNo: pno,
			URI:    strings.TrimSpace(pic.Image.URI),
		})
	}

	return pageCount, spans, pictures
}

func (c *Converter) captionEmbeddedFigures(
	ctx context.Context,
	orgID, userID, visionRoute, md string,
	pictures []doclingPictureInfo,
) (string, int) {
	if c == nil || c.VisionCaptioner == nil || visionRoute == "" || len(pictures) == 0 {
		return md, 0
	}

	type workItem struct {
		idx     int
		pageNo  int
		mime    string
		imgData []byte
	}
	var items []workItem
	for i, pic := range pictures {
		if len(items) >= maxEmbeddedFigureCaptions {
			break
		}
		mime, decoded, ok := decodeDataURI(pic.URI)
		if !ok || len(decoded) < minEmbeddedFigureBytes {
			continue
		}
		items = append(items, workItem{
			idx:     i,
			pageNo:  pic.PageNo,
			mime:    mime,
			imgData: decoded,
		})
	}
	if len(items) == 0 {
		return md, 0
	}

	replacements := make([]string, len(pictures))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	var mu sync.Mutex
	captioned := 0

	for _, it := range items {
		wg.Add(1)
		go func(item workItem) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			callCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			caption, err := c.VisionCaptioner(callCtx, orgID, userID, visionRoute, item.mime, item.imgData)
			if err != nil {
				c.logWarn("embedded figure captioning failed", "page", item.pageNo, "err", err)
				return
			}
			cleanCaption := collapseSpaces(strings.TrimSpace(caption))
			if cleanCaption == "" {
				return
			}
			var formatted string
			if item.pageNo > 0 {
				formatted = fmt.Sprintf("\n> **[Figure (p. %d)]**: %s\n", item.pageNo, cleanCaption)
			} else {
				formatted = fmt.Sprintf("\n> **[Figure]**: %s\n", cleanCaption)
			}
			mu.Lock()
			replacements[item.idx] = formatted
			captioned++
			mu.Unlock()
		}(it)
	}
	wg.Wait()

	if captioned == 0 {
		return md, 0
	}

	// Replace sequential <!-- image --> placeholders matching their picture index.
	var out strings.Builder
	remaining := md
	picIdx := 0
	for {
		pos := strings.Index(remaining, doclingImagePlaceholder)
		if pos < 0 {
			out.WriteString(remaining)
			break
		}
		out.WriteString(remaining[:pos])
		if picIdx < len(replacements) && replacements[picIdx] != "" {
			out.WriteString(replacements[picIdx])
		} else {
			out.WriteString(doclingImagePlaceholder)
		}
		picIdx++
		remaining = remaining[pos+len(doclingImagePlaceholder):]
	}
	return out.String(), captioned
}

func decodeDataURI(uri string) (string, []byte, bool) {
	if !strings.HasPrefix(uri, "data:") {
		return "", nil, false
	}
	comma := strings.IndexByte(uri, ',')
	if comma < 0 {
		return "", nil, false
	}
	meta := uri[len("data:"):comma]
	payload := strings.TrimSpace(uri[comma+1:])
	if payload == "" || !strings.Contains(strings.ToLower(meta), ";base64") {
		return "", nil, false
	}
	mime := strings.TrimSpace(strings.Split(meta, ";")[0])
	if mime == "" {
		mime = "image/png"
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		cleaned := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, payload)
		decoded, err = base64.StdEncoding.DecodeString(cleaned)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(cleaned)
			if err != nil {
				return "", nil, false
			}
		}
	}
	return mime, decoded, true
}

func countMeaningfulNonWSChars(md string) int {
	stripped := reHTMLComment.ReplaceAllString(md, "")
	n := 0
	for _, r := range stripped {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// numberDoclingPageBreaks replaces occurrences of <!-- page_break --> with
// sequential <!-- page: 1 -->, <!-- page: 2 -->, ... markers, preserving blank intermediate pages.
func numberDoclingPageBreaks(md string) (string, int) {
	if !strings.Contains(md, doclingPageBreakPlaceholder) {
		return md, countPageMarkers(md)
	}
	parts := strings.Split(md, doclingPageBreakPlaceholder)
	// Trim empty trailing parts so trailing page breaks do not inflate page count.
	for len(parts) > 0 && strings.TrimSpace(parts[len(parts)-1]) == "" {
		parts = parts[:len(parts)-1]
	}
	// Trim empty leading parts if Docling emitted a leading page break before page 1.
	for len(parts) > 0 && strings.TrimSpace(parts[0]) == "" {
		parts = parts[1:]
	}
	if len(parts) == 0 {
		return "", 0
	}
	var b strings.Builder
	maxPage := 0
	for idx, part := range parts {
		pageNum := idx + 1
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		maxPage = pageNum
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "<!-- page: %d -->\n\n%s", pageNum, trimmed)
	}
	if maxPage == 0 {
		return "", 0
	}
	b.WriteByte('\n')
	return b.String(), maxPage
}

func isRichFormat(ext, ct string) bool {
	switch ext {
	case "pdf", "docx", "pptx", "xlsx", "rtf", "odt", "ods", "odp", "epub":
		return true
	}
	switch ct {
	case "application/pdf",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/vnd.openxmlformats-officedocument.presentationml.presentation",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/rtf", "text/rtf",
		"application/vnd.oasis.opendocument.text",
		"application/vnd.oasis.opendocument.spreadsheet",
		"application/vnd.oasis.opendocument.presentation",
		"application/epub+zip":
		return true
	}
	return false
}

func convertRichNativeFallback(ext string, data []byte) (*ConvertResult, error) {
	switch ext {
	case "docx":
		md, err := convertDOCXToMarkdown(data)
		if err != nil {
			return nil, err
		}
		return &ConvertResult{Markdown: md, PageCount: countPageMarkers(md), Engine: "native"}, nil
	case "pptx":
		md, pages, err := convertPPTXToMarkdown(data)
		if err != nil {
			return nil, err
		}
		return &ConvertResult{Markdown: md, PageCount: pages, Engine: "native"}, nil
	case "xlsx":
		md, pages, err := convertXLSXToMarkdown(data)
		if err != nil {
			return nil, err
		}
		return &ConvertResult{Markdown: md, PageCount: pages, Engine: "native"}, nil
	case "pdf":
		md, pages, err := convertPDFNativeFallback(data)
		if err != nil {
			return nil, err
		}
		return &ConvertResult{Markdown: md, PageCount: pages, Engine: "native"}, nil
	default:
		return nil, fmt.Errorf("format .%s requires Docling Serve for conversion", ext)
	}
}

// --- Native CSV / TSV converter ---

func convertDelimitedToMarkdown(data []byte, comma rune) (string, error) {
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})))
	r.Comma = comma
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	records, err := r.ReadAll()
	if err != nil {
		return "", err
	}
	if len(records) == 0 {
		return "", nil
	}

	// Determine max column count across records.
	cols := 0
	for _, row := range records {
		if len(row) > cols {
			cols = len(row)
		}
	}
	if cols == 0 {
		return "", nil
	}

	header := padRow(records[0], cols)
	dataRows := records[1:]
	if len(dataRows) == 0 {
		return renderMarkdownTable(header, nil), nil
	}

	var b strings.Builder
	for start := 0; start < len(dataRows); start += csvRowsPerTableChunk {
		end := min(len(dataRows), start+csvRowsPerTableChunk)
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(renderMarkdownTable(header, dataRows[start:end]))
	}
	b.WriteByte('\n')
	return b.String(), nil
}

func padRow(row []string, cols int) []string {
	out := make([]string, cols)
	for i := 0; i < cols; i++ {
		if i < len(row) {
			out[i] = escapeTableCell(row[i])
		}
	}
	return out
}

func escapeTableCell(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "|", "\\|")
	return s
}

func renderMarkdownTable(header []string, rows [][]string) string {
	cols := len(header)
	if cols == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("| ")
	b.WriteString(strings.Join(header, " | "))
	b.WriteString(" |\n|")
	for i := 0; i < cols; i++ {
		b.WriteString(" --- |")
	}
	for _, row := range rows {
		padded := padRow(row, cols)
		b.WriteString("\n| ")
		b.WriteString(strings.Join(padded, " | "))
		b.WriteString(" |")
	}
	return b.String()
}

// --- Native HTML -> Markdown converter (pure Go stdlib) ---

var (
	reHTMLComment   = regexp.MustCompile(`(?s)<!--.*?-->`)
	reHTMLStripTag  = regexp.MustCompile(`(?is)<(script|style|noscript|svg)\b[^>]*>.*?</(script|style|noscript|svg)>`)
	reHTMLTitleTag  = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	reHTMLToken     = regexp.MustCompile(`(?s)<[^>]+>|[^<]+`)
	reHTMLAttrHref  = regexp.MustCompile(`(?i)\bhref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	reBlankCollapse = regexp.MustCompile(`\n{3,}`)
)

func convertHTMLToMarkdown(raw string) string {
	s := reHTMLComment.ReplaceAllString(raw, "")
	s = reHTMLStripTag.ReplaceAllString(s, "")

	var docTitle string
	if m := reHTMLTitleTag.FindStringSubmatch(s); m != nil {
		docTitle = collapseSpaces(html.UnescapeString(m[1]))
	}

	tokens := reHTMLToken.FindAllString(s, -1)
	var b strings.Builder
	inHead := false
	inPre := false
	inCode := false
	hasH1 := false
	var listStack []string // "ul" | "ol"
	var olCounters []int
	var linkHref string
	var linkText strings.Builder
	inLink := false

	// Table state.
	inTable := false
	var tableRows [][]string
	var curRow []string
	var curCell strings.Builder
	inCell := false

	writeOut := func(text string) {
		if inCell {
			curCell.WriteString(text)
			return
		}
		if inLink {
			linkText.WriteString(text)
			return
		}
		b.WriteString(text)
	}

	ensureBlankLine := func() {
		if inCell || inLink {
			return
		}
		cur := b.String()
		if len(cur) == 0 {
			return
		}
		if strings.HasSuffix(cur, "\n\n") {
			return
		}
		if strings.HasSuffix(cur, "\n") {
			b.WriteByte('\n')
		} else {
			b.WriteString("\n\n")
		}
	}

	for _, tok := range tokens {
		if !strings.HasPrefix(tok, "<") {
			if inHead {
				continue
			}
			text := html.UnescapeString(tok)
			if inPre {
				writeOut(text)
			} else {
				cleaned := collapseSpacesPreserveEdge(text)
				if cleaned != "" {
					writeOut(cleaned)
				}
			}
			continue
		}

		tagName, isClose, attrs := parseHTMLTag(tok)
		if tagName == "" {
			continue
		}

		switch tagName {
		case "head":
			inHead = !isClose
		case "h1", "h2", "h3", "h4", "h5", "h6":
			if !isClose {
				level := int(tagName[1] - '0')
				if level == 1 {
					hasH1 = true
				}
				ensureBlankLine()
				writeOut(strings.Repeat("#", level) + " ")
			} else {
				ensureBlankLine()
			}
		case "p", "div", "section", "article", "header", "footer", "main":
			ensureBlankLine()
		case "br":
			if inCell {
				curCell.WriteByte(' ')
			} else {
				writeOut("\n")
			}
		case "hr":
			ensureBlankLine()
			writeOut("---")
			ensureBlankLine()
		case "blockquote":
			if !isClose {
				ensureBlankLine()
				writeOut("> ")
			} else {
				ensureBlankLine()
			}
		case "pre":
			if !isClose {
				inPre = true
				ensureBlankLine()
				writeOut("```\n")
			} else {
				inPre = false
				if !strings.HasSuffix(b.String(), "\n") {
					writeOut("\n")
				}
				writeOut("```")
				ensureBlankLine()
			}
		case "code":
			if !inPre {
				if !isClose {
					inCode = true
					writeOut("`")
				} else if inCode {
					inCode = false
					writeOut("`")
				}
			}
		case "strong", "b":
			writeOut("**")
		case "em", "i":
			writeOut("*")
		case "ul":
			if !isClose {
				if len(listStack) == 0 {
					ensureBlankLine()
				}
				listStack = append(listStack, "ul")
				olCounters = append(olCounters, 0)
			} else if len(listStack) > 0 {
				listStack = listStack[:len(listStack)-1]
				olCounters = olCounters[:len(olCounters)-1]
				if len(listStack) == 0 {
					ensureBlankLine()
				}
			}
		case "ol":
			if !isClose {
				if len(listStack) == 0 {
					ensureBlankLine()
				}
				listStack = append(listStack, "ol")
				olCounters = append(olCounters, 0)
			} else if len(listStack) > 0 {
				listStack = listStack[:len(listStack)-1]
				olCounters = olCounters[:len(olCounters)-1]
				if len(listStack) == 0 {
					ensureBlankLine()
				}
			}
		case "li":
			if !isClose {
				if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
					writeOut("\n")
				}
				indent := strings.Repeat("  ", max(0, len(listStack)-1))
				if len(listStack) > 0 && listStack[len(listStack)-1] == "ol" {
					olCounters[len(olCounters)-1]++
					writeOut(fmt.Sprintf("%s%d. ", indent, olCounters[len(olCounters)-1]))
				} else {
					writeOut(indent + "- ")
				}
			} else {
				if !strings.HasSuffix(b.String(), "\n") {
					writeOut("\n")
				}
			}
		case "a":
			if !isClose {
				if m := reHTMLAttrHref.FindStringSubmatch(attrs); m != nil {
					href := m[1]
					if href == "" {
						href = m[2]
					}
					if href == "" {
						href = m[3]
					}
					linkHref = html.UnescapeString(strings.TrimSpace(href))
				} else {
					linkHref = ""
				}
				linkText.Reset()
				inLink = true
			} else if inLink {
				inLink = false
				label := strings.TrimSpace(linkText.String())
				cleanHref := strings.TrimFunc(linkHref, func(r rune) bool {
					return unicode.IsSpace(r) || unicode.IsControl(r)
				})
				if label != "" && isSafeMarkdownLinkURL(cleanHref) {
					writeOut(fmt.Sprintf("[%s](%s)", label, cleanHref))
				} else if label != "" {
					writeOut(label)
				}
				linkHref = ""
			}
		case "table":
			if !isClose {
				inTable = true
				tableRows = nil
				ensureBlankLine()
			} else if inTable {
				inTable = false
				if len(tableRows) > 0 {
					cols := 0
					for _, row := range tableRows {
						if len(row) > cols {
							cols = len(row)
						}
					}
					if cols > 0 {
						header := padRow(tableRows[0], cols)
						b.WriteString(renderMarkdownTable(header, tableRows[1:]))
						ensureBlankLine()
					}
				}
				tableRows = nil
			}
		case "tr":
			if inTable {
				if !isClose {
					curRow = nil
				} else if len(curRow) > 0 {
					tableRows = append(tableRows, curRow)
					curRow = nil
				}
			}
		case "th", "td":
			if inTable {
				if !isClose {
					curCell.Reset()
					inCell = true
				} else if inCell {
					inCell = false
					curRow = append(curRow, escapeTableCell(curCell.String()))
					curCell.Reset()
				}
			}
		}
	}

	out := strings.TrimSpace(reBlankCollapse.ReplaceAllString(b.String(), "\n\n"))
	if docTitle != "" && !hasH1 {
		if out == "" {
			out = "# " + docTitle
		} else {
			out = "# " + docTitle + "\n\n" + out
		}
	}
	if out != "" {
		out += "\n"
	}
	return out
}

// isSafeMarkdownLinkURL reports whether raw is a safe link target for emitted Markdown.
// It trims whitespace/control characters, rejects dangerous schemes (javascript:, data:, vbscript:),
// and permits only explicit safe schemes (http://, https://, mailto:, tel:) or relative/fragment URLs.
func isSafeMarkdownLinkURL(raw string) bool {
	trimmed := strings.TrimFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
	if trimmed == "" {
		return false
	}
	var normalized strings.Builder
	normalized.Grow(len(trimmed))
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			continue
		}
		normalized.WriteRune(unicode.ToLower(r))
	}
	lower := normalized.String()
	if lower == "" {
		return false
	}
	if strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "vbscript:") {
		return false
	}
	if strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:") {
		return true
	}
	if strings.HasPrefix(lower, "//") {
		return false
	}
	if strings.HasPrefix(lower, "/") ||
		strings.HasPrefix(lower, "#") ||
		strings.HasPrefix(lower, "?") ||
		strings.HasPrefix(lower, "./") ||
		strings.HasPrefix(lower, "../") {
		return true
	}
	// Bare relative path (e.g. "docs/guide.html"): reject any unrecognized scheme before '/', '?', or '#'.
	for i := 0; i < len(lower); i++ {
		switch lower[i] {
		case ':':
			return false
		case '/', '?', '#':
			return true
		}
	}
	return true
}

func parseHTMLTag(tok string) (name string, isClose bool, attrs string) {
	inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(tok, "<"), ">"))
	if inner == "" || strings.HasPrefix(inner, "!") || strings.HasPrefix(inner, "?") {
		return "", false, ""
	}
	if strings.HasPrefix(inner, "/") {
		isClose = true
		inner = strings.TrimSpace(inner[1:])
	}
	inner = strings.TrimSuffix(inner, "/")
	idx := strings.IndexAny(inner, " \t\r\n")
	if idx < 0 {
		return strings.ToLower(inner), isClose, ""
	}
	return strings.ToLower(inner[:idx]), isClose, inner[idx+1:]
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func collapseSpacesPreserveEdge(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	res := strings.Join(fields, " ")
	if len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
		res = " " + res
	}
	if len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		res += " "
	}
	return res
}

// --- Pure-Go DOCX converter ---

func convertDOCXToMarkdown(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("open docx archive: %w", err)
	}
	var docFile *zip.File
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			docFile = f
			break
		}
	}
	if docFile == nil {
		return "", errors.New("docx missing word/document.xml")
	}
	rc, err := docFile.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	dec := xml.NewDecoder(rc)
	var blocks []string

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("parse docx xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "p":
			p, err := parseDOCXParagraph(dec)
			if err != nil {
				return "", err
			}
			if p != "" {
				blocks = append(blocks, p)
			}
		case "tbl":
			tbl, err := parseDOCXTable(dec)
			if err != nil {
				return "", err
			}
			if tbl != "" {
				blocks = append(blocks, tbl)
			}
		}
	}

	out := strings.Join(blocks, "\n\n")
	if out != "" {
		out += "\n"
	}
	return out, nil
}

func parseDOCXParagraph(dec *xml.Decoder) (string, error) {
	var style string
	var text strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			switch t.Name.Local {
			case "pStyle":
				for _, a := range t.Attr {
					if a.Name.Local == "val" {
						style = a.Value
					}
				}
			case "t":
				var content string
				if err := dec.DecodeElement(&content, &t); err != nil {
					return "", err
				}
				depth-- // DecodeElement consumed the closing tag.
				text.WriteString(content)
			case "tab":
				text.WriteByte('\t')
			case "br", "cr":
				text.WriteByte('\n')
			}
		case xml.EndElement:
			depth--
		}
	}

	body := strings.TrimSpace(text.String())
	if body == "" {
		return "", nil
	}
	if level := docxHeadingLevel(style); level > 0 {
		return strings.Repeat("#", level) + " " + body, nil
	}
	return body, nil
}

func docxHeadingLevel(style string) int {
	s := strings.ToLower(strings.TrimSpace(style))
	if s == "title" {
		return 1
	}
	if strings.HasPrefix(s, "heading") {
		numStr := strings.TrimSpace(strings.TrimPrefix(s, "heading"))
		if n, err := strconv.Atoi(numStr); err == nil && n >= 1 && n <= 6 {
			return n
		}
	}
	return 0
}

func parseDOCXTable(dec *xml.Decoder) (string, error) {
	var rows [][]string
	var curRow []string
	var cellParts []string
	inCell := false
	depth := 1

	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			switch t.Name.Local {
			case "tr":
				curRow = nil
			case "tc":
				inCell = true
				cellParts = nil
			case "p":
				if inCell {
					p, err := parseDOCXParagraph(dec)
					if err != nil {
						return "", err
					}
					depth-- // parseDOCXParagraph consumed </p>.
					if p != "" {
						cellParts = append(cellParts, p)
					}
				}
			}
		case xml.EndElement:
			depth--
			switch t.Name.Local {
			case "tc":
				if inCell {
					curRow = append(curRow, escapeTableCell(strings.Join(cellParts, " ")))
					inCell = false
				}
			case "tr":
				if len(curRow) > 0 {
					rows = append(rows, curRow)
					curRow = nil
				}
			}
		}
	}
	if len(rows) == 0 {
		return "", nil
	}
	cols := 0
	for _, r := range rows {
		if len(r) > cols {
			cols = len(r)
		}
	}
	if cols == 0 {
		return "", nil
	}
	header := padRow(rows[0], cols)
	return renderMarkdownTable(header, rows[1:]), nil
}

// --- Pure-Go PPTX converter ---

var rePPTXSlideName = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)

func convertPPTXToMarkdown(data []byte) (string, int, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", 0, fmt.Errorf("open pptx archive: %w", err)
	}

	type slideFile struct {
		num  int
		file *zip.File
	}
	var slides []slideFile
	for _, f := range zr.File {
		if m := rePPTXSlideName.FindStringSubmatch(f.Name); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				slides = append(slides, slideFile{num: n, file: f})
			}
		}
	}
	sort.Slice(slides, func(i, j int) bool { return slides[i].num < slides[j].num })
	if len(slides) == 0 {
		return "", 0, errors.New("pptx contains no slides")
	}

	var out strings.Builder
	for idx, sf := range slides {
		slideNum := idx + 1
		lines, err := extractPPTXSlideText(sf.file)
		if err != nil {
			return "", 0, err
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		fmt.Fprintf(&out, "<!-- page: %d -->\n\n", slideNum)
		if len(lines) > 0 {
			out.WriteString(strings.Join(lines, "\n\n"))
		}
	}
	out.WriteByte('\n')
	return out.String(), len(slides), nil
}

func extractPPTXSlideText(f *zip.File) ([]string, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	dec := xml.NewDecoder(rc)
	var out []string
	isTitleShape := false
	var curPara strings.Builder
	inPara := false

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse pptx slide xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "sp":
				isTitleShape = false
			case "ph":
				for _, a := range t.Attr {
					if a.Name.Local == "type" && (a.Value == "title" || a.Value == "ctrTitle") {
						isTitleShape = true
					}
				}
			case "p":
				curPara.Reset()
				inPara = true
			case "t":
				if inPara {
					var s string
					if err := dec.DecodeElement(&s, &t); err != nil {
						return nil, err
					}
					curPara.WriteString(s)
				}
			case "br":
				if inPara {
					curPara.WriteByte('\n')
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "p":
				if inPara {
					text := strings.TrimSpace(curPara.String())
					if text != "" {
						if isTitleShape {
							out = append(out, "## "+text)
							isTitleShape = false
						} else {
							out = append(out, text)
						}
					}
					inPara = false
				}
			case "sp":
				isTitleShape = false
			}
		}
	}
	return out, nil
}

// --- Pure-Go XLSX converter ---

var reXLSXSheetName = regexp.MustCompile(`^xl/worksheets/sheet(\d+)\.xml$`)

func convertXLSXToMarkdown(data []byte) (string, int, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", 0, fmt.Errorf("open xlsx archive: %w", err)
	}

	files := make(map[string]*zip.File, len(zr.File))
	filesLower := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		files[f.Name] = f
		filesLower[strings.ToLower(f.Name)] = f
	}
	lookupFile := func(name string) *zip.File {
		if name == "" {
			return nil
		}
		if f, ok := files[name]; ok {
			return f
		}
		return filesLower[strings.ToLower(name)]
	}

	var sharedStrings []string
	if f := lookupFile("xl/sharedStrings.xml"); f != nil {
		sharedStrings, err = parseXLSXSharedStrings(f)
		if err != nil {
			return "", 0, err
		}
	}

	var workbookSheets []xlsxWorkbookSheet
	if f := lookupFile("xl/workbook.xml"); f != nil {
		workbookSheets, _ = parseXLSXWorkbookSheets(f)
	}
	var workbookRels map[string]xlsxRelTarget
	if f := lookupFile("xl/_rels/workbook.xml.rels"); f != nil {
		workbookRels, _ = parseXLSXWorkbookRels(f)
	}

	type sheetFile struct {
		num  int
		file *zip.File
	}
	var fallbackSheets []sheetFile
	for _, f := range zr.File {
		if m := reXLSXSheetName.FindStringSubmatch(f.Name); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				fallbackSheets = append(fallbackSheets, sheetFile{num: n, file: f})
			}
		}
	}
	sort.Slice(fallbackSheets, func(i, j int) bool { return fallbackSheets[i].num < fallbackSheets[j].num })

	type resolvedSheet struct {
		name string
		file *zip.File
	}
	var sheets []resolvedSheet
	if len(workbookSheets) > 0 {
		// Resolve workbook tabs via xl/_rels/workbook.xml.rels in tab order first.
		used := make(map[*zip.File]bool, len(workbookSheets))
		resolvedByIdx := make([]*zip.File, len(workbookSheets))
		skipByIdx := make([]bool, len(workbookSheets))
		for idx, ws := range workbookSheets {
			if ws.RelID == "" || len(workbookRels) == 0 {
				continue
			}
			rel, ok := workbookRels[ws.RelID]
			if !ok {
				continue
			}
			// Skip explicit non-worksheet tabs (e.g. chartsheets) when relationship Type is declared.
			if rel.Type != "" && !strings.HasSuffix(strings.ToLower(rel.Type), "/worksheet") {
				skipByIdx[idx] = true
				continue
			}
			if zf := lookupFile(rel.Target); zf != nil {
				resolvedByIdx[idx] = zf
				used[zf] = true
			}
		}
		// Fall back to unused sorted xl/worksheets/sheet*.xml only for tabs without a matching rel.
		nextFallback := 0
		for idx, ws := range workbookSheets {
			if skipByIdx[idx] {
				continue
			}
			zf := resolvedByIdx[idx]
			if zf == nil {
				for nextFallback < len(fallbackSheets) && used[fallbackSheets[nextFallback].file] {
					nextFallback++
				}
				if nextFallback < len(fallbackSheets) {
					zf = fallbackSheets[nextFallback].file
					used[zf] = true
					nextFallback++
				}
			}
			if zf != nil {
				sheets = append(sheets, resolvedSheet{
					name: strings.TrimSpace(ws.Name),
					file: zf,
				})
			}
		}
	}
	if len(sheets) == 0 {
		for _, sf := range fallbackSheets {
			sheets = append(sheets, resolvedSheet{file: sf.file})
		}
	}
	if len(sheets) == 0 {
		return "", 0, errors.New("xlsx contains no worksheets")
	}

	var out strings.Builder
	for idx, sf := range sheets {
		pageNum := idx + 1
		name := sf.name
		if name == "" {
			name = fmt.Sprintf("Sheet %d", pageNum)
		}
		rows, err := parseXLSXSheetRows(sf.file, sharedStrings)
		if err != nil {
			return "", 0, err
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		fmt.Fprintf(&out, "<!-- page: %d -->\n\n## %s\n\n", pageNum, name)
		if len(rows) > 0 {
			cols := 0
			for _, r := range rows {
				if len(r) > cols {
					cols = len(r)
				}
			}
			if cols > 0 {
				header := padRow(rows[0], cols)
				out.WriteString(renderMarkdownTable(header, rows[1:]))
			}
		}
	}
	out.WriteByte('\n')
	return out.String(), len(sheets), nil
}

func parseXLSXSharedStrings(f *zip.File) ([]string, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	dec := xml.NewDecoder(rc)
	var out []string
	var cur strings.Builder
	inSI := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse xlsx sharedStrings: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inSI = true
				cur.Reset()
			case "t":
				if inSI {
					var s string
					if err := dec.DecodeElement(&s, &t); err != nil {
						return nil, err
					}
					cur.WriteString(s)
				}
			}
		case xml.EndElement:
			if t.Name.Local == "si" && inSI {
				out = append(out, cur.String())
				inSI = false
			}
		}
	}
	return out, nil
}

type xlsxWorkbookSheet struct {
	Name  string
	RelID string
}

type xlsxRelTarget struct {
	Target string
	Type   string
}

func parseXLSXWorkbookSheets(f *zip.File) ([]xlsxWorkbookSheet, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	dec := xml.NewDecoder(rc)
	var sheets []xlsxWorkbookSheet
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "sheet" {
			var sh xlsxWorkbookSheet
			for _, a := range se.Attr {
				switch a.Name.Local {
				case "name":
					sh.Name = a.Value
				case "id":
					sh.RelID = strings.TrimSpace(a.Value)
				}
			}
			sheets = append(sheets, sh)
		}
	}
	return sheets, nil
}

func parseXLSXWorkbookRels(f *zip.File) (map[string]xlsxRelTarget, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	dec := xml.NewDecoder(rc)
	rels := make(map[string]xlsxRelTarget)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "Relationship" {
			var id, target, relType string
			for _, a := range se.Attr {
				switch a.Name.Local {
				case "Id":
					id = strings.TrimSpace(a.Value)
				case "Target":
					target = a.Value
				case "Type":
					relType = strings.TrimSpace(a.Value)
				}
			}
			if id != "" {
				if norm := normalizeXLSXRelTarget(target); norm != "" {
					rels[id] = xlsxRelTarget{Target: norm, Type: relType}
				}
			}
		}
	}
	return rels, nil
}

func normalizeXLSXRelTarget(target string) string {
	t := strings.TrimSpace(strings.ReplaceAll(target, "\\", "/"))
	if t == "" {
		return ""
	}
	var cleaned string
	if strings.HasPrefix(t, "/") {
		cleaned = path.Clean(strings.TrimPrefix(t, "/"))
	} else {
		cleaned = path.Clean(path.Join("xl", t))
	}
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "..") {
		return ""
	}
	return cleaned
}

func parseXLSXSheetRows(f *zip.File, shared []string) ([][]string, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	dec := xml.NewDecoder(rc)
	var rows [][]string
	var curRow []string
	var cellType string
	var cellRef string
	var cellVal strings.Builder
	inRow := false
	inCell := false

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse xlsx sheet: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				inRow = true
				curRow = nil
			case "c":
				if inRow {
					inCell = true
					cellType = ""
					cellRef = ""
					cellVal.Reset()
					for _, a := range t.Attr {
						switch a.Name.Local {
						case "t":
							cellType = a.Value
						case "r":
							cellRef = a.Value
						}
					}
				}
			case "v", "t":
				if inCell {
					var s string
					if err := dec.DecodeElement(&s, &t); err != nil {
						return nil, err
					}
					cellVal.WriteString(s)
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "c":
				if inCell {
					val := strings.TrimSpace(cellVal.String())
					if cellType == "s" {
						if idx, err := strconv.Atoi(val); err == nil && idx >= 0 && idx < len(shared) {
							val = shared[idx]
						}
					}
					colIdx := xlsxColIndex(cellRef)
					if colIdx >= 0 {
						for len(curRow) <= colIdx {
							curRow = append(curRow, "")
						}
						curRow[colIdx] = val
					} else {
						curRow = append(curRow, val)
					}
					inCell = false
				}
			case "row":
				if inRow {
					if hasNonEmptyCell(curRow) {
						rows = append(rows, curRow)
					}
					inRow = false
				}
			}
		}
	}
	return rows, nil
}

func xlsxColIndex(ref string) int {
	if ref == "" {
		return -1
	}
	col := 0
	found := false
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c >= 'A' && c <= 'Z' {
			col = col*26 + int(c-'A'+1)
			found = true
		} else if c >= 'a' && c <= 'z' {
			col = col*26 + int(c-'a'+1)
			found = true
		} else {
			break
		}
	}
	if !found {
		return -1
	}
	return col - 1
}

func hasNonEmptyCell(row []string) bool {
	for _, c := range row {
		if strings.TrimSpace(c) != "" {
			return true
		}
	}
	return false
}

// --- Pure-Go PDF text fallback ---

var (
	rePDFStream       = regexp.MustCompile(`(?s)stream\r?\n(.*?)\r?\n?endstream`)
	rePDFStreamStart  = regexp.MustCompile(`\bstream\r?\n`)
	rePDFObjStart     = regexp.MustCompile(`(?m)(?:^|[\r\n\t\f ])(\d+)\s+\d+\s+obj\b`)
	rePDFEndObj       = regexp.MustCompile(`\bendobj\b`)
	rePDFRootRef      = regexp.MustCompile(`/Root\s+(\d+)\s+\d+\s+R\b`)
	rePDFPagesRef     = regexp.MustCompile(`/Pages\s+(\d+)\s+\d+\s+R\b`)
	rePDFTypeCatalog  = regexp.MustCompile(`/Type\s*/Catalog\b`)
	rePDFTypePages    = regexp.MustCompile(`/Type\s*/Pages\b`)
	rePDFTypePage     = regexp.MustCompile(`/Type\s*/Page\b`)
	rePDFHasParent    = regexp.MustCompile(`/Parent\b`)
	rePDFKidsInline   = regexp.MustCompile(`(?s)/Kids\s*\[([^\]]*)\]`)
	rePDFKidsIndirect = regexp.MustCompile(`/Kids\s+(\d+)\s+\d+\s+R\b`)
	rePDFContentsArr  = regexp.MustCompile(`(?s)/Contents\s*\[([^\]]*)\]`)
	rePDFContentsRef  = regexp.MustCompile(`/Contents\s+(\d+)\s+\d+\s+R\b`)
	rePDFIndirectRef  = regexp.MustCompile(`(\d+)\s+\d+\s+R\b`)
)

func convertPDFNativeFallback(data []byte) (string, int, error) {
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return "", 0, errors.New("invalid PDF header")
	}

	if objs, physicalPages := resolvePDFPageTree(data); len(physicalPages) > 0 {
		var b strings.Builder
		emitted := 0
		for i, pageObjNum := range physicalPages {
			text := extractPDFPageText(objs, pageObjNum)
			if text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			fmt.Fprintf(&b, "<!-- page: %d -->\n\n%s", i+1, text)
			emitted++
		}
		if emitted == 0 {
			return "", 0, errors.New("PDF contains no extractable text (scanned or compressed font encoding); configure Docling Serve for OCR and layout extraction")
		}
		b.WriteByte('\n')
		return b.String(), len(physicalPages), nil
	}

	matches := rePDFStream.FindAllSubmatch(data, -1)
	var pages []string
	for _, m := range matches {
		decoded := decodePDFStream(m[1])
		text := extractPDFTextOperators(decoded)
		if text != "" {
			pages = append(pages, text)
		}
	}

	if len(pages) == 0 {
		return "", 0, errors.New("PDF contains no extractable text (scanned or compressed font encoding); configure Docling Serve for OCR and layout extraction")
	}

	var b strings.Builder
	for i, p := range pages {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "<!-- page: %d -->\n\n%s", i+1, p)
	}
	b.WriteByte('\n')
	return b.String(), len(pages), nil
}

func decodePDFStream(rawStream []byte) []byte {
	decoded := rawStream
	if zr, err := zlib.NewReader(bytes.NewReader(rawStream)); err == nil {
		if unz, err := io.ReadAll(io.LimitReader(zr, 16<<20)); err == nil && len(unz) > 0 {
			decoded = unz
		}
		_ = zr.Close()
	}
	return decoded
}

func parsePDFIndirectObjects(data []byte) map[int][]byte {
	objs := make(map[int][]byte)
	pos := 0
	for pos < len(data) {
		loc := rePDFObjStart.FindSubmatchIndex(data[pos:])
		if loc == nil {
			break
		}
		objNum, err := strconv.Atoi(string(data[pos+loc[2] : pos+loc[3]]))
		bodyStart := pos + loc[1]
		if err != nil {
			pos = bodyStart
			continue
		}
		rest := data[bodyStart:]
		endIdx := findPDFEndObj(rest)
		if endIdx < 0 {
			break
		}
		objs[objNum] = bytes.TrimSpace(rest[:endIdx])
		pos = bodyStart + endIdx + len("endobj")
	}
	return objs
}

func findPDFEndObj(rest []byte) int {
	endLoc := rePDFEndObj.FindIndex(rest)
	if endLoc == nil {
		return -1
	}
	// If this object contains a stream before endobj, jump past endstream first so
	// arbitrary stream payload bytes cannot terminate the object prematurely.
	if stLoc := rePDFStreamStart.FindIndex(rest[:endLoc[0]]); stLoc != nil {
		afterStreamStart := stLoc[1]
		if esIdx := bytes.Index(rest[afterStreamStart:], []byte("endstream")); esIdx >= 0 {
			searchFrom := afterStreamStart + esIdx + len("endstream")
			if nextEnd := rePDFEndObj.FindIndex(rest[searchFrom:]); nextEnd != nil {
				return searchFrom + nextEnd[0]
			}
		}
	}
	return endLoc[0]
}

func pdfObjectDict(body []byte) string {
	if loc := rePDFStreamStart.FindIndex(body); loc != nil {
		return string(body[:loc[0]])
	}
	return string(body)
}

func resolvePDFPageTree(data []byte) (map[int][]byte, []int) {
	objs := parsePDFIndirectObjects(data)
	if len(objs) == 0 {
		return nil, nil
	}
	rootPagesObj, ok := findPDFPagesRoot(data, objs)
	if !ok {
		return objs, nil
	}
	visited := make(map[int]bool)
	var pages []int
	collectPDFPages(objs, rootPagesObj, visited, &pages)
	return objs, pages
}

func findPDFPagesRoot(data []byte, objs map[int][]byte) (int, bool) {
	// 1. Prefer trailer /Root catalog -> /Pages (take last /Root for incremental PDFs).
	if rootMatches := rePDFRootRef.FindAllSubmatch(data, -1); len(rootMatches) > 0 {
		if rootNum, err := strconv.Atoi(string(rootMatches[len(rootMatches)-1][1])); err == nil {
			if body, exists := objs[rootNum]; exists {
				if m := rePDFPagesRef.FindStringSubmatch(pdfObjectDict(body)); m != nil {
					if pagesNum, err := strconv.Atoi(m[1]); err == nil {
						return pagesNum, true
					}
				}
			}
		}
	}

	keys := make([]int, 0, len(objs))
	for k := range objs {
		keys = append(keys, k)
	}
	sort.Ints(keys)

	// 2. Fallback: find /Type /Catalog object -> /Pages.
	for _, k := range keys {
		dict := pdfObjectDict(objs[k])
		if rePDFTypeCatalog.MatchString(dict) {
			if m := rePDFPagesRef.FindStringSubmatch(dict); m != nil {
				if pagesNum, err := strconv.Atoi(m[1]); err == nil {
					return pagesNum, true
				}
			}
		}
	}

	// 3. Fallback: find /Type /Pages object without /Parent.
	for _, k := range keys {
		dict := pdfObjectDict(objs[k])
		if rePDFTypePages.MatchString(dict) && !rePDFHasParent.MatchString(dict) {
			return k, true
		}
	}
	return 0, false
}

func extractPDFIndirectRefs(raw string) []int {
	matches := rePDFIndirectRef.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return nil
	}
	refs := make([]int, 0, len(matches))
	for _, m := range matches {
		if n, err := strconv.Atoi(m[1]); err == nil {
			refs = append(refs, n)
		}
	}
	return refs
}

func collectPDFPages(objs map[int][]byte, objNum int, visited map[int]bool, out *[]int) {
	if visited[objNum] {
		return
	}
	visited[objNum] = true

	body, ok := objs[objNum]
	if !ok {
		return
	}
	dict := pdfObjectDict(body)

	isPages := rePDFTypePages.MatchString(dict)
	isPage := !isPages && rePDFTypePage.MatchString(dict)

	if isPages || (!isPage && (rePDFKidsInline.MatchString(dict) || rePDFKidsIndirect.MatchString(dict))) {
		var kids []int
		if m := rePDFKidsInline.FindStringSubmatch(dict); m != nil {
			kids = extractPDFIndirectRefs(m[1])
		} else if m := rePDFKidsIndirect.FindStringSubmatch(dict); m != nil {
			if refNum, err := strconv.Atoi(m[1]); err == nil {
				if arrBody, ok := objs[refNum]; ok {
					kids = extractPDFIndirectRefs(pdfObjectDict(arrBody))
				}
			}
		}
		for _, kid := range kids {
			collectPDFPages(objs, kid, visited, out)
		}
		return
	}

	if isPage {
		*out = append(*out, objNum)
	}
}

func extractPDFPageText(objs map[int][]byte, pageObjNum int) string {
	body, ok := objs[pageObjNum]
	if !ok {
		return ""
	}
	dict := pdfObjectDict(body)

	var contentRefs []int
	if m := rePDFContentsArr.FindStringSubmatch(dict); m != nil {
		contentRefs = extractPDFIndirectRefs(m[1])
	} else if m := rePDFContentsRef.FindStringSubmatch(dict); m != nil {
		if refNum, err := strconv.Atoi(m[1]); err == nil {
			if target, exists := objs[refNum]; exists && !rePDFStream.Match(target) {
				if nested := extractPDFIndirectRefs(pdfObjectDict(target)); len(nested) > 0 {
					contentRefs = nested
				} else {
					contentRefs = []int{refNum}
				}
			} else {
				contentRefs = []int{refNum}
			}
		}
	}

	var parts []string
	for _, streamObjNum := range contentRefs {
		streamBody, exists := objs[streamObjNum]
		if !exists {
			continue
		}
		m := rePDFStream.FindSubmatch(streamBody)
		if m == nil {
			continue
		}
		decoded := decodePDFStream(m[1])
		text := extractPDFTextOperators(decoded)
		if text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func extractPDFTextOperators(stream []byte) string {
	s := string(stream)
	if !strings.Contains(s, "BT") || !strings.Contains(s, "ET") {
		return ""
	}
	var out strings.Builder
	i := 0
	for i < len(s) {
		bt := strings.Index(s[i:], "BT")
		if bt < 0 {
			break
		}
		start := i + bt + 2
		et := strings.Index(s[start:], "ET")
		if et < 0 {
			break
		}
		block := s[start : start+et]
		extracted := parsePDFTextBlock(block)
		if extracted != "" {
			if out.Len() > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(extracted)
		}
		i = start + et + 2
	}
	return strings.TrimSpace(out.String())
}

func parsePDFTextBlock(block string) string {
	var out strings.Builder
	i := 0
	for i < len(block) {
		switch block[i] {
		case '(':
			str, next := readPDFLiteralString(block, i)
			if str != "" {
				out.WriteString(str)
			}
			i = next
		case '<':
			if i+1 < len(block) && block[i+1] != '<' {
				end := strings.IndexByte(block[i+1:], '>')
				if end >= 0 {
					hexStr := strings.Map(func(r rune) rune {
						if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
							return r
						}
						return -1
					}, block[i+1:i+1+end])
					if len(hexStr)%2 == 1 {
						hexStr += "0"
					}
					if raw, err := hex.DecodeString(hexStr); err == nil {
						out.WriteString(cleanPDFBytes(raw))
					}
					i = i + 2 + end
					continue
				}
			}
			i++
		case 'T':
			if i+1 < len(block) && (block[i+1] == '*' || block[i+1] == 'd' || block[i+1] == 'D') {
				if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") && !strings.HasSuffix(out.String(), " ") {
					out.WriteByte(' ')
				}
			}
			i++
		default:
			i++
		}
	}
	return strings.TrimSpace(out.String())
}

func readPDFLiteralString(s string, start int) (string, int) {
	var b strings.Builder
	depth := 0
	i := start
	for i < len(s) {
		c := s[i]
		if c == '(' {
			if depth > 0 {
				b.WriteByte('(')
			}
			depth++
			i++
			continue
		}
		if c == ')' {
			depth--
			i++
			if depth == 0 {
				break
			}
			b.WriteByte(')')
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case '(', ')', '\\':
				b.WriteByte(s[i])
			case '\r', '\n':
				// line continuation
			default:
				if s[i] >= '0' && s[i] <= '7' {
					end := i + 1
					for end < len(s) && end < i+3 && s[end] >= '0' && s[end] <= '7' {
						end++
					}
					if v, err := strconv.ParseUint(s[i:end], 8, 8); err == nil {
						b.WriteByte(byte(v))
					}
					i = end
					continue
				}
				b.WriteByte(s[i])
			}
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	return cleanPDFBytes([]byte(b.String())), i
}

func cleanPDFBytes(raw []byte) string {
	// Handle UTF-16BE BOM if present.
	if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
		var runes []rune
		for i := 2; i+1 < len(raw); i += 2 {
			r := rune(raw[i])<<8 | rune(raw[i+1])
			if r >= 0x20 || r == '\n' || r == '\t' {
				runes = append(runes, r)
			}
		}
		return string(runes)
	}
	var b strings.Builder
	for _, c := range raw {
		if (c >= 0x20 && c < 0x7f) || c == '\n' || c == '\t' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// --- Helpers ---

func cleanUTF8(data []byte) string {
	s := string(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	s = strings.ToValidUTF8(s, "\uFFFD")
	return normalizeNewlines(s)
}

func wrapCodeBlock(content, lang string) string {
	fence := "```"
	for strings.Contains(content, fence) {
		fence += "`"
	}
	content = strings.TrimRight(content, "\n")
	return fence + lang + "\n" + content + "\n" + fence + "\n"
}

func isCodeContentType(ct string) bool {
	switch ct {
	case "application/json", "application/xml", "text/xml", "application/yaml",
		"application/x-yaml", "application/toml", "application/javascript",
		"text/javascript", "application/sql", "application/x-sh", "text/css":
		return true
	}
	return strings.HasSuffix(ct, "+json") || strings.HasSuffix(ct, "+xml")
}

func langFromContentType(ct string) string {
	switch {
	case ct == "application/json" || strings.HasSuffix(ct, "+json"):
		return "json"
	case ct == "application/xml" || ct == "text/xml" || strings.HasSuffix(ct, "+xml"):
		return "xml"
	case ct == "application/yaml" || ct == "application/x-yaml":
		return "yaml"
	case ct == "application/toml":
		return "toml"
	case ct == "application/javascript" || ct == "text/javascript":
		return "js"
	case ct == "application/sql":
		return "sql"
	case ct == "text/css":
		return "css"
	default:
		return ""
	}
}

func contentTypeForExt(ext string) string {
	switch ext {
	case "md", "markdown":
		return "text/markdown; charset=utf-8"
	case "txt", "log", "ini", "env":
		return "text/plain; charset=utf-8"
	case "csv":
		return "text/csv; charset=utf-8"
	case "tsv":
		return "text/tab-separated-values; charset=utf-8"
	case "html", "htm":
		return "text/html; charset=utf-8"
	case "json":
		return "application/json"
	case "xml":
		return "application/xml"
	case "pdf":
		return "application/pdf"
	case "docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case "pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case "xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "bmp":
		return "image/bmp"
	case "tiff", "tif":
		return "image/tiff"
	default:
		return "application/octet-stream"
	}
}

func countPageMarkers(md string) int {
	maxPage := 0
	for _, line := range strings.Split(md, "\n") {
		if m := rePageMarker.FindStringSubmatch(line); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n > maxPage {
				maxPage = n
			}
		}
	}
	return maxPage
}

func (c *Converter) logWarn(msg string, args ...any) {
	if c != nil && c.Logger != nil {
		c.Logger.Warn(msg, args...)
	}
}
