package digest

import (
	"fmt"
	"strings"

	"golang.org/x/net/html"
)

var skippedTags = map[string]bool{
	"script":   true,
	"style":    true,
	"noscript": true,
	"svg":      true,
	"nav":      true,
	"footer":   true,
	"aside":    true,
	"iframe":   true,
	"template": true,
	"head":     true,
}

// HTMLToMarkdown converts raw HTML into clean, compact Markdown using golang.org/x/net/html.
// Boilerplate/non-content tags (script, style, noscript, svg, nav, footer, aside, iframe, template)
// are omitted, and excessive blank lines are collapsed.
func HTMLToMarkdown(rawHTML string) string {
	if strings.TrimSpace(rawHTML) == "" {
		return ""
	}
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return strings.TrimSpace(rawHTML)
	}

	var w mdWriter
	w.renderChildren(doc)
	return finalizeMarkdown(w.buf.String())
}

type listCtx struct {
	ordered bool
	index   int
}

type mdWriter struct {
	buf       strings.Builder
	listStack []listCtx
	inPre     bool
}

func (w *mdWriter) ensureBlankLine() {
	s := w.buf.String()
	if s == "" {
		return
	}
	if strings.HasSuffix(s, "\n\n") {
		return
	}
	if strings.HasSuffix(s, "\n") {
		w.buf.WriteByte('\n')
		return
	}
	w.buf.WriteString("\n\n")
}

func (w *mdWriter) ensureNewline() {
	s := w.buf.String()
	if s == "" || strings.HasSuffix(s, "\n") {
		return
	}
	w.buf.WriteByte('\n')
}

func (w *mdWriter) writeInlineSpace() {
	s := w.buf.String()
	if s == "" {
		return
	}
	last := s[len(s)-1]
	if last == ' ' || last == '\n' || last == '\t' || last == '(' || last == '[' {
		return
	}
	w.buf.WriteByte(' ')
}

func (w *mdWriter) renderChildren(n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.renderNode(c)
	}
}

func (w *mdWriter) renderNode(n *html.Node) {
	if n == nil {
		return
	}
	switch n.Type {
	case html.DocumentNode:
		w.renderChildren(n)
	case html.TextNode:
		w.renderText(n.Data)
	case html.ElementNode:
		tag := strings.ToLower(n.Data)
		if skippedTags[tag] {
			return
		}
		switch tag {
		case "h1", "h2", "h3", "h4", "h5", "h6":
			level := int(tag[1] - '0')
			text := strings.TrimSpace(renderInlineToString(n))
			if text == "" {
				return
			}
			w.ensureBlankLine()
			w.buf.WriteString(strings.Repeat("#", level))
			w.buf.WriteByte(' ')
			w.buf.WriteString(text)
			w.buf.WriteString("\n\n")

		case "p":
			text := strings.TrimSpace(renderInlineToString(n))
			if text == "" {
				return
			}
			w.ensureBlankLine()
			w.buf.WriteString(text)
			w.buf.WriteString("\n\n")

		case "br":
			w.buf.WriteByte('\n')

		case "hr":
			w.ensureBlankLine()
			w.buf.WriteString("---\n\n")

		case "pre":
			code, lang := extractPreCode(n)
			code = strings.Trim(code, "\r\n")
			if strings.TrimSpace(code) == "" {
				return
			}
			code = strings.ReplaceAll(code, "\r\n", "\n")
			fence := "```"
			for strings.Contains(code, fence) {
				fence += "`"
			}
			w.ensureBlankLine()
			w.buf.WriteString(fence)
			if lang != "" {
				w.buf.WriteString(lang)
			}
			w.buf.WriteByte('\n')
			w.buf.WriteString(code)
			w.buf.WriteByte('\n')
			w.buf.WriteString(fence)
			w.buf.WriteString("\n\n")

		case "code":
			if w.inPre {
				w.renderChildren(n)
				return
			}
			raw := extractRawText(n)
			raw = collapseInlineWhitespace(raw)
			raw = strings.TrimSpace(raw)
			if raw == "" {
				return
			}
			w.writeInlineCode(raw)

		case "strong", "b":
			w.renderEmphasis(n, "**")

		case "em", "i":
			w.renderEmphasis(n, "*")

		case "a":
			href := strings.TrimSpace(getAttr(n, "href"))
			text := strings.TrimSpace(renderInlineToString(n))
			if text == "" {
				return
			}
			if href == "" || strings.HasPrefix(strings.ToLower(href), "javascript:") {
				w.buf.WriteString(text)
				return
			}
			w.buf.WriteByte('[')
			w.buf.WriteString(text)
			w.buf.WriteString("](")
			w.buf.WriteString(href)
			w.buf.WriteByte(')')

		case "img":
			alt := strings.TrimSpace(getAttr(n, "alt"))
			src := strings.TrimSpace(getAttr(n, "src"))
			if alt == "" || src == "" || strings.HasPrefix(strings.ToLower(src), "data:") {
				return
			}
			w.buf.WriteString("![")
			w.buf.WriteString(alt)
			w.buf.WriteString("](")
			w.buf.WriteString(src)
			w.buf.WriteByte(')')

		case "ul", "ol":
			if len(w.listStack) == 0 {
				w.ensureBlankLine()
			} else {
				w.ensureNewline()
			}
			w.listStack = append(w.listStack, listCtx{ordered: tag == "ol", index: 0})
			w.renderChildren(n)
			w.listStack = w.listStack[:len(w.listStack)-1]
			if len(w.listStack) == 0 {
				w.ensureBlankLine()
			}

		case "li":
			w.renderListItem(n)

		case "blockquote":
			var sub mdWriter
			sub.renderChildren(n)
			inner := finalizeMarkdown(sub.buf.String())
			if inner == "" {
				return
			}
			w.ensureBlankLine()
			for _, line := range strings.Split(inner, "\n") {
				if strings.TrimSpace(line) == "" {
					w.buf.WriteString(">\n")
				} else {
					w.buf.WriteString("> ")
					w.buf.WriteString(line)
					w.buf.WriteByte('\n')
				}
			}
			w.buf.WriteByte('\n')

		case "table":
			w.renderTable(n)

		case "div", "section", "article", "main", "header", "figure", "figcaption", "dl", "dt", "dd":
			w.ensureNewline()
			w.renderChildren(n)
			w.ensureNewline()

		default:
			w.renderChildren(n)
		}
	}
}

