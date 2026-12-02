// Package markdown is lib/markdown.ts's one live export, markdownToAdf: the deliberately tiny Markdown
// subset (`#`/`##` headings, paragraphs, `- ` bullets, inline `[text](url)` links, fenced code, GFM
// pipe tables) as an Atlassian Document Format doc for Jira comments and updates. Anything outside
// the subset is plain text. markdownToHtml / mrkdwnToHtml have no callers and are not ported.
package markdown

import (
	"regexp"
	"strings"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Inline is one text/link run.
type Inline struct{ Text, Href string }

// Block is one parsed block; Kind is heading | paragraph | bullets | code | table.
type Block struct {
	Kind   string
	Level  int
	Inline []Inline
	Items  [][]Inline
	Lang   string
	Code   string
	Header [][]Inline
	Rows   [][][]Inline
}

// jsS is JavaScript's \s (RE2's \s is ASCII only).
const jsS = `[\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`

var (
	linkRE    = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	sepRE     = regexp.MustCompile(`^\|?(?:` + jsS + `|[:|-])+\|?$`)
	fenceRE   = regexp.MustCompile(`^` + "```" + `(.*)$`)
	headingRE = regexp.MustCompile(`^(#{1,2})` + jsS + `+(.*)$`)
	bulletRE  = regexp.MustCompile(`^[-*]` + jsS + `+(.*)$`)
	trailRE   = regexp.MustCompile(`\|` + jsS + `*$`)
)

// ParseInline splits a line into text/link runs; never empty.
func ParseInline(text string) []Inline {
	var out []Inline
	last := 0
	for _, m := range linkRE.FindAllStringSubmatchIndex(text, -1) {
		if m[0] > last {
			out = append(out, Inline{Text: text[last:m[0]]})
		}
		out = append(out, Inline{Text: text[m[2]:m[3]], Href: text[m[4]:m[5]]})
		last = m[1]
	}
	if last < len(text) {
		out = append(out, Inline{Text: text[last:]})
	}
	if len(out) == 0 {
		return []Inline{{Text: text}}
	}
	return out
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
		line = strings.TrimPrefix(line, "|")
		line = trailRE.ReplaceAllString(line, "")
		var out [][]Inline
		for _, c := range strings.Split(line, "|") {
			out = append(out, ParseInline(api.JSTrim(c)))
		}
		return out
	}
	flushTable := func() {
		if len(tableLines) == 0 {
			return
		}
		if len(tableLines) >= 2 && sepRE.MatchString(tableLines[1]) {
			b := Block{Kind: "table", Header: splitRow(tableLines[0]), Rows: [][][]Inline{}}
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
		line := api.JSTrim(raw)
		if f := fenceRE.FindStringSubmatch(line); f != nil {
			if inCode {
				flushCode()
			} else {
				flushPara()
				flushBullets()
				inCode, codeLang, codeLines = true, api.JSTrim(f[1]), nil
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
		if h := headingRE.FindStringSubmatch(line); h != nil {
			flushPara()
			flushBullets()
			blocks = append(blocks, Block{Kind: "heading", Level: len(h[1]), Inline: ParseInline(h[2])})
		} else if b := bulletRE.FindStringSubmatch(line); b != nil {
			flushPara()
			bullets = append(bullets, b[1])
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
	flushCode() // close an unterminated fence
	return blocks
}

// Node is one ADF node; field order is TS's key order (type, text, marks, attrs, content).
type Node struct {
	Type    string `json:"type"`
	Text    string `json:"text,omitempty"`
	Marks   []Mark `json:"marks,omitempty"`
	Attrs   any    `json:"attrs,omitempty"`
	Content []Node `json:"content,omitempty"`
}

// Mark is a link mark.
type Mark struct {
	Type  string            `json:"type"`
	Attrs map[string]string `json:"attrs"`
}

// Doc is the ADF document.
type Doc struct {
	Type    string `json:"type"`
	Version int    `json:"version"`
	Content []Node `json:"content"`
}

// inlineToAdf drops blank runs and never returns [] (Jira rejects empty content).
func inlineToAdf(nodes []Inline) []Node {
	var out []Node
	for _, n := range nodes {
		if n.Text == "" {
			continue
		}
		t := Node{Type: "text", Text: n.Text}
		if n.Href != "" {
			t.Marks = []Mark{{Type: "link", Attrs: map[string]string{"href": n.Href}}}
		}
		out = append(out, t)
	}
	if len(out) == 0 {
		return []Node{{Type: "text", Text: " "}}
	}
	return out
}

func para(in []Inline) Node { return Node{Type: "paragraph", Content: inlineToAdf(in)} }

// ToADF is markdownToAdf.
func ToADF(md string) Doc {
	content := []Node{}
	for _, b := range ParseBlocks(md) {
		switch b.Kind {
		case "heading":
			content = append(content, Node{Type: "heading", Attrs: map[string]int{"level": b.Level}, Content: inlineToAdf(b.Inline)})
		case "bullets":
			list := Node{Type: "bulletList"}
			for _, it := range b.Items {
				list.Content = append(list.Content, Node{Type: "listItem", Content: []Node{para(it)}})
			}
			content = append(content, list)
		case "code":
			attrs := map[string]string{}
			if b.Lang != "" {
				attrs["language"] = b.Lang
			}
			code := b.Code
			if code == "" {
				code = " "
			}
			content = append(content, Node{Type: "codeBlock", Attrs: attrs, Content: []Node{{Type: "text", Text: code}}})
		case "table":
			head := Node{Type: "tableRow"}
			for _, c := range b.Header {
				head.Content = append(head.Content, Node{Type: "tableHeader", Content: []Node{para(c)}})
			}
			table := Node{Type: "table", Content: []Node{head}}
			for _, r := range b.Rows {
				row := Node{Type: "tableRow"}
				for _, c := range r {
					row.Content = append(row.Content, Node{Type: "tableCell", Content: []Node{para(c)}})
				}
				table.Content = append(table.Content, row)
			}
			content = append(content, table)
		default:
			content = append(content, para(b.Inline))
		}
	}
	return Doc{Type: "doc", Version: 1, Content: content}
}
