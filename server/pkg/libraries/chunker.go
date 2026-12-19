package libraries

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const (
	chunkTargetChars  = 2200
	chunkOverlapChars = 200
)

var (
	rePageMarker  = regexp.MustCompile(`(?i)^\s*<!--\s*(?:page|slide)\s*:\s*(\d+)\s*-->\s*$`)
	reSheetMarker = regexp.MustCompile(`(?i)^\s*<!--\s*sheet\s*:\s*(.+?)\s*-->\s*$`)
	reATXHeading  = regexp.MustCompile(`^(#{1,6})(?:\s+(.*?))?\s*#*\s*$`)
	reTableSep    = regexp.MustCompile(`^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)+\|?\s*$`)
)

type headingLevel struct {
	level int
	text  string
}

type mdBlock struct {
	kind        string // "heading" | "code" | "table" | "paragraph"
	text        string
	charStart   int
	charEnd     int
	headingPath string
	pageNumber  *int
	fenceHeader string // for code blocks, e.g. "```go"
	fenceClose  string // e.g. "```"
	tableHeader string // for tables, header + separator lines
}

// ChunkMarkdown splits Markdown into structure-aware overlapping chunks and returns
// the chunks together with the detected pageCount (0 when no page markers appear).
func ChunkMarkdown(markdown string, title string) ([]ChunkDraft, int) {
	norm := normalizeNewlines(markdown)
	if strings.TrimSpace(norm) == "" {
		return []ChunkDraft{}, 0
	}

	blocks, pageCount := parseMarkdownBlocks(norm)
	if len(blocks) == 0 {
		return []ChunkDraft{}, pageCount
	}

	// Expand any oversized single block cleanly while preserving code fences and table headers.
	var pieces []mdBlock
	for _, b := range blocks {
		if len(b.text) <= chunkTargetChars {
			pieces = append(pieces, b)
			continue
		}
		pieces = append(pieces, splitOversizeBlock(b, chunkTargetChars)...)
	}

	// Pack pieces into chunks respecting section/page boundaries and adding ~200 char overlap
	// between consecutive chunks inside the same section/page.
	var drafts []ChunkDraft
	var curParts []string
	var curStart, curEnd int
	var curHeading string
	var curPage *int
	curLen := 0
	lastHeading := ""
	var lastPage *int
	lastTail := ""

	flush := func(sectionChanged bool) {
		if len(curParts) == 0 {
			return
		}
		content := strings.TrimSpace(strings.Join(curParts, "\n\n"))
		if content != "" {
			if curHeading == "" && strings.TrimSpace(title) != "" {
				// Leave heading_path empty when the document has no headings;
				// title is stored on the document row and indexed alongside chunks.
			}
			drafts = append(drafts, ChunkDraft{
				ChunkIndex:  len(drafts),
				HeadingPath: curHeading,
				PageNumber:  copyIntPtr(curPage),
				CharStart:   curStart,
				CharEnd:     curEnd,
				TokenCount:  estimateTokens(content),
				Content:     content,
			})
			if !sectionChanged {
				lastTail = trailingOverlap(content, chunkOverlapChars)
			} else {
				lastTail = ""
			}
			lastHeading = curHeading
			lastPage = copyIntPtr(curPage)
		}
		curParts = nil
		curLen = 0
	}

	for i, p := range pieces {
		text := strings.TrimSpace(p.text)
		if text == "" {
			continue
		}

		// Determine if this piece forces a boundary (page change or new top-level heading when buffer is sizable).
		pageChanged := len(curParts) > 0 && !equalIntPtr(curPage, p.pageNumber)
		headingChanged := len(curParts) > 0 && p.kind == "heading" && curLen >= chunkTargetChars/2

		if pageChanged || headingChanged {
			flush(true)
		}

		// Avoid orphaning a heading at the end of a chunk if the heading + next block can't fit.
		if p.kind == "heading" && len(curParts) > 0 && i+1 < len(pieces) {
			nextLen := len(strings.TrimSpace(pieces[i+1].text))
			if curLen+2+len(text)+2+nextLen > chunkTargetChars && curLen >= chunkTargetChars/3 {
				flush(true)
			}
		}

		addLen := len(text)
		if len(curParts) > 0 {
			addLen += 2
		}

		if len(curParts) > 0 && curLen+addLen > chunkTargetChars {
			sameSection := curHeading == p.headingPath && equalIntPtr(curPage, p.pageNumber)
			flush(!sameSection)
		}

		if len(curParts) == 0 {
			curStart = p.charStart
			curHeading = p.headingPath
			curPage = copyIntPtr(p.pageNumber)
			// Prepend overlap if continuing the same heading and page.
			if lastTail != "" && lastHeading == curHeading && equalIntPtr(lastPage, curPage) && p.kind != "heading" {
				if len(lastTail)+2+len(text) <= chunkTargetChars+chunkOverlapChars {
					curParts = append(curParts, lastTail)
					curLen = len(lastTail)
				}
			}
			lastTail = ""
		}

		if len(curParts) > 0 {
			curLen += 2
		}
		curParts = append(curParts, text)
		curLen += len(text)
		curEnd = p.charEnd
		// Keep the most specific heading path if a heading was added into a chunk that started before it.
		if p.headingPath != "" && curHeading == "" {
			curHeading = p.headingPath
		}
	}

	flush(true)
	return drafts, pageCount
}

