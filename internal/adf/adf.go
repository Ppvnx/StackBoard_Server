// Package adf is lib/markdown.ts's parser and its Atlassian Document Format emitter: the deliberately
// tiny Markdown subset the IRE summary and the agents write (`#`/`##` headings, blank-line paragraphs,
// `- ` bullets, inline `[text](url)` links, fenced code and GFM pipe tables). Anything outside the
// subset is plain text. One parser, so what the page previews and what Jira receives cannot drift.
package adf

import (
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Inline is one text/link run.
type Inline struct {
	Text string
	Href string // "" = plain text
}

// Block is one parsed block. Kind is heading | paragraph | bullets | code | table.
type Block struct {
	Kind   string
	Level  int        // heading
	Inline []Inline   // heading, paragraph
	Items  [][]Inline // bullets
	Lang   string     // code ("" = none)
	Code   string     // code
	Header [][]Inline // table
	Rows   [][][]Inline
}

// Node is one ADF node, as Jira's REST API takes it.
type Node = map[string]any

// Doc is an ADF document.
type Doc struct {
	Type    string `json:"type"`
	Version int    `json:"version"`
	Content []Node `json:"content"`
}

// jsS is JavaScript's \s (RE2's \s is ASCII only): "- \u3000x" is a bullet "x" in TS.
const jsS = `[\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`

var (
	linkRe    = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	fenceRe   = regexp.MustCompile("^```(.*)$")
	headingRe = regexp.MustCompile(`^(#{1,2})` + jsS + `+(.*)$`)
	bulletRe  = regexp.MustCompile(`^[-*]` + jsS + `+(.*)$`)
	tableSep  = regexp.MustCompile(`^\|?(?:` + jsS + `|[:|-])+\|?$`)
	rowEnd    = regexp.MustCompile(`\|` + jsS + `*$`)
)

func trim(s string) string { return strings.TrimFunc(s, api.JSSpace) }

// ParseInline splits a line into text/link runs; never empty.
func ParseInline(text string) []Inline {
	var nodes []Inline
	last := 0
	for _, m := range linkRe.FindAllStringSubmatchIndex(text, -1) {
		if m[0] > last {
			nodes = append(nodes, Inline{Text: text[last:m[0]]})
		}
		nodes = append(nodes, Inline{Text: text[m[2]:m[3]], Href: text[m[4]:m[5]]})
		last = m[1]
	}
	if last < len(text) {
		nodes = append(nodes, Inline{Text: text[last:]})
	}
	if len(nodes) == 0 {
		return []Inline{{Text: text}}
	}
	return nodes
}

// ParseBlocks is parseBlocks.
func ParseBlocks(md string) []Block {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var blocks []Block
	var para, bullets, tableLines, codeLines []string
	inCode, codeLang := false, ""
	flushPara := func() {
		if len(para) > 0 {
			blocks = append(blocks, Block{Kind: "paragraph", Inline: ParseInline(strings.Join(para, " "))})
			para = nil
		}
	}
	flushBullets := func() {
		if len(bullets) > 0 {
			items := make([][]Inline, len(bullets))
			for i, b := range bullets {
				items[i] = ParseInline(b)
			}
			blocks = append(blocks, Block{Kind: "bullets", Items: items})
			bullets = nil
		}
	}
	splitRow := func(line string) [][]Inline {
		line = rowEnd.ReplaceAllString(strings.TrimPrefix(line, "|"), "")
		var cells [][]Inline
		for _, c := range strings.Split(line, "|") {
			cells = append(cells, ParseInline(trim(c)))
		}
		return cells
	}
	flushTable := func() {
		if len(tableLines) == 0 {
			return
		}
		if len(tableLines) >= 2 && tableSep.MatchString(tableLines[1]) {
			b := Block{Kind: "table", Header: splitRow(tableLines[0])}
			for _, l := range tableLines[2:] {
				b.Rows = append(b.Rows, splitRow(l))
			}
			blocks = append(blocks, b)
		} else {
			para = append(para, tableLines...)
			flushPara()
		}
		tableLines = nil
	}
	flushCode := func() {
		if inCode {
			blocks = append(blocks, Block{Kind: "code", Lang: codeLang, Code: strings.Join(codeLines, "\n")})
			inCode, codeLang, codeLines = false, "", nil
		}
	}
	for _, raw := range lines {
		line := trim(raw)
		if m := fenceRe.FindStringSubmatch(line); m != nil {
			if inCode {
				flushCode()
			} else {
				flushPara()
				flushBullets()
				inCode, codeLang, codeLines = true, trim(m[1]), []string{}
			}
			continue
		}
		if inCode {
			codeLines = append(codeLines, raw)
			continue
		}
		if strings.HasPrefix(line, "|") {
			flushPara()
			flushBullets()
			tableLines = append(tableLines, line)
			continue
		}
		flushTable()
		if m := headingRe.FindStringSubmatch(line); m != nil {
			flushPara()
			flushBullets()
			blocks = append(blocks, Block{Kind: "heading", Level: len(m[1]), Inline: ParseInline(m[2])})
		} else if m := bulletRe.FindStringSubmatch(line); m != nil {
			flushPara()
			bullets = append(bullets, m[1])
		} else if line == "" {
			flushPara()
			flushBullets()
		} else {
			flushBullets()
			para = append(para, line)
		}
	}
	flushTable()
	flushPara()
	flushBullets()
	flushCode() // an unterminated fence still closes
	return blocks
}

// inline is inlineToAdf: empty runs dropped (ADF rejects empty text nodes), never [].
func inline(nodes []Inline) []Node {
	var out []Node
	for _, n := range nodes {
		switch {
		case n.Text == "":
		case n.Href != "":
			out = append(out, Node{"type": "text", "text": n.Text,
				"marks": []Node{{"type": "link", "attrs": Node{"href": n.Href}}}})
		default:
			out = append(out, Node{"type": "text", "text": n.Text})
		}
	}
	if len(out) == 0 {
		return []Node{{"type": "text", "text": " "}}
	}
	return out
}

func cell(typ string, c []Inline) Node {
	return Node{"type": typ, "content": []Node{{"type": "paragraph", "content": inline(c)}}}
}

// FromMarkdown is markdownToAdf: the Markdown as an ADF doc, headings, bullets, code, tables and
// clickable links kept.
func FromMarkdown(md string) Doc {
	content := []Node{}
	for _, b := range ParseBlocks(md) {
		switch b.Kind {
		case "heading":
			content = append(content, Node{"type": "heading", "attrs": Node{"level": b.Level}, "content": inline(b.Inline)})
		case "bullets":
			items := make([]Node, len(b.Items))
			for i, it := range b.Items {
				items[i] = Node{"type": "listItem", "content": []Node{{"type": "paragraph", "content": inline(it)}}}
			}
			content = append(content, Node{"type": "bulletList", "content": items})
		case "code":
			attrs := Node{}
			if b.Lang != "" {
				attrs["language"] = b.Lang
			}
			code := b.Code
			if code == "" { // codeBlock text nodes reject empty strings too
				code = " "
			}
			content = append(content, Node{"type": "codeBlock", "attrs": attrs, "content": []Node{{"type": "text", "text": code}}})
		case "table":
			header := make([]Node, len(b.Header))
			for i, c := range b.Header {
				header[i] = cell("tableHeader", c)
			}
			rows := []Node{{"type": "tableRow", "content": header}}
			for _, r := range b.Rows {
				cells := make([]Node, len(r))
				for i, c := range r {
					cells[i] = cell("tableCell", c)
				}
				rows = append(rows, Node{"type": "tableRow", "content": cells})
			}
			content = append(content, Node{"type": "table", "content": rows})
		default:
			content = append(content, Node{"type": "paragraph", "content": inline(b.Inline)})
		}
	}
	return Doc{Type: "doc", Version: 1, Content: content}
}

// Paragraph is one ADF paragraph holding plain text.
func Paragraph(text string) Node {
	return Node{"type": "paragraph", "content": []Node{{"type": "text", "text": text}}}
}

// Link is a clickable ADF text node.
func Link(href string) Node {
	return Node{"type": "text", "text": href, "marks": []Node{{"type": "link", "attrs": Node{"href": href}}}}
}

// DescriptionText is lib/jira.ts extractAdfText: an issue description flattened to text, a newline
// after each paragraph and heading.
func DescriptionText(node any) string {
	switch n := node.(type) {
	case string:
		return n
	case map[string]any:
		if t, ok := n["text"].(string); ok && n["type"] == "text" {
			return t
		}
		kids, ok := n["content"].([]any)
		if !ok {
			return ""
		}
		var b strings.Builder
		for _, k := range kids {
			b.WriteString(DescriptionText(k))
		}
		if n["type"] == "paragraph" || n["type"] == "heading" {
			b.WriteString("\n")
		}
		return b.String()
	}
	return ""
}

// CommentText is lib/jira.ts adfToText: a comment body flattened to text, a newline after every
// paragraph, heading, list item, blockquote and code block. Lossy (marks and links dropped).
func CommentText(node any) string {
	n, ok := node.(map[string]any)
	if !ok {
		return ""
	}
	if n["type"] == "text" {
		t, _ := n["text"].(string)
		return t
	}
	var b strings.Builder
	kids, _ := n["content"].([]any)
	for _, k := range kids {
		b.WriteString(CommentText(k))
	}
	switch n["type"] {
	case "paragraph", "heading", "listItem", "blockquote", "codeBlock":
		b.WriteString("\n")
	}
	return b.String()
}
