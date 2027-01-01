package markdown

import (
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

var parser = goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser()

// Parse parses source as GitHub Flavored Markdown.
func Parse(source []byte) ast.Node {
	return parser.Parse(text.NewReader(source))
}
