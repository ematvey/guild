package spaces

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

const (
	parentTargetChars = 6400
	parentMaxChars    = 8000
	chunkTargetChars  = 1500
	chunkOverlapChars = 180
	maxBBoxesPerChunk = 12
)

var (
	rePageMarker  = regexp.MustCompile(`(?i)^\s*<!--\s*(?:page|slide)\s*:\s*(\d+)\s*-->\s*$`)
	reSheetMarker = regexp.MustCompile(`(?i)^\s*<!--\s*sheet\s*:\s*(.+?)\s*-->\s*$`)
	reATXHeading  = regexp.MustCompile(`^(#{1,6})(?:\s+(.*?))?\s*#*\s*$`)
	reTableSep    = regexp.MustCompile(`^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)+\|?\s*$`)
	reChunkHTMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	reChunkHTMLBreak   = regexp.MustCompile(`(?i)<br\s*/?>`)
	reChunkHTMLTag     = regexp.MustCompile(`</?[a-zA-Z][a-zA-Z0-9-]*(?:\s+[^<>]*?)?/?>`)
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

// ChunkMarkdown splits Markdown into hierarchical parent-child overlapping chunks and returns
// the chunks together with the detected pageCount (0 when no page markers appear).
func ChunkMarkdown(markdown string, title string) ([]ChunkDraft, int) {
	return ChunkMarkdownHierarchical(markdown, title, nil)
}

type parentSection struct {
	index   int
	pieces  []mdBlock
	content string
}

// ChunkMarkdownHierarchical builds two-tier parent-child chunks (parent sections up to ~6,400 chars
// and focused child chunks targeting ~1,500 chars with ~180 char overlap), preserving code fences,
// Markdown table headers, heading paths, and page numbers, and optionally attaching normalized PDF
// bounding boxes from Docling text spans.
func ChunkMarkdownHierarchical(markdown string, title string, spans []TextSpanBBox) ([]ChunkDraft, int) {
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

	// Tier 1: Group adjacent pieces into parent sections (~6,400 chars, capped at 8,000 chars).
	parents := groupIntoParentSections(pieces)

	// Tier 2: Pack pieces inside each parent into focused child chunks (~1,500 chars, ~180 overlap).
	var drafts []ChunkDraft
	for _, sec := range parents {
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
			content := stripHTMLForIndexing(strings.Join(curParts, "\n\n"))
			if content != "" {
				_ = title // title is stored on the document row and indexed via ContextPrefix.
				drafts = append(drafts, ChunkDraft{
					ChunkIndex:    len(drafts),
					ParentIndex:   sec.index,
					ParentContent: stripHTMLForIndexing(sec.content),
					HeadingPath:   curHeading,
					PageNumber:    copyIntPtr(curPage),
					CharStart:     curStart,
					CharEnd:       curEnd,
					TokenCount:    estimateTokens(content),
					Content:       content,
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

		for i, p := range sec.pieces {
			text := strings.TrimSpace(p.text)
			if text == "" {
				continue
			}

			// Determine if this piece forces a boundary (page change or new heading when buffer is sizable).
			pageChanged := len(curParts) > 0 && !equalIntPtr(curPage, p.pageNumber)
			headingChanged := len(curParts) > 0 && p.kind == "heading" && curLen >= chunkTargetChars/2

			if pageChanged || headingChanged {
				flush(true)
			}

			// Avoid orphaning a heading at the end of a chunk if the heading + next block can't fit.
			if p.kind == "heading" && len(curParts) > 0 && i+1 < len(sec.pieces) {
				nextLen := len(strings.TrimSpace(sec.pieces[i+1].text))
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
	}

	if len(spans) > 0 && len(drafts) > 0 {
		AttachBBoxesToChunks(drafts, spans)
		for _, c := range drafts {
			if c.PageNumber != nil && *c.PageNumber > pageCount {
				pageCount = *c.PageNumber
			}
			for _, b := range c.BBoxes {
				if b.Page > pageCount {
					pageCount = b.Page
				}
			}
		}
	}

	return drafts, pageCount
}

func groupIntoParentSections(pieces []mdBlock) []parentSection {
	var sections []parentSection
	var curPieces []mdBlock
	var curTexts []string
	curLen := 0
	curTopHeading := ""
	var curPage *int

	flushParent := func() {
		if len(curPieces) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(curTexts, "\n\n"))
		if len(joined) > parentMaxChars {
			end := snapUTF8Boundary(joined, 0, parentMaxChars)
			joined = strings.TrimSpace(joined[:end])
		}
		sections = append(sections, parentSection{
			index:   len(sections),
			pieces:  curPieces,
			content: joined,
		})
		curPieces = nil
		curTexts = nil
		curLen = 0
		curTopHeading = ""
		curPage = nil
	}

	for _, p := range pieces {
		text := strings.TrimSpace(p.text)
		if text == "" {
			continue
		}
		nextTop := topHeadingSegment(p.headingPath)
		isH1 := p.kind == "heading" && strings.HasPrefix(text, "# ")

		if len(curPieces) > 0 {
			topChanged := curTopHeading != "" && nextTop != "" && curTopHeading != nextTop
			unheadedPageBreak := curTopHeading == "" && nextTop == "" && !equalIntPtr(curPage, p.pageNumber) && curLen >= parentTargetChars/2
			wouldOverflow := curLen+2+len(text) > parentTargetChars
			if isH1 || topChanged || unheadedPageBreak || wouldOverflow {
				flushParent()
			}
		}

		if len(curPieces) == 0 {
			curTopHeading = nextTop
			curPage = copyIntPtr(p.pageNumber)
		} else if curTopHeading == "" && nextTop != "" {
			curTopHeading = nextTop
		}
		if len(curTexts) > 0 {
			curLen += 2
		}
		curPieces = append(curPieces, p)
		curTexts = append(curTexts, text)
		curLen += len(text)
	}
	flushParent()
	return sections
}

func topHeadingSegment(headingPath string) string {
	if headingPath == "" {
		return ""
	}
	if idx := strings.Index(headingPath, " > "); idx >= 0 {
		return strings.TrimSpace(headingPath[:idx])
	}
	return strings.TrimSpace(headingPath)
}

var htmlEntityReplacer = strings.NewReplacer(
	"&nbsp;", " ",
	"&amp;", "&",
	"&lt;", "<",
	"&gt;", ">",
	"&quot;", `"`,
	"&#39;", "'",
)

// stripHTMLForIndexing removes HTML comments and markup tags from prose outside
// fenced code blocks and inline code spans so indexed chunks and search previews
// never expose raw HTML tags while preserving code snippets like generics and HTML comments.
func stripHTMLForIndexing(s string) string {
	if !strings.Contains(s, "<") && !strings.Contains(s, "&") {
		return strings.TrimSpace(s)
	}
	lines := strings.Split(s, "\n")
	var out []string
	var proseLines []string
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	flushProse := func() {
		if len(proseLines) == 0 {
			return
		}
		out = append(out, cleanHTMLProseBlock(strings.Join(proseLines, "\n")))
		proseLines = proseLines[:0]
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if fc, fl := detectFenceOpen(trimmed); fl >= 3 {
				flushProse()
				inFence = true
				fenceChar = fc
				fenceLen = fl
				out = append(out, line)
				continue
			}
			proseLines = append(proseLines, line)
		} else {
			out = append(out, line)
			if isChunkFenceClose(trimmed, fenceChar, fenceLen) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
		}
	}
	flushProse()

	joined := strings.Join(out, "\n")
	for strings.Contains(joined, "\n\n\n") {
		joined = strings.ReplaceAll(joined, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(joined)
}

func detectFenceOpen(trimmed string) (byte, int) {
	if len(trimmed) < 3 {
		return 0, 0
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n >= 3 {
		// CommonMark: backtick fence info strings cannot contain backticks (prevents misclassifying
		// single-line inline code spans like ```code``` as an unclosed fenced block).
		if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
			return 0, 0
		}
		return ch, n
	}
	return 0, 0
}

func isChunkFenceClose(trimmed string, ch byte, minLen int) bool {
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

func findClosingBackticks(s, delim string) int {
	n := len(delim)
	for i := 0; i < len(s); {
		idx := strings.IndexByte(s[i:], '`')
		if idx < 0 {
			return -1
		}
		start := i + idx
		end := start
		for end < len(s) && s[end] == '`' {
			end++
		}
		if end-start == n {
			return start
		}
		i = end
	}
	return -1
}

func cleanHTMLProseBlock(block string) string {
	if !strings.Contains(block, "<") && !strings.Contains(block, "&") {
		return block
	}
	var b strings.Builder
	b.Grow(len(block))
	i := 0
	for i < len(block) {
		tickIdx := strings.IndexByte(block[i:], '`')
		commentIdx := strings.Index(block[i:], "<!--")
		if tickIdx < 0 && commentIdx < 0 {
			b.WriteString(cleanHTMLFragment(block[i:]))
			break
		}
		if commentIdx >= 0 && (tickIdx < 0 || commentIdx < tickIdx) {
			if commentIdx > 0 {
				b.WriteString(cleanHTMLFragment(block[i : i+commentIdx]))
			}
			commentStart := i + commentIdx
			closeRel := strings.Index(block[commentStart+4:], "-->")
			if closeRel < 0 {
				b.WriteString(cleanHTMLFragment(block[commentStart : commentStart+4]))
				i = commentStart + 4
				continue
			}
			i = commentStart + 4 + closeRel + 3
			continue
		}

		if tickIdx > 0 {
			b.WriteString(cleanHTMLFragment(block[i : i+tickIdx]))
		}
		start := i + tickIdx
		endTick := start
		for endTick < len(block) && block[endTick] == '`' {
			endTick++
		}
		delim := block[start:endTick]
		closeIdx := findClosingBackticks(block[endTick:], delim)
		if closeIdx < 0 || strings.Contains(block[endTick:endTick+closeIdx], "\n\n") {
			b.WriteString(delim)
			i = endTick
			continue
		}
		codeEnd := endTick + closeIdx + len(delim)
		b.WriteString(block[start:codeEnd])
		i = codeEnd
	}
	return b.String()
}

func cleanHTMLFragment(s string) string {
	s = reChunkHTMLComment.ReplaceAllString(s, "")
	s = reChunkHTMLBreak.ReplaceAllString(s, "\n")
	s = reChunkHTMLTag.ReplaceAllString(s, "")
	s = htmlEntityReplacer.Replace(s)
	return s
}

// AttachBBoxesToChunks maps normalized Docling text-span bounding boxes onto child chunks,
// preserving highlights across contiguous multi-page chunks (including mid-paragraph splits),
// merges adjacent boxes on the same page, caps to maxBBoxesPerChunk, and backfills PageNumber
// with the first matched page when a chunk lacks an explicit page marker.
func AttachBBoxesToChunks(chunks []ChunkDraft, spans []TextSpanBBox) {
	if len(chunks) == 0 || len(spans) == 0 {
		return
	}

	type preppedSpan struct {
		span       TextSpanBBox
		norm       string
		tokens     map[string]struct{}
		headPhrase string
		tailPhrase string
	}

	edgePhrases := func(norm string) (string, string) {
		words := strings.Fields(norm)
		if len(words) < 6 {
			return "", ""
		}
		head := strings.Join(words[:6], " ")
		tail := strings.Join(words[len(words)-6:], " ")
		if len(head) < 28 {
			head = ""
		}
		if len(tail) < 28 {
			tail = ""
		}
		return head, tail
	}

	allPrepped := make([]preppedSpan, 0, len(spans))
	byPage := make(map[int][]preppedSpan)
	for _, sp := range spans {
		n := normalizeForBBoxMatch(sp.Text)
		if len(n) < 4 {
			continue
		}
		head, tail := edgePhrases(n)
		ps := preppedSpan{
			span:       sp,
			norm:       n,
			tokens:     significantTokens(n),
			headPhrase: head,
			tailPhrase: tail,
		}
		allPrepped = append(allPrepped, ps)
		if sp.Page > 0 {
			byPage[sp.Page] = append(byPage[sp.Page], ps)
		}
	}
	if len(allPrepped) == 0 {
		return
	}

	matchSpan := func(
		normChunk string,
		chunkLines []string,
		chunkTokens map[string]struct{},
		chunkHead, chunkTail string,
		ps preppedSpan,
	) int {
		if len(ps.norm) >= 6 && strings.Contains(normChunk, ps.norm) {
			return len(ps.norm)
		}
		for _, ln := range chunkLines {
			if len(ln) >= 12 && strings.Contains(ps.norm, ln) {
				return len(ln)
			}
		}
		// Cross-page / mid-paragraph boundary matches: handle paragraphs split across
		// a page break or clipped at the start/end of a chunk.
		if ps.tailPhrase != "" && strings.Contains(normChunk, ps.tailPhrase) {
			return len(ps.tailPhrase)
		}
		if ps.headPhrase != "" && strings.Contains(normChunk, ps.headPhrase) {
			return len(ps.headPhrase)
		}
		if chunkHead != "" && strings.Contains(ps.norm, chunkHead) {
			return len(chunkHead)
		}
		if chunkTail != "" && strings.Contains(ps.norm, chunkTail) {
			return len(chunkTail)
		}
		if len(ps.tokens) >= 4 && len(chunkTokens) > 0 {
			overlap := 0
			for tok := range ps.tokens {
				if _, ok := chunkTokens[tok]; ok {
					overlap++
				}
			}
			if float64(overlap)/float64(len(ps.tokens)) >= 0.65 {
				return overlap * 5
			}
		}
		return 0
	}

	prevEndPage := 0
	for i := range chunks {
		normChunk := normalizeForBBoxMatch(chunks[i].Content)
		if len(normChunk) < 4 {
			continue
		}
		var chunkLines []string
		for _, rawLine := range strings.Split(chunks[i].Content, "\n") {
			if nl := normalizeForBBoxMatch(rawLine); len(nl) >= 12 {
				chunkLines = append(chunkLines, nl)
			}
		}
		chunkTokens := significantTokens(normChunk)
		chunkHead, chunkTail := edgePhrases(normChunk)

		var matched []ChunkBBox
		if chunks[i].PageNumber != nil && *chunks[i].PageNumber > 0 {
			page := *chunks[i].PageNumber
			for _, ps := range byPage[page] {
				if matchSpan(normChunk, chunkLines, chunkTokens, chunkHead, chunkTail, ps) > 0 {
					matched = append(matched, ps.span.BBox)
				}
			}
			prevEndPage = page
		} else {
			pageScores := make(map[int]int)
			pageBoxes := make(map[int][]ChunkBBox)
			for _, ps := range allPrepped {
				if score := matchSpan(normChunk, chunkLines, chunkTokens, chunkHead, chunkTail, ps); score > 0 {
					p := ps.span.Page
					if p <= 0 {
						p = ps.span.BBox.Page
					}
					pageScores[p] += score
					pageBoxes[p] = append(pageBoxes[p], ps.span.BBox)
				}
			}
			bestPage := 0
			bestScore := 0
			for p, sc := range pageScores {
				better := sc > bestScore
				if !better && sc == bestScore && bestPage > 0 {
					if prevEndPage > 0 {
						distP := p - prevEndPage
						if distP < 0 {
							distP = -distP
						}
						distBest := bestPage - prevEndPage
						if distBest < 0 {
							distBest = -distBest
						}
						better = distP < distBest || (distP == distBest && p < bestPage)
					} else {
						better = p < bestPage
					}
				}
				if better || bestPage == 0 {
					bestScore = sc
					bestPage = p
				}
			}
			if bestPage > 0 {
				// Expand contiguously to neighboring pages that also belong to this chunk
				// so cross-page paragraphs highlight on EVERY page they span (while
				// ignoring spurious matches on distant pages).
				isStrongAdjacent := func(p int) bool {
					sc := pageScores[p]
					if sc <= 0 {
						return false
					}
					return sc >= 20 || sc*10 >= bestScore
				}
				startPage := bestPage
				for startPage > 1 && isStrongAdjacent(startPage-1) {
					startPage--
				}
				endPage := bestPage
				for isStrongAdjacent(endPage + 1) {
					endPage++
				}
				for p := startPage; p <= endPage; p++ {
					matched = append(matched, pageBoxes[p]...)
				}
				firstPage := startPage
				chunks[i].PageNumber = &firstPage
				prevEndPage = endPage
			}
		}

		if len(matched) > 0 {
			chunks[i].BBoxes = mergeChunkBBoxes(matched, maxBBoxesPerChunk)
		}
	}
}

func normalizeForBBoxMatch(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func significantTokens(norm string) map[string]struct{} {
	fields := strings.Fields(norm)
	out := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		if len(f) >= 3 {
			out[f] = struct{}{}
		}
	}
	return out
}

func mergeChunkBBoxes(boxes []ChunkBBox, maxBoxes int) []ChunkBBox {
	if len(boxes) == 0 {
		return nil
	}
	// Deduplicate and sort by page, then top, then left.
	out := make([]ChunkBBox, len(boxes))
	copy(out, boxes)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Page != out[j].Page {
			return out[i].Page < out[j].Page
		}
		if math.Abs(out[i].T-out[j].T) > 0.005 {
			return out[i].T < out[j].T
		}
		return out[i].L < out[j].L
	})

	// Iteratively merge overlapping or closely adjacent boxes on the same page.
	changed := true
	for changed {
		changed = false
		var next []ChunkBBox
		for _, b := range out {
			merged := false
			for j := range next {
				if next[j].Page != b.Page {
					continue
				}
				if boxesShouldMerge(next[j], b, 0.018, 0.05) {
					next[j] = unionBBox(next[j], b)
					merged = true
					changed = true
					break
				}
			}
			if !merged {
				next = append(next, b)
			}
		}
		out = next
	}

	// If still above maxBoxes, greedily merge the vertically closest pair on the same page.
	for len(out) > maxBoxes {
		bestI, bestJ := -1, -1
		bestDist := math.MaxFloat64
		for i := 0; i < len(out); i++ {
			for j := i + 1; j < len(out); j++ {
				if out[i].Page != out[j].Page {
					continue
				}
				dy := math.Max(0, math.Max(out[i].T-out[j].B, out[j].T-out[i].B))
				dx := math.Max(0, math.Max(out[i].L-out[j].R, out[j].L-out[i].R))
				d := dy + dx*0.5
				if d < bestDist {
					bestDist = d
					bestI, bestJ = i, j
				}
			}
		}
		if bestI < 0 {
			out = out[:maxBoxes]
			break
		}
		out[bestI] = unionBBox(out[bestI], out[bestJ])
		out = append(out[:bestJ], out[bestJ+1:]...)
	}

	// Apply slight visual padding clamped to [0..1] and round to 4 decimals for compact JSON.
	const pad = 0.004
	for i := range out {
		out[i].L = round4(clamp01(out[i].L - pad))
		out[i].T = round4(clamp01(out[i].T - pad))
		out[i].R = round4(clamp01(out[i].R + pad))
		out[i].B = round4(clamp01(out[i].B + pad))
	}
	return out
}

func boxesShouldMerge(a, b ChunkBBox, vTol, hTol float64) bool {
	// Overlapping or vertically adjacent with horizontal overlap/proximity.
	vClose := b.T <= a.B+vTol && a.T <= b.B+vTol
	hClose := b.L <= a.R+hTol && a.L <= b.R+hTol
	if vClose && hClose {
		return true
	}
	// Same visual line (horizontal neighbors).
	sameLine := math.Abs(a.T-b.T) <= 0.015 && math.Abs(a.B-b.B) <= 0.015
	if sameLine && b.L <= a.R+0.08 && a.L <= b.R+0.08 {
		return true
	}
	return false
}

func unionBBox(a, b ChunkBBox) ChunkBBox {
	return ChunkBBox{
		Page: a.Page,
		L:    math.Min(a.L, b.L),
		T:    math.Min(a.T, b.T),
		R:    math.Max(a.R, b.R),
		B:    math.Max(a.B, b.B),
	}
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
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