func normalizeNewlines(s string) string {
	s = strings.TrimPrefix(s, "\uFEFF")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

type lineSpan struct {
	text  string
	start int
	end   int
}

func splitLineSpans(s string) []lineSpan {
	var spans []lineSpan
	pos := 0
	for pos <= len(s) {
		idx := strings.IndexByte(s[pos:], '\n')
		if idx < 0 {
			spans = append(spans, lineSpan{text: s[pos:], start: pos, end: len(s)})
			break
		}
		spans = append(spans, lineSpan{text: s[pos : pos+idx], start: pos, end: pos + idx})
		pos += idx + 1
		if pos == len(s) {
			break
		}
	}
	return spans
}

func parseMarkdownBlocks(norm string) ([]mdBlock, int) {
	lines := splitLineSpans(norm)
	var blocks []mdBlock
	var stack []headingLevel
	var curPage *int
	maxPage := 0

	setPage := func(n int) {
		if n < 1 {
			n = 1
		}
		p := n
		curPage = &p
		if n > maxPage {
			maxPage = n
		}
	}

	currentHeadingPath := func() string {
		if len(stack) == 0 {
			return ""
		}
		parts := make([]string, len(stack))
		for i, h := range stack {
			parts[i] = h.text
		}
		return strings.Join(parts, " > ")
	}

	i := 0
	for i < len(lines) {
		raw := lines[i].text

		// Form feed page break (\f).
		if strings.ContainsRune(raw, '\f') {
			parts := strings.Split(raw, "\f")
			offset := lines[i].start
			for pi, part := range parts {
				if pi > 0 {
					if curPage == nil {
						setPage(2)
					} else {
						setPage(*curPage + 1)
					}
				}
				trimmed := strings.TrimSpace(part)
				if trimmed != "" {
					blocks = append(blocks, mdBlock{
						kind:        "paragraph",
						text:        trimmed,
						charStart:   offset,
						charEnd:     offset + len(part),
						headingPath: currentHeadingPath(),
						pageNumber:  copyIntPtr(curPage),
					})
				}
				offset += len(part) + 1
			}
			i++
			continue
		}

		// Blank line.
		if strings.TrimSpace(raw) == "" {
			i++
			continue
		}

		// Page or slide marker comment.
		if m := rePageMarker.FindStringSubmatch(raw); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				setPage(n)
			}
			i++
			continue
		}

		// Sheet marker comment.
		if m := reSheetMarker.FindStringSubmatch(raw); m != nil {
			if curPage == nil {
				setPage(1)
			} else {
				setPage(*curPage + 1)
			}
			sheetName := strings.TrimSpace(m[1])
			if sheetName != "" {
				stack = pushHeading(stack, 1, sheetName)
			}
			i++
			continue
		}

		// Fenced code block (``` or ~~~).
		if fenceChar, fenceLen, ok := parseFenceOpen(raw); ok {
			start := lines[i].start
			end := lines[i].end
			header := strings.TrimRight(raw, " \t")
			var buf []string
			buf = append(buf, raw)
			i++
			closed := false
			for i < len(lines) {
				buf = append(buf, lines[i].text)
				end = lines[i].end
				if isFenceClose(lines[i].text, fenceChar, fenceLen) {
					i++
					closed = true
					break
				}
				i++
			}
			closeFence := strings.Repeat(string(fenceChar), fenceLen)
			if !closed {
				buf = append(buf, closeFence)
			}
			blocks = append(blocks, mdBlock{
				kind:        "code",
				text:        strings.Join(buf, "\n"),
				charStart:   start,
				charEnd:     end,
				headingPath: currentHeadingPath(),
				pageNumber:  copyIntPtr(curPage),
				fenceHeader: header,
				fenceClose:  closeFence,
			})
			continue
		}

		// ATX heading (# .. ######).
		if m := reATXHeading.FindStringSubmatch(raw); m != nil {
			level := len(m[1])
			text := strings.TrimSpace(m[2])
			if text != "" {
				stack = pushHeading(stack, level, text)
				blocks = append(blocks, mdBlock{
					kind:        "heading",
					text:        strings.TrimSpace(raw),
					charStart:   lines[i].start,
					charEnd:     lines[i].end,
					headingPath: currentHeadingPath(),
					pageNumber:  copyIntPtr(curPage),
				})
				i++
				continue
			}
		}

		// Markdown table (line with '|' followed by separator line).
		if strings.Contains(raw, "|") && i+1 < len(lines) && reTableSep.MatchString(lines[i+1].text) {
			start := lines[i].start
			end := lines[i+1].end
			tableHeader := raw + "\n" + lines[i+1].text
			var buf []string
			buf = append(buf, raw, lines[i+1].text)
			i += 2
			for i < len(lines) {
				trimmed := strings.TrimSpace(lines[i].text)
				if trimmed == "" || !strings.Contains(trimmed, "|") || rePageMarker.MatchString(trimmed) || reSheetMarker.MatchString(trimmed) {
					break
				}
				buf = append(buf, lines[i].text)
				end = lines[i].end
				i++
			}
			blocks = append(blocks, mdBlock{
				kind:        "table",
				text:        strings.Join(buf, "\n"),
				charStart:   start,
				charEnd:     end,
				headingPath: currentHeadingPath(),
				pageNumber:  copyIntPtr(curPage),
				tableHeader: tableHeader,
			})
			continue
		}

		// Regular paragraph / list / blockquote until blank line or structural break.
		start := lines[i].start
		end := lines[i].end
		var buf []string
		buf = append(buf, raw)
		i++
		for i < len(lines) {
			next := lines[i].text
			if strings.TrimSpace(next) == "" ||
				strings.ContainsRune(next, '\f') ||
				rePageMarker.MatchString(next) ||
				reSheetMarker.MatchString(next) ||
				reATXHeading.MatchString(next) {
				break
			}
			if _, _, isFence := parseFenceOpen(next); isFence {
				break
			}
			if strings.Contains(next, "|") && i+1 < len(lines) && reTableSep.MatchString(lines[i+1].text) {
				break
			}
			buf = append(buf, next)
			end = lines[i].end
			i++
		}
		blocks = append(blocks, mdBlock{
			kind:        "paragraph",
			text:        strings.Join(buf, "\n"),
			charStart:   start,
			charEnd:     end,
			headingPath: currentHeadingPath(),
			pageNumber:  copyIntPtr(curPage),
		})
	}

	return blocks, maxPage
}