func (w *mdWriter) renderText(data string) {
	if w.inPre {
		w.buf.WriteString(data)
		return
	}
	collapsed := collapseInlineWhitespace(data)
	if collapsed == "" {
		return
	}
	if collapsed == " " {
		w.writeInlineSpace()
		return
	}
	if strings.HasPrefix(collapsed, " ") {
		w.writeInlineSpace()
		collapsed = strings.TrimLeft(collapsed, " ")
	}
	if collapsed != "" {
		w.buf.WriteString(collapsed)
	}
}

func (w *mdWriter) writeInlineCode(code string) {
	if strings.ContainsRune(code, '`') {
		w.buf.WriteString("`` ")
		w.buf.WriteString(code)
		w.buf.WriteString(" ``")
		return
	}
	w.buf.WriteByte('`')
	w.buf.WriteString(code)
	w.buf.WriteByte('`')
}

func (w *mdWriter) renderEmphasis(n *html.Node, marker string) {
	inner := renderInlineToString(n)
	trimmed := strings.TrimSpace(inner)
	if trimmed == "" {
		return
	}
	if strings.HasPrefix(inner, " ") {
		w.writeInlineSpace()
	}
	w.buf.WriteString(marker)
	w.buf.WriteString(trimmed)
	w.buf.WriteString(marker)
	if strings.HasSuffix(inner, " ") {
		w.buf.WriteByte(' ')
	}
}

func (w *mdWriter) renderListItem(li *html.Node) {
	depth := len(w.listStack)
	if depth == 0 {
		w.listStack = append(w.listStack, listCtx{ordered: false, index: 0})
		defer func() { w.listStack = w.listStack[:len(w.listStack)-1] }()
		depth = 1
	}
	top := &w.listStack[depth-1]
	top.index++

	indent := strings.Repeat("  ", depth-1)
	bullet := "- "
	if top.ordered {
		bullet = fmt.Sprintf("%d. ", top.index)
	}

	// Render inline content first, then any nested ul/ol/pre/blockquote blocks cleanly.
	var inlineBuf mdWriter
	var nestedBlocks []*html.Node
	for c := li.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			ctag := strings.ToLower(c.Data)
			if skippedTags[ctag] {
				continue
			}
			if ctag == "ul" || ctag == "ol" {
				nestedBlocks = append(nestedBlocks, c)
				continue
			}
			if ctag == "p" {
				// Treat <p> inside <li> inline if simple, separated by space.
				pText := strings.TrimSpace(renderInlineToString(c))
				if pText != "" {
					if inlineBuf.buf.Len() > 0 {
						inlineBuf.buf.WriteByte(' ')
					}
					inlineBuf.buf.WriteString(pText)
				}
				continue
			}
		}
		inlineBuf.renderNode(c)
	}

	itemText := strings.TrimSpace(inlineBuf.buf.String())
	if itemText != "" || len(nestedBlocks) > 0 {
		w.ensureNewline()
		w.buf.WriteString(indent)
		w.buf.WriteString(bullet)
		if itemText != "" {
			// Indent multiline item continuations.
			lines := strings.Split(itemText, "\n")
			w.buf.WriteString(strings.TrimSpace(lines[0]))
			for _, extra := range lines[1:] {
				extra = strings.TrimSpace(extra)
				if extra != "" {
					w.buf.WriteByte('\n')
					w.buf.WriteString(indent)
					w.buf.WriteString("  ")
					w.buf.WriteString(extra)
				}
			}
		}
		w.buf.WriteByte('\n')
	}

	for _, nb := range nestedBlocks {
		w.renderNode(nb)
	}
}

