package ada

import (
	"bytes"
	stdhtml "html"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// The reference converter recognizes this set of named character references.
// Let the HTML parser decode their values after checking the original spelling.
var htmlReferenceNames = func() map[string]bool {
	names := strings.Fields(`
		quot QUOT amp AMP apos lt LT gt GT Tab NewLine excl num dollar percnt lpar rpar ast plus comma
		period sol colon semi equals quest commat lsqb lbrack bsol rsqb rbrack Hat lowbar grave lcub lbrace
		verbar vert rcub rbrace nbsp iexcl cent pound curren yen brvbar sect uml copy COPY ordf laquo not
		shy reg REG macr deg plusmn sup2 sup3 acute micro para middot cedil sup1 ordm raquo frac14 frac12
		half frac34 iquest Agrave Aacute Acirc Atilde Auml Aring AElig Ccedil Egrave Eacute Ecirc Euml
		Igrave Iacute Icirc Iuml ETH Ntilde Ograve Oacute Ocirc Otilde Ouml times Oslash Ugrave Uacute Ucirc
		Uuml Yacute THORN szlig agrave aacute acirc atilde auml aring aelig ccedil egrave eacute ecirc euml
		igrave iacute icirc iuml eth ntilde ograve oacute ocirc otilde ouml divide oslash ugrave uacute
		ucirc uuml yacute thorn yuml OElig oelig Scaron scaron Yuml fnof circ tilde Alpha Beta Gamma Delta
		Epsilon Zeta Eta Theta Iota Kappa Lambda Mu Nu Xi Omicron Pi Rho Sigma Tau Upsilon Phi Chi Psi Omega
		alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi rho sigmaf sigma
		tau upsilon phi chi psi omega ensp emsp thinsp zwnj zwj lrm rlm hyphen dash ndash mdash horbar lsquo
		rsquo sbquo ldquo rdquo bdquo dagger Dagger bull bullet hellip mldr permil prime Prime lsaquo rsaquo
		oline frasl euro trade TRADE image weierp real alefsym larr uarr rarr darr harr crarr lArr uArr rArr
		dArr hArr forall part exist empty nabla isin notin ni prod sum minus lowast radic prop infin ang and
		or cap cup int there4 sim cong asymp ne equiv le ge sub sup nsub sube supe oplus otimes perp sdot
		lceil rceil lfloor rfloor lang rang loz spades clubs hearts diams starf star check cross
	`)
	supported := make(map[string]bool, len(names))
	for _, name := range names {
		supported[name] = true
	}
	return supported
}()

const htmlSpace = " \t\r\n\f"
const htmlURLBudget = 1 << 20

func looksLikeHTML(data []byte) bool {
	data = bytes.TrimLeft(bytes.TrimPrefix(data, []byte("\uFEFF")), " \t\r\n")
	if len(data) == 0 || data[0] != '<' {
		return false
	}
	probe := bytes.ToLower(data[:min(len(data), 2048)])
	if bytes.HasPrefix(probe, []byte("<!doctype html")) {
		return true
	}
	xml := bytes.HasPrefix(data, []byte("<?xml"))
	for tag := range bytes.SplitSeq(probe[1:], []byte{'<'}) {
		end := bytes.IndexAny(tag, ">/ \t\r\n\v\f")
		if end < 0 {
			continue
		}
		switch string(tag[:end]) {
		case "html":
			return true
		case "head", "body", "title", "meta", "div", "p", "a", "span", "script", "link", "h1", "h2", "table", "ul":
			if !xml {
				return true
			}
		}
	}
	return false
}

// Emit markdown in source order so implied HTML5 end tags cannot move formatting
// across paragraphs, lists, or links.
func htmlToMarkdown(data []byte, pageURL string) (title, text string) {
	c := htmlMarkdown{pageURL: pageURL, urlBudget: htmlURLBudget}
	tokens := html.NewTokenizer(bytes.NewReader(data))
	offset := 0
	for {
		kind := tokens.Next()
		raw := tokens.Raw()
		start := offset
		offset += len(raw)
		switch kind {
		case html.TextToken:
			if c.skipped == atom.Script {
				// HTML5 script escaping can keep the first closing tag in a text token.
				if end := htmlScriptEnd(raw); end > 0 {
					c.endTag(atom.Script)
					offset = start + end
					tokens = html.NewTokenizer(bytes.NewReader(data[offset:]))
				}
			} else {
				c.text(raw)
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttrs := tokens.TagName()
			tag := atom.Lookup(name)
			if tag == atom.Plaintext {
				tokens.NextIsNotRawText()
			}
			c.startTag(tag, kind == html.SelfClosingTagToken, tokens, raw, hasAttrs)
		case html.EndTagToken:
			name, _ := tokens.TagName()
			c.endTag(atom.Lookup(name))
		case html.CommentToken:
			if bytes.HasPrefix(raw, []byte("</")) {
				c.text(raw)
			} else if end := htmlCommentEnd(data[start:]); end > 0 && end != len(raw) {
				offset = start + end
				tokens = html.NewTokenizer(bytes.NewReader(data[offset:]))
			}
		case html.ErrorToken:
			if c.preDepth != 0 {
				c.flushPre()
			}
			c.closeLink()
			c.endRow()
			return collapseHTMLSpace(c.title.String()), strings.Trim(string(c.out), " \t\r\n")
		}
	}
}

func htmlCommentEnd(data []byte) int {
	start, closer := 0, ""
	switch {
	case bytes.HasPrefix(data, []byte("<!-->")):
		return 5
	case bytes.HasPrefix(data, []byte("<!--->")):
		return 6
	case bytes.HasPrefix(data, []byte("<!--")):
		start, closer = 4, "-->"
	case bytes.HasPrefix(data, []byte("<![CDATA[")):
		start, closer = 9, "]]>"
	default:
		return 0
	}
	if end := bytes.Index(data[start:], []byte(closer)); end >= 0 {
		return start + end + len(closer)
	}
	return len(data)
}

func htmlScriptEnd(text []byte) int {
	const close = "</script"
	for offset := 0; offset < len(text); {
		at := bytes.Index(text[offset:], []byte("</"))
		if at < 0 {
			return 0
		}
		offset += at + 2
		start := offset - 2
		after := start + len(close)
		if after > len(text) || !bytes.EqualFold(text[start:after], []byte(close)) {
			continue
		}
		if after < len(text) {
			ch := text[after]
			if ch >= '0' && ch <= '9' || ch|32 >= 'a' && ch|32 <= 'z' || strings.ContainsRune("-:_.", rune(ch)) {
				continue
			}
			if end := bytes.IndexByte(text[after:], '>'); end >= 0 {
				return after + end + 1
			}
		}
		return len(text)
	}
	return 0
}

type htmlBreak uint8

const (
	htmlNoBreak htmlBreak = iota
	htmlLine
	htmlParagraph
)

type htmlList struct {
	ordered bool
	next    uint64
	indent  int
	itemCol int
}

type htmlMarkdown struct {
	pageURL   string
	urlBudget int
	out       []byte

	title        strings.Builder
	hasTitle     bool
	inHead       bool
	skipped      atom.Atom
	skippedDepth int

	pendingBreak htmlBreak
	breakQuote   int
	breakFromBR  bool
	pendingSpace bool
	quoteDepth   int

	lists      []htmlList
	item       string
	itemIndent int

	heading     string
	opens       []string
	inlineDepth [4]int
	link        string

	preDepth int
	pre      []byte
	preLang  string

	tableDepth int
	rowOpen    bool
	cells      int
	rows       int
	inCell     bool
}

// Both renderers omit these subtrees. Raw text elements consume their
// matching end tag even when their opening tag carries a trailing slash.
func skippedHTMLTag(tag atom.Atom) (skip, rawText bool) {
	switch tag {
	case atom.Title, atom.Script, atom.Style, atom.Textarea, atom.Iframe, atom.Noscript, atom.Xmp, atom.Noembed, atom.Noframes:
		return true, true
	case atom.Template, atom.Svg, atom.Math, atom.Button, atom.Select, atom.Datalist, atom.Canvas, atom.Audio, atom.Video, atom.Object:
		return true, false
	}
	return false, false
}

func (c *htmlMarkdown) startTag(tag atom.Atom, selfClosing bool, tokens *html.Tokenizer, raw []byte, hasAttrs bool) {
	if c.skipped != 0 {
		if tag == c.skipped && !selfClosing {
			c.skippedDepth++
		}
		return
	}
	if skip, rawText := skippedHTMLTag(tag); skip {
		if rawText || !selfClosing {
			c.skipped, c.skippedDepth = tag, 1
		}
		return
	}
	switch tag {
	case atom.Head:
		c.inHead = true
	case atom.Html, atom.Meta, atom.Link, atom.Base:
	default:
		c.inHead = false
	}

	if c.preDepth != 0 {
		switch tag {
		case atom.Pre:
			c.preDepth++
		case atom.Br:
			c.pre = append(c.pre, '\n')
		case atom.Code:
			if c.preLang == "" {
				c.preLang = htmlCodeLanguage(readHTMLAttrs(tokens, raw, hasAttrs)["class"])
			}
		}
		return
	}
	if kind := htmlBlockKind(tag); kind != htmlNoBreak {
		c.requestBreak(kind)
		return
	}
	if fence, index := htmlInlineFence(tag); fence != "" {
		c.inlineDepth[index]++
		c.opens = append(c.opens, fence)
		return
	}
	switch tag {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6,
		atom.Ul, atom.Ol, atom.Menu, atom.Li, atom.Table, atom.Pre, atom.Blockquote, atom.Hr:
		c.endHeading()
	}

	switch tag {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		c.requestBreak(htmlParagraph)
		c.heading = strings.Repeat("#", int(tag.String()[1]-'0')) + " "
		c.opens = append(c.opens, c.heading)
	case atom.Blockquote:
		c.requestBreak(htmlParagraph)
		c.quoteDepth++
	case atom.Br:
		c.lineBreak()
	case atom.Hr:
		c.requestBreak(htmlParagraph)
		c.beginContent()
		c.out = append(c.out, "---"...)
		c.requestBreak(htmlParagraph)
	case atom.Ul, atom.Ol, atom.Menu:
		c.listBreak()
		start := htmlListStart(readHTMLAttrs(tokens, raw, hasAttrs)["start"])
		c.lists = append(c.lists, htmlList{ordered: tag == atom.Ol, next: start, indent: c.indent(), itemCol: -1})
	case atom.Li:
		c.startItem()
	case atom.Pre:
		c.requestBreak(htmlParagraph)
		c.preDepth = 1
		c.pre = c.pre[:0]
		c.preLang = htmlCodeLanguage(readHTMLAttrs(tokens, raw, hasAttrs)["class"])
	case atom.A:
		c.closeLink()
		c.link = resolveHTMLURL(c.pageURL, readHTMLAttrs(tokens, raw, hasAttrs)["href"], &c.urlBudget)
		if c.link != "" {
			c.opens = append(c.opens, "[")
		}
	case atom.Img:
		c.image(readHTMLAttrs(tokens, raw, hasAttrs))
	case atom.Table:
		c.tableDepth++
		if c.tableDepth == 1 {
			c.requestBreak(htmlParagraph)
			c.rowOpen, c.rows, c.cells = false, 0, 0
		} else {
			c.pendingSpace = true
		}
	case atom.Tr:
		if c.tableDepth == 1 {
			c.endRow()
			c.requestBreak(htmlLine)
			c.rowOpen, c.cells = true, 0
		} else {
			c.pendingSpace = true
		}
	case atom.Td, atom.Th:
		if c.tableDepth == 1 {
			c.endCell()
			if !c.rowOpen {
				c.requestBreak(htmlLine)
				c.rowOpen, c.cells = true, 0
			}
			if c.cells == 0 {
				c.beginContent()
				c.out = append(c.out, '|')
			}
			c.cells++
			c.inCell = true
		}
		c.pendingSpace = true
	}
}

func (c *htmlMarkdown) endTag(tag atom.Atom) {
	if c.skipped != 0 {
		if tag == c.skipped {
			c.skippedDepth--
			if c.skippedDepth == 0 {
				if tag == atom.Title {
					c.hasTitle = true
				}
				c.skipped = 0
			}
		}
		return
	}
	if tag == atom.Head {
		c.inHead = false
	}
	if c.preDepth != 0 {
		if tag == atom.Pre {
			c.preDepth--
			if c.preDepth == 0 {
				c.flushPre()
			}
		}
		return
	}
	if kind := htmlBlockKind(tag); kind != htmlNoBreak {
		c.requestBreak(kind)
		return
	}
	if fence, index := htmlInlineFence(tag); fence != "" {
		if c.inlineDepth[index] > 0 {
			c.inlineDepth[index]--
			if !c.dropOpen(fence) && len(c.out) > 0 {
				c.out = append(c.out, fence...)
			}
		}
		return
	}
	switch tag {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		c.endHeading()
	case atom.Blockquote:
		if c.quoteDepth > 0 {
			c.requestBreak(htmlParagraph)
			c.quoteDepth--
		}
	case atom.Ul, atom.Ol, atom.Menu:
		if len(c.lists) > 0 {
			c.lists = c.lists[:len(c.lists)-1]
			c.item = ""
			c.listBreak()
		}
	case atom.Li:
		c.requestBreak(htmlLine)
		c.item = ""
		if list := c.currentList(); list != nil {
			list.itemCol = -1
		}
	case atom.A:
		c.closeLink()
	case atom.Td, atom.Th:
		if c.tableDepth == 1 {
			c.endCell()
		}
	case atom.Tr:
		if c.tableDepth == 1 {
			c.endRow()
		}
	case atom.Table:
		if c.tableDepth > 0 {
			if c.tableDepth == 1 {
				c.endRow()
				c.requestBreak(htmlParagraph)
			}
			c.tableDepth--
		}
	}
}

func readHTMLAttrs(tokens *html.Tokenizer, raw []byte, hasAttrs bool) map[string]string {
	if !hasAttrs {
		return nil
	}
	if bytes.IndexByte(raw, '&') >= 0 {
		// Decode the same character references in attributes and text.
		var normalized bytes.Buffer
		writeHTMLReferences(&normalized, raw)
		tokens = html.NewTokenizer(&normalized)
		tokens.Next()
		_, hasAttrs = tokens.TagName()
	}
	attrs := make(map[string]string)
	for hasAttrs {
		key, val, more := tokens.TagAttr()
		switch string(key) {
		case "href", "src", "data-src", "alt", "class", "start":
			if _, ok := attrs[string(key)]; !ok {
				attrs[string(key)] = string(val)
			}
		}
		hasAttrs = more
	}
	return attrs
}

func htmlBlockKind(tag atom.Atom) htmlBreak {
	switch tag {
	case atom.P, atom.Section, atom.Article, atom.Header, atom.Footer, atom.Main, atom.Nav, atom.Aside, atom.Figure,
		atom.Address, atom.Details, atom.Fieldset, atom.Center, atom.Hgroup, atom.Form, atom.Caption:
		return htmlParagraph
	case atom.Div, atom.Figcaption, atom.Summary, atom.Dl, atom.Dt, atom.Dd, atom.Legend:
		return htmlLine
	default:
		return htmlNoBreak
	}
}

func htmlInlineFence(tag atom.Atom) (string, int) {
	switch tag {
	case atom.B, atom.Strong:
		return "**", 0
	case atom.I, atom.Em:
		return "_", 1
	case atom.Code, atom.Kbd, atom.Samp, atom.Tt:
		return "`", 2
	case atom.S, atom.Del, atom.Strike:
		return "~~", 3
	default:
		return "", 0
	}
}

func (c *htmlMarkdown) text(raw []byte) {
	if c.skipped != 0 && (c.skipped != atom.Title || c.hasTitle) {
		return
	}
	text := decodeHTMLReferences(raw)
	if c.skipped == atom.Title {
		c.title.WriteString(text)
		return
	}
	if c.preDepth != 0 {
		c.pre = append(c.pre, text...)
		return
	}
	if c.inHead {
		if strings.Trim(text, htmlSpace+"\u00a0") == "" {
			return
		}
		c.inHead = false
	}
	for len(text) != 0 {
		if n := htmlWhitespaceLen(text); n != 0 {
			c.pendingSpace = true
			text = text[n:]
			continue
		}
		end := 1
		for end < len(text) && htmlWhitespaceLen(text[end:]) == 0 {
			end++
		}
		word := text[:end]
		c.beginContent()
		if c.inCell {
			word = strings.ReplaceAll(word, "|", "\\|")
		}
		c.out = append(c.out, word...)
		text = text[end:]
	}
}

func htmlWhitespaceLen(text string) int {
	switch text[0] {
	case ' ', '\t', '\n', '\r', '\f':
		return 1
	case 0xc2:
		if strings.HasPrefix(text, "\u00a0") {
			return 2
		}
	}
	return 0
}

func (c *htmlMarkdown) image(attrs map[string]string) {
	alt := collapseHTMLSpace(attrs["alt"])
	if alt == "" {
		return
	}
	src, ok := attrs["src"]
	if !ok {
		src = attrs["data-src"]
	}
	c.beginContent()
	src = resolveHTMLURL(c.pageURL, src, &c.urlBudget)
	if src == "" {
		c.out = append(c.out, alt...)
		return
	}
	c.out = append(c.out, "!["...)
	c.out = append(c.out, alt...)
	c.out = append(c.out, "]("...)
	c.out = append(c.out, src...)
	c.out = append(c.out, ')')
}

func (c *htmlMarkdown) currentList() *htmlList {
	if len(c.lists) == 0 {
		return nil
	}
	return &c.lists[len(c.lists)-1]
}

func htmlListStart(start string) uint64 {
	start = strings.Trim(start, " ")
	value := start
	negative := strings.HasPrefix(start, "-")
	if negative || strings.HasPrefix(start, "+") {
		value = start[1:]
	}
	if strings.HasPrefix(value, "_") || strings.HasSuffix(value, "_") {
		return 1
	}
	n, err := strconv.ParseUint(strings.ReplaceAll(value, "_", ""), 10, 64)
	if err != nil || negative && n != 0 {
		return 1
	}
	return n
}

func (c *htmlMarkdown) listBreak() {
	if len(c.lists) == 0 {
		c.requestBreak(htmlParagraph)
	} else {
		c.requestBreak(htmlLine)
	}
}

func (c *htmlMarkdown) indent() int {
	if list := c.currentList(); list != nil {
		if list.itemCol >= 0 {
			return list.itemCol
		}
		return list.indent
	}
	return 0
}

func (c *htmlMarkdown) startItem() {
	c.requestBreak(htmlLine)
	c.item, c.itemIndent = "- ", c.indent()
	if list := c.currentList(); list != nil {
		c.itemIndent = list.indent
		if list.ordered {
			c.item = strconv.FormatUint(list.next, 10) + ". "
			list.next++
		}
		list.itemCol = list.indent + len(c.item)
	}
}

func (c *htmlMarkdown) lineBreak() {
	if c.inCell || c.heading != "" {
		c.pendingSpace = true
		return
	}
	if c.pendingBreak == htmlLine && c.breakFromBR {
		c.pendingBreak = htmlParagraph
	} else if c.pendingBreak == htmlNoBreak && !c.atLineStart() {
		c.pendingBreak = htmlLine
	}
	c.breakFromBR = true
}

func (c *htmlMarkdown) requestBreak(kind htmlBreak) {
	if c.inCell || c.heading != "" {
		c.pendingSpace = true
		return
	}
	list := c.currentList()
	if kind == htmlParagraph && (c.item != "" || list != nil && list.itemCol >= 0) {
		kind = htmlLine
	}
	if c.pendingBreak == htmlNoBreak {
		c.breakQuote = c.quoteDepth
	} else {
		c.breakQuote = min(c.breakQuote, c.quoteDepth)
	}
	c.pendingBreak = max(c.pendingBreak, kind)
	c.breakFromBR = false
}

func (c *htmlMarkdown) atLineStart() bool {
	return len(c.out) == 0 || c.out[len(c.out)-1] == '\n'
}

func (c *htmlMarkdown) beginContent() {
	if c.pendingBreak != htmlNoBreak {
		c.flushBreak()
	}
	if c.atLineStart() {
		c.linePrefix()
	} else if c.pendingSpace {
		c.out = append(c.out, ' ')
	}
	c.pendingSpace = false
	c.breakFromBR = false
	for _, prefix := range c.opens {
		c.out = append(c.out, prefix...)
	}
	c.opens = c.opens[:0]
}

func (c *htmlMarkdown) linePrefix() {
	for range c.quoteDepth {
		c.out = append(c.out, "> "...)
	}
	indent := c.indent()
	if c.item != "" {
		indent = c.itemIndent
	}
	for range indent {
		c.out = append(c.out, ' ')
	}
	c.out = append(c.out, c.item...)
	c.item = ""
}

func (c *htmlMarkdown) flushBreak() {
	kind := c.pendingBreak
	c.pendingBreak = htmlNoBreak
	c.out = bytes.TrimRight(c.out, " \t")
	if len(c.out) == 0 {
		return
	}
	if !c.atLineStart() {
		c.out = append(c.out, '\n')
	}
	if kind != htmlParagraph || len(c.out) >= 2 && c.out[len(c.out)-2] == '\n' {
		return
	}
	for i := range min(c.breakQuote, c.quoteDepth) {
		if i != 0 {
			c.out = append(c.out, ' ')
		}
		c.out = append(c.out, '>')
	}
	c.out = append(c.out, '\n')
}

func (c *htmlMarkdown) dropOpen(marker string) bool {
	for i := len(c.opens) - 1; i >= 0; i-- {
		if c.opens[i] == marker {
			c.opens = c.opens[:i]
			return true
		}
	}
	return false
}

func (c *htmlMarkdown) endHeading() {
	if c.heading != "" {
		c.dropOpen(c.heading)
		c.heading = ""
		c.requestBreak(htmlParagraph)
	}
}

func (c *htmlMarkdown) closeLink() {
	if c.link != "" {
		if !c.dropOpen("[") {
			c.out = append(c.out, "]("...)
			c.out = append(c.out, c.link...)
			c.out = append(c.out, ')')
		}
		c.link = ""
	}
}

func (c *htmlMarkdown) endCell() {
	if c.inCell {
		c.closeLink()
		c.inCell = false
		c.pendingSpace = false
		c.out = append(c.out, " |"...)
	}
}

func (c *htmlMarkdown) endRow() {
	c.endCell()
	if !c.rowOpen {
		return
	}
	c.rowOpen = false
	if c.cells == 0 {
		return
	}
	c.rows++
	if c.rows == 1 {
		c.requestBreak(htmlLine)
		c.beginContent()
		c.out = append(c.out, '|')
		for range c.cells {
			c.out = append(c.out, " --- |"...)
		}
	}
}

func (c *htmlMarkdown) flushPre() {
	body := bytes.TrimRight(c.pre, "\r\n")
	if bytes.HasPrefix(body, []byte("\r\n")) {
		body = body[2:]
	} else if bytes.HasPrefix(body, []byte("\n")) {
		body = body[1:]
	}
	if len(bytes.Trim(body, htmlSpace+"\u00a0")) == 0 {
		return
	}
	fence := "```"
	for len(fence) < 32 && bytes.Contains(body, []byte(fence)) {
		fence += "`"
	}
	c.pendingSpace = false
	c.requestBreak(htmlParagraph)
	c.beginContent()
	c.out = append(c.out, fence...)
	c.out = append(c.out, c.preLang...)
	c.out = append(c.out, '\n')
	for line := range bytes.SplitSeq(body, []byte{'\n'}) {
		c.linePrefix()
		c.out = append(c.out, line...)
		c.out = append(c.out, '\n')
	}
	c.linePrefix()
	c.out = append(c.out, fence...)
	c.requestBreak(htmlParagraph)
}

func decodeHTMLReferences(source []byte) string {
	if bytes.IndexByte(source, '&') < 0 {
		return string(source)
	}
	var normalized bytes.Buffer
	writeHTMLReferences(&normalized, source)
	return stdhtml.UnescapeString(normalized.String())
}

func writeHTMLReferences(out *bytes.Buffer, source []byte) {
	for {
		amp := bytes.IndexByte(source, '&')
		if amp < 0 {
			out.Write(source)
			return
		}
		out.Write(source[:amp])
		source = source[amp:]
		if len(source) < 2 {
			out.WriteByte('&')
			return
		}
		if source[1] == '#' {
			n := writeHTMLNumericReference(out, source)
			source = source[n:]
			continue
		}
		end := 1
		for end < len(source) && end <= 32 {
			c := source[end]
			if !(c >= '0' && c <= '9' || c|32 >= 'a' && c|32 <= 'z') {
				break
			}
			end++
		}
		name := string(source[1:end])
		if name == "" {
			out.WriteByte('&')
			source = source[1:]
			continue
		}
		hasSemicolon := end < len(source) && source[end] == ';'
		query := end < len(source) && source[end] == '='
		legacy := false
		switch name {
		case "amp", "lt", "gt", "quot", "nbsp", "copy", "reg":
			legacy = true
		}
		if hasSemicolon && htmlReferenceNames[name] || !query && legacy {
			out.Write(source[:end])
			out.WriteByte(';')
			if hasSemicolon {
				end++
			}
			source = source[end:]
		} else {
			out.WriteString("&amp;")
			source = source[1:]
		}
	}
}

func writeHTMLNumericReference(out *bytes.Buffer, source []byte) int {
	start, radix := 2, 10
	if len(source) > start && source[start]|32 == 'x' {
		start++
		radix = 16
	}
	end := start
	for end < len(source) {
		c := source[end]
		if !(c >= '0' && c <= '9' || radix == 16 && c|32 >= 'a' && c|32 <= 'f') {
			break
		}
		end++
	}
	if end == start {
		out.WriteString("&amp;")
		return 1
	}
	n, _ := strconv.ParseUint(string(source[start:end]), radix, 32)
	if end < len(source) && source[end] == ';' {
		end++
	}
	// Ada treats undefined Windows-1252 bytes as replacement characters.
	switch {
	case n > 0x10ffff, n == 0x81, n == 0x8d, n == 0x8f, n == 0x90, n == 0x9d:
		n = 0xfffd
	}
	out.WriteString("&#")
	out.WriteString(strconv.FormatUint(n, 10))
	out.WriteByte(';')
	return end
}

func collapseHTMLSpace(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return r == '\u00a0' || strings.ContainsRune(htmlSpace, r)
	}), " ")
}