func pushHeading(stack []headingLevel, level int, text string) []headingLevel {
	for len(stack) > 0 && stack[len(stack)-1].level >= level {
		stack = stack[:len(stack)-1]
	}
	return append(stack, headingLevel{level: level, text: text})
}

func parseFenceOpen(line string) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Backtick info strings may not contain backticks.
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceClose(line string, ch byte, minLen int) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func splitOversizeBlock(b mdBlock, limit int) []mdBlock {
	switch b.kind {
	case "table":
		return splitOversizeTable(b, limit)
	case "code":
		return splitOversizeCode(b, limit)
	default:
		return splitOversizeProse(b, limit)
	}
}

func splitOversizeTable(b mdBlock, limit int) []mdBlock {
	lines := strings.Split(b.text, "\n")
	if len(lines) <= 3 {
		return splitOversizeProse(b, limit)
	}
	header := lines[0] + "\n" + lines[1]
	rows := lines[2:]

	var out []mdBlock
	var cur []string
	curLen := len(header)
	offset := b.charStart + len(header) + 1
	chunkStart := b.charStart

	flush := func(end int) {
		if len(cur) == 0 {
			return
		}
		out = append(out, mdBlock{
			kind:        "table",
			text:        header + "\n" + strings.Join(cur, "\n"),
			charStart:   chunkStart,
			charEnd:     end,
			headingPath: b.headingPath,
			pageNumber:  copyIntPtr(b.pageNumber),
			tableHeader: header,
		})
		cur = nil
		curLen = len(header)
	}

	for _, row := range rows {
		rowLen := len(row) + 1
		if len(cur) > 0 && curLen+rowLen > limit {
			flush(offset)
			chunkStart = offset
		}
		cur = append(cur, row)
		curLen += rowLen
		offset += rowLen
	}
	flush(b.charEnd)
	return out
}