func (w *mdWriter) renderTable(table *html.Node) {
	var rows [][]string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			tag := strings.ToLower(c.Data)
			if skippedTags[tag] {
				continue
			}
			switch tag {
			case "tr":
				var row []string
				for cell := c.FirstChild; cell != nil; cell = cell.NextSibling {
					if cell.Type == html.ElementNode {
						ct := strings.ToLower(cell.Data)
						if ct == "th" || ct == "td" {
							val := strings.TrimSpace(renderInlineToString(cell))
							val = strings.ReplaceAll(val, "\n", " ")
							val = collapseInlineWhitespace(val)
							val = strings.ReplaceAll(val, "|", `\|`)
							row = append(row, strings.TrimSpace(val))
						}
					}
				}
				if len(row) > 0 {
					rows = append(rows, row)
				}
			case "thead", "tbody", "tfoot":
				walk(c)
			}
		}
	}
	walk(table)
	if len(rows) == 0 {
		return
	}

	maxCols := 0
	for _, r := range rows {
		if len(r) > maxCols {
			maxCols = len(r)
		}
	}
	if maxCols == 0 {
		return
	}

	w.ensureBlankLine()
	writeRow := func(r []string) {
		w.buf.WriteString("|")
		for i := 0; i < maxCols; i++ {
			cell := ""
			if i < len(r) {
				cell = r[i]
			}
			w.buf.WriteByte(' ')
			w.buf.WriteString(cell)
			w.buf.WriteString(" |")
		}
		w.buf.WriteByte('\n')
	}

	writeRow(rows[0])
	w.buf.WriteString("|")
	for i := 0; i < maxCols; i++ {
		w.buf.WriteString(" --- |")
	}
	w.buf.WriteByte('\n')
	for _, r := range rows[1:] {
		writeRow(r)
	}
	w.buf.WriteByte('\n')
}

func renderInlineToString(n *html.Node) string {
	var sub mdWriter
	sub.renderChildren(n)
	return sub.buf.String()
}

func extractPreCode(pre *html.Node) (code string, lang string) {
	lang = detectCodeLang(getAttr(pre, "class"))
	var findCode func(*html.Node)
	findCode = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && strings.EqualFold(c.Data, "code") {
				if lang == "" {
					lang = detectCodeLang(getAttr(c, "class"))
				}
				return
			}
		}
	}
	findCode(pre)
	return extractRawText(pre), lang
}

func detectCodeLang(classAttr string) string {
	for _, cls := range strings.Fields(classAttr) {
		lower := strings.ToLower(cls)
		if strings.HasPrefix(lower, "language-") {
			return strings.TrimPrefix(lower, "language-")
		}
		if strings.HasPrefix(lower, "lang-") {
			return strings.TrimPrefix(lower, "lang-")
		}
	}
	return ""
}

func extractRawText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			return
		}
		if cur.Type == html.ElementNode {
			tag := strings.ToLower(cur.Data)
			if skippedTags[tag] {
				return
			}
			if tag == "br" {
				b.WriteByte('\n')
				return
			}
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func collapseInlineWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteByte(c)
	}
	return b.String()
}

func finalizeMarkdown(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")

	out := make([]string, 0, len(lines))
	inFence := false
	blankRun := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			blankRun = 0
			out = append(out, strings.TrimRight(line, " \t"))
			continue
		}
		if inFence {
			out = append(out, line)
			continue
		}
		cleaned := strings.TrimRight(line, " \t")
		if cleaned == "" {
			blankRun++
			if blankRun <= 1 {
				out = append(out, "")
			}
			continue
		}
		blankRun = 0
		out = append(out, cleaned)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
