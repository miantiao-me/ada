package ada

import (
	"bytes"
	"net/netip"
	"strings"
	"unicode/utf8"

	"codeberg.org/readeck/go-readability/v2"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/strikethrough"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const articleHTMLLimit = 1 << 20
const articleElementLimit = 10000

// An empty body tells the caller to render the original page. Bound the DOM
// separately from the larger response that the streaming renderer accepts.
func articleMarkdown(data []byte, pageURL string) (title, text string) {
	if len(data) > articleHTMLLimit || bytes.Count(data, []byte("<")) > 2*articleElementLimit || !utf8.Valid(data) {
		return "", ""
	}
	if _, ok := webURL(pageURL); !ok {
		return "", ""
	}
	doc, err := html.Parse(bytes.NewReader(data))
	if err != nil {
		return "", ""
	}
	var hidden []*html.Node
	for node := range doc.Descendants() {
		switch node.DataAtom {
		case atom.Title:
			if node.Parent.DataAtom == atom.Head {
				if title == "" && node.FirstChild != nil {
					title = collapseHTMLSpace(node.FirstChild.Data)
				}
				continue
			}
		case atom.Table, atom.Pre, atom.Dl:
			// Extraction can discard table cells, code or whole definitions.
			return "", ""
		}
		if skip, _ := skippedHTMLTag(node.DataAtom); skip {
			hidden = append(hidden, node)
		}
	}
	// Template and SVG text would otherwise affect both scoring and output.
	for _, node := range hidden {
		node.Parent.RemoveChild(node)
	}
	parser := readability.NewParser()
	parser.MaxElemsToParse = articleElementLimit
	parser.KeepClasses, parser.DisableJSONLD = true, true
	if !parser.CheckDocument(doc) {
		return "", ""
	}
	// A nil base keeps Readeck from expanding every srcset candidate,
	// including those it promotes from lazy image attributes.
	article, err := parser.ParseAndMutate(doc, nil)
	if err != nil || article.Node == nil {
		return "", ""
	}
	resolveArticleLinks(article.Node, pageURL)
	md := converter.NewConverter(converter.WithPlugins(
		base.NewBasePlugin(),
		commonmark.NewCommonmarkPlugin(
			commonmark.WithListEndComment(false),
			commonmark.WithLinkEmptyHrefBehavior(commonmark.LinkBehaviorSkip),
			commonmark.WithLinkEmptyContentBehavior(commonmark.LinkBehaviorSkip),
		),
		strikethrough.NewStrikethroughPlugin(strikethrough.WithDelimiter("~~")),
	))
	// Render the root once with URL handling inherited by the standard
	// link and image renderers, including links that contain images.
	md.Register.Renderer(func(ctx converter.Context, w converter.Writer, node *html.Node) converter.RenderStatus {
		if _, wrapped := ctx.(articleURLContext); wrapped {
			return converter.RenderTryNext
		}
		ctx.RenderNodes(articleURLContext{ctx}, w, node)
		return converter.RenderSuccess
	}, converter.PriorityEarly)
	out, err := md.ConvertNode(article.Node)
	if err != nil {
		return "", ""
	}
	return title, string(bytes.TrimSpace(out))
}

// CommonMark escapes brackets throughout each destination. IPv6 host
// brackets are URL delimiters and must remain literal in links and images.
type articleURLContext struct{ converter.Context }

func (c articleURLContext) WithValue(key, value any) converter.Context {
	return articleURLContext{c.Context.WithValue(key, value)}
}

func (c articleURLContext) AssembleAbsoluteURL(ctx converter.Context, tag, raw string) string {
	dst := c.Context.AssembleAbsoluteURL(ctx, tag, raw)
	scheme, rest, ok := strings.Cut(dst, "://%5B")
	if !ok || strings.ContainsAny(scheme, ":/?#") || !strings.Contains(raw, "://[") {
		return dst
	}
	literal, tail, ok := strings.Cut(rest, "%5D")
	if addr, err := netip.ParseAddr(literal); ok && err == nil && addr.Is6() {
		return scheme + "://[" + literal + "]" + tail
	}
	return dst
}

// Check destinations after extraction, since Readeck can promote lazy image
// attributes to src. As in full-page rendering, keep alt text for blocked URLs.
func resolveArticleLinks(root *html.Node, pageURL string) {
	budget := htmlURLBudget
	for node := range root.Descendants() {
		if node.DataAtom != atom.A && node.DataAtom != atom.Img {
			continue
		}
		var alt, src string
		for i, attr := range node.Attr {
			switch {
			case node.DataAtom == atom.A && attr.Key == "href":
				node.Attr[i].Val = resolveHTMLURL(pageURL, attr.Val, &budget)
			case node.DataAtom == atom.Img && attr.Key == "src":
				src = resolveHTMLURL(pageURL, attr.Val, &budget)
				node.Attr[i].Val = src
			case attr.Key == "alt":
				alt = collapseHTMLSpace(attr.Val)
			}
		}
		if node.DataAtom == atom.Img && (src == "" || alt == "") {
			node.Type, node.DataAtom, node.Data, node.Attr = html.TextNode, 0, alt, nil
		}
	}
}