func splitOversizeCode(b mdBlock, limit int) []mdBlock {
	lines := strings.Split(b.text, "\n")
	if len(lines) <= 2 {
		return splitOversizeProse(b, limit)
	}
	openFence := b.fenceHeader
	if openFence == "" {
		openFence = lines[0]
	}
	closeFence := b.fenceClose
	if closeFence == "" {
		closeFence = "```"
	}
	bodyLines := lines[1 : len(lines)-1]
	overhead := len(openFence) + len(closeFence) + 2

	var out []mdBlock
	var cur []string
	curLen := overhead
	offset := b.charStart + len(lines[0]) + 1
	chunkStart := b.charStart

	flush := func(end int) {
		if len(cur) == 0 {
			return
		}
		out = append(out, mdBlock{
			kind:        "code",
			text:        openFence + "\n" + strings.Join(cur, "\n") + "\n" + closeFence,
			charStart:   chunkStart,
			charEnd:     end,
			headingPath: b.headingPath,
			pageNumber:  copyIntPtr(b.pageNumber),
			fenceHeader: openFence,
			fenceClose:  closeFence,
		})
		cur = nil
		curLen = overhead
	}

	for _, line := range bodyLines {
		// Hard-split extremely long single code lines.
		if len(line)+overhead > limit {
			flush(offset)
			maxLine := max(200, limit-overhead)
			for pos := 0; pos < len(line); {
				end := min(len(line), pos+maxLine)
				end = snapUTF8Boundary(line, pos, end)
				part := line[pos:end]
				out = append(out, mdBlock{
					kind:        "code",
					text:        openFence + "\n" + part + "\n" + closeFence,
					charStart:   offset + pos,
					charEnd:     offset + end,
					headingPath: b.headingPath,
					pageNumber:  copyIntPtr(b.pageNumber),
					fenceHeader: openFence,
					fenceClose:  closeFence,
				})
				pos = end
			}
			offset += len(line) + 1
			chunkStart = offset
			continue
		}

		if len(cur) > 0 && curLen+len(line)+1 > limit {
			flush(offset)
			chunkStart = offset
		}
		cur = append(cur, line)
		curLen += len(line) + 1
		offset += len(line) + 1
	}
	flush(b.charEnd)
	return out
}