// The resolved destination is for display. Keep the spelling of its Unicode,
// spaces, and existing percent escapes while resolving relative paths.
func resolveHTMLURL(base, ref string, budget *int) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || ref == "#" || strings.ContainsAny(ref, "\t\r\n\x00") {
		return ""
	}
	if scheme, _, ok := strings.Cut(ref, ":"); ok && !strings.ContainsAny(scheme, "/?#") {
		switch ASCIILower(scheme) {
		case "http", "https", "mailto", "tel", "ftp":
			return ref
		}
		return ""
	}
	if base == "" {
		return ref
	}
	// Charge both inputs before scanning or copying the base. Even a short
	// result can require walking a long path or query on every reference.
	cost := len(base) + len(ref)
	if cost > *budget {
		return ""
	}
	*budget -= cost
	scheme, authority, ok := strings.Cut(base, "://")
	if !ok {
		return ref
	}
	pathStart := strings.IndexAny(authority, "/?#")
	if pathStart < 0 {
		pathStart = len(authority)
	}
	origin := scheme + "://" + authority[:pathStart]
	baseTail, _, _ := strings.Cut(authority[pathStart:], "#")
	basePath, _, _ := strings.Cut(baseTail, "?")
	switch {
	case strings.HasPrefix(ref, "//"):
		return scheme + ":" + ref
	case strings.HasPrefix(ref, "#"):
		return origin + baseTail + ref
	case strings.HasPrefix(ref, "?"):
		if basePath == "" {
			basePath = "/"
		}
		return origin + basePath + ref
	}
	pathEnd := strings.IndexAny(ref, "?#")
	if pathEnd < 0 {
		pathEnd = len(ref)
	}
	path := ref[:pathEnd]
	if !strings.HasPrefix(path, "/") {
		dir := basePath[:strings.LastIndexByte(basePath, '/')+1]
		if dir == "" {
			dir = "/"
		}
		path = dir + path
	}
	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	clean := segments[:0]
	for i, segment := range segments {
		switch segment {
		case "..":
			if len(clean) > 0 {
				clean = clean[:len(clean)-1]
			}
			fallthrough
		case ".":
			if i == len(segments)-1 {
				clean = append(clean, "")
			}
		default:
			clean = append(clean, segment)
		}
	}
	return origin + "/" + strings.Join(clean, "/") + ref[pathEnd:]
}

func htmlCodeLanguage(class string) string {
	for _, token := range strings.FieldsFunc(class, func(ch rune) bool {
		return strings.ContainsRune(" \t\r\n", ch)
	}) {
		for _, prefix := range []string{"language-", "lang-"} {
			if lang, ok := strings.CutPrefix(token, prefix); ok && lang != "" {
				return lang
			}
		}
	}
	return ""
}