func splitOversizeProse(b mdBlock, limit int) []mdBlock {
	text := b.text
	var out []mdBlock
	pos := 0
	for pos < len(text) {
		remaining := len(text) - pos
		if remaining <= limit {
			piece := strings.TrimSpace(text[pos:])
			if piece != "" {
				out = append(out, mdBlock{
					kind:        b.kind,
					text:        piece,
					charStart:   b.charStart + pos,
					charEnd:     b.charEnd,
					headingPath: b.headingPath,
					pageNumber:  copyIntPtr(b.pageNumber),
				})
			}
			break
		}

		end := findSplitPoint(text, pos, pos+limit)
		if end <= pos {
			end = snapUTF8Boundary(text, pos, pos+limit)
		}
		piece := strings.TrimSpace(text[pos:end])
		if piece != "" {
			out = append(out, mdBlock{
				kind:        b.kind,
				text:        piece,
				charStart:   b.charStart + pos,
				charEnd:     b.charStart + end,
				headingPath: b.headingPath,
				pageNumber:  copyIntPtr(b.pageNumber),
			})
		}
		pos = end
		for pos < len(text) && (text[pos] == ' ' || text[pos] == '\t' || text[pos] == '\n') {
			pos++
		}
	}
	return out
}

func findSplitPoint(s string, start, maxEnd int) int {
	if maxEnd >= len(s) {
		return len(s)
	}
	maxEnd = snapUTF8Boundary(s, start, maxEnd)
	minSearch := start + (maxEnd-start)/2

	// 1. Prefer newline boundary.
	if idx := strings.LastIndexByte(s[minSearch:maxEnd], '\n'); idx >= 0 {
		return minSearch + idx + 1
	}
	// 2. Prefer sentence boundary (. ! ? followed by whitespace).
	for i := maxEnd - 1; i > minSearch; i-- {
		c := s[i-1]
		if (c == '.' || c == '!' || c == '?') && (s[i] == ' ' || s[i] == '\n' || s[i] == '\t') {
			return i
		}
	}
	// 3. Prefer whitespace boundary.
	for i := maxEnd - 1; i > minSearch; i-- {
		if unicode.IsSpace(rune(s[i])) {
			return i
		}
	}
	return maxEnd
}

func snapUTF8Boundary(s string, start, end int) int {
	if end >= len(s) {
		return len(s)
	}
	for end > start && (s[end]&0xC0) == 0x80 {
		end--
	}
	if end <= start {
		// Advance past single multi-byte rune.
		end = start + 1
		for end < len(s) && (s[end]&0xC0) == 0x80 {
			end++
		}
	}
	return end
}

func trailingOverlap(content string, maxChars int) string {
	if maxChars <= 0 || len(content) <= maxChars {
		return strings.TrimSpace(content)
	}
	// Don't pull raw code fence fragments into overlap as malformed markdown.
	if strings.HasSuffix(strings.TrimSpace(content), "```") || strings.HasSuffix(strings.TrimSpace(content), "~~~") {
		return ""
	}
	start := len(content) - maxChars
	for start < len(content) && (content[start]&0xC0) == 0x80 {
		start++
	}
	// Snap forward to next whitespace so we don't cut a word in half.
	if idx := strings.IndexAny(content[start:], " \t\n"); idx >= 0 && start+idx+1 < len(content) {
		start += idx + 1
	}
	return strings.TrimSpace(content[start:])
}

func estimateTokens(s string) int {
	n := (len(s) + 3) / 4
	if n < 1 && len(s) > 0 {
		return 1
	}
	return n
}

func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func equalIntPtr(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
