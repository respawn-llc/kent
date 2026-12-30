package runtime

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"core/shared/config"
	"core/shared/imagefileio"
	"core/shared/pathutil"
	"core/shared/textutil"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

const (
	agentMentionMaxPaths       = 100
	agentMentionMaxFileBytes   = 272 * 1024
	agentMentionMaxReminderTok = 40_000
	agentMentionOverflowNote   = "---END FILE---\nThis file contains mentions of other files (with `@`-syntax). Read the provided documents in full when relevant to your work."
)

type agentMentionScanner struct {
	source          []byte
	cursor          int
	excludedRanges  []agentMentionRange
	excludedCurrent int
	angleNoCloseEnd int
}

type agentMentionRange struct {
	start int
	end   int
}

type agentMentionExpansion struct {
	home             string
	workingDirectory *string
	rootContent      []byte
	requestedPaths   map[string]struct{}
	includedFiles    []os.FileInfo
	pendingContent   []byte
}

func renderAgentInstructions(compactPath string, contents []byte) []byte {
	rendered := []byte("# Authoritative instructions, rules, and important context from the " + compactPath + " file:\n\n")
	return append(rendered, contents...)
}

func expandAgentInstructions(path string, contents []byte, home string, workingDirectory *string) []byte {
	root := renderAgentInstructions(pathutil.Compact(path, &home, workingDirectory), contents)
	resolvedRoot, err := config.ResolveExistingPathRealPath(path)
	if err != nil {
		log.Printf("resolve AGENTS.md root %q for mentions: %v", path, err)
		return root
	}
	rootInfo, err := os.Stat(resolvedRoot)
	if err != nil {
		log.Printf("stat AGENTS.md root %q for mentions: %v", resolvedRoot, err)
		return root
	}

	expansion := agentMentionExpansion{
		home:             home,
		workingDirectory: workingDirectory,
		rootContent:      root,
		requestedPaths:   make(map[string]struct{}),
		includedFiles:    []os.FileInfo{rootInfo},
	}
	if expansion.walk(contents, filepath.Dir(resolvedRoot), isAgentMentionMarkdown(path)) {
		return appendAgentInstructions(root, []byte(agentMentionOverflowNote))
	}
	return append(root, expansion.pendingContent...)
}

func appendAgentInstructions(root, additions []byte) []byte {
	if len(additions) == 0 {
		return root
	}
	result := make([]byte, 0, len(root)+2+len(additions))
	result = append(result, root...)
	result = append(result, '\n', '\n')
	return append(result, additions...)
}

func (e *agentMentionExpansion) walk(source []byte, containingDirectory string, markdown bool) bool {
	var excluded []agentMentionRange
	if markdown {
		excluded = agentMarkdownCodeRanges(source)
	}
	scanner := agentMentionScanner{source: source, excludedRanges: excluded}
	for {
		mention, ok := scanner.next()
		if !ok {
			return false
		}
		requestedPath, err := e.requestPath(mention, containingDirectory)
		if err != nil {
			log.Printf("resolve AGENTS.md mention %q: %v", mention, err)
			continue
		}
		if _, seen := e.requestedPaths[requestedPath]; seen {
			continue
		}
		if len(e.requestedPaths) == agentMentionMaxPaths {
			return true
		}
		e.requestedPaths[requestedPath] = struct{}{}

		resolvedPath, err := config.ResolveExistingPathRealPath(requestedPath)
		if err != nil {
			log.Printf("resolve AGENTS.md mention %q: %v", requestedPath, err)
			continue
		}
		file, info, err := imagefileio.OpenRegularFile(resolvedPath)
		if err != nil {
			log.Printf("open AGENTS.md mention %q: %v", resolvedPath, err)
			continue
		}
		if info.Size() > agentMentionMaxFileBytes {
			if closeErr := file.Close(); closeErr != nil {
				log.Printf("close oversized AGENTS.md mention %q: %v", resolvedPath, closeErr)
			}
			continue
		}
		if e.wasIncluded(info) {
			if closeErr := file.Close(); closeErr != nil {
				log.Printf("close repeated AGENTS.md mention %q: %v", resolvedPath, closeErr)
			}
			continue
		}

		data, oversized, readErr := imagefileio.ReadLimited(file, agentMentionMaxFileBytes)
		closeErr := file.Close()
		if readErr != nil {
			log.Printf("read AGENTS.md mention %q: %v", resolvedPath, readErr)
			continue
		}
		if closeErr != nil {
			log.Printf("close AGENTS.md mention %q: %v", resolvedPath, closeErr)
			continue
		}
		if oversized || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			continue
		}

		section := renderAgentInstructions(
			pathutil.Compact(resolvedPath, &e.home, e.workingDirectory),
			data,
		)
		prospectiveSize := len(e.rootContent) + len(e.pendingContent) + 2 + len(section)
		if textutil.ApproxTokenCount(prospectiveSize) > agentMentionMaxReminderTok {
			return true
		}
		e.pendingContent = append(e.pendingContent, '\n', '\n')
		e.pendingContent = append(e.pendingContent, section...)
		e.includedFiles = append(e.includedFiles, info)
		if e.walk(data, filepath.Dir(resolvedPath), isAgentMentionMarkdown(resolvedPath)) {
			return true
		}
	}
}

func (e *agentMentionExpansion) requestPath(mention, containingDirectory string) (string, error) {
	path := filepath.FromSlash(mention)
	if strings.HasPrefix(mention, "~/") {
		path = filepath.Join(e.home, filepath.FromSlash(strings.TrimPrefix(mention, "~/")))
	} else if !filepath.IsAbs(path) &&
		filepath.VolumeName(path) == "" &&
		!(os.PathSeparator == '\\' && len(path) > 0 && path[0] == '\\') {
		path = filepath.Join(containingDirectory, path)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(absolute), nil
}

func (e *agentMentionExpansion) wasIncluded(info os.FileInfo) bool {
	for _, included := range e.includedFiles {
		if os.SameFile(included, info) {
			return true
		}
	}
	return false
}

func (s *agentMentionScanner) next() (string, bool) {
	for s.cursor < len(s.source) {
		for s.excludedCurrent < len(s.excludedRanges) &&
			s.cursor >= s.excludedRanges[s.excludedCurrent].end {
			s.excludedCurrent++
		}
		if s.excludedCurrent < len(s.excludedRanges) &&
			s.cursor >= s.excludedRanges[s.excludedCurrent].start {
			s.cursor = s.excludedRanges[s.excludedCurrent].end
			continue
		}
		index := s.cursor
		r, width := utf8.DecodeRune(s.source[index:])
		s.cursor += width
		if r != '@' || !agentMentionCanStart(s.source, index) {
			continue
		}
		if index < s.angleNoCloseEnd && index+width < len(s.source) && s.source[index+width] == '<' {
			continue
		}
		limit := len(s.source)
		if s.excludedCurrent < len(s.excludedRanges) &&
			s.excludedRanges[s.excludedCurrent].start > index {
			limit = s.excludedRanges[s.excludedCurrent].start
		}
		path, end, ok := parseAgentMentionPath(s.source, index+width, limit)
		if !ok {
			if index+width < len(s.source) && s.source[index+width] == '<' && end > s.angleNoCloseEnd {
				s.angleNoCloseEnd = end
			}
			continue
		}
		s.cursor = end
		return path, true
	}
	return "", false
}

func isAgentMentionMarkdown(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".mdx", ".markdown":
		return true
	default:
		return false
	}
}

func agentMarkdownCodeRanges(source []byte) []agentMentionRange {
	document := goldmark.New().Parser().Parse(text.NewReader(source))
	var ranges []agentMentionRange
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch typed := node.(type) {
		case *ast.CodeSpan:
			start := typed.Pos()
			if start >= 0 && start < len(source) {
				openerEnd := start
				for openerEnd < len(source) && source[openerEnd] == '`' {
					openerEnd++
				}
				if openerEnd > start {
					ranges = append(ranges, agentMentionRange{start: start, end: openerEnd})
				}
			}
			for child := typed.FirstChild(); child != nil; child = child.NextSibling() {
				textNode, ok := child.(*ast.Text)
				if ok && textNode.Segment.Start < textNode.Segment.Stop {
					ranges = append(ranges, agentMentionRange{
						start: textNode.Segment.Start,
						end:   textNode.Segment.Stop,
					})
				}
			}
		case *ast.CodeBlock, *ast.FencedCodeBlock:
			start := typed.Pos()
			if start < 0 && typed.Lines().Len() > 0 {
				start = typed.Lines().At(0).Start
			}
			if start >= 0 && start < len(source) {
				ranges = append(ranges, agentMarkdownLineRange(source, start))
			}
			for line := 0; line < typed.Lines().Len(); line++ {
				ranges = append(ranges, agentMarkdownLineRange(source, typed.Lines().At(line).Start))
			}
		}
		return ast.WalkContinue, nil
	})
	sort.Slice(ranges, func(left, right int) bool {
		if ranges[left].start == ranges[right].start {
			return ranges[left].end < ranges[right].end
		}
		return ranges[left].start < ranges[right].start
	})
	merged := ranges[:0]
	for _, current := range ranges {
		if len(merged) == 0 || current.start > merged[len(merged)-1].end {
			merged = append(merged, current)
			continue
		}
		if current.end > merged[len(merged)-1].end {
			merged[len(merged)-1].end = current.end
		}
	}
	return merged
}

func agentMarkdownLineRange(source []byte, position int) agentMentionRange {
	if position < 0 {
		position = 0
	}
	if position > len(source) {
		position = len(source)
	}
	start := bytes.LastIndexByte(source[:position], '\n') + 1
	end := len(source)
	if newline := bytes.IndexByte(source[position:], '\n'); newline >= 0 {
		end = position + newline + 1
	}
	return agentMentionRange{start: start, end: end}
}

func agentMentionCanStart(source []byte, at int) bool {
	if at == 0 {
		return true
	}
	previous, _ := utf8.DecodeLastRune(source[:at])
	if unicode.IsSpace(previous) {
		return true
	}
	return unicode.Is(unicode.Ps, previous) ||
		unicode.Is(unicode.Pi, previous) ||
		strings.ContainsRune("'\"", previous)
}

func parseAgentMentionPath(source []byte, start, limit int) (string, int, bool) {
	if limit > len(source) {
		limit = len(source)
	}
	if start >= limit {
		return "", start, false
	}
	if source[start] == '<' {
		for end := start + 1; end < limit; {
			r, width := utf8.DecodeRune(source[end:])
			if r == '\n' || r == '\r' || unicode.IsControl(r) {
				return "", agentMentionLineEnd(source, end, limit), false
			}
			if r == '>' {
				if end == start+1 {
					return "", end + width, false
				}
				return unescapeAgentMentionSpaces(string(source[start+1 : end])), end + width, true
			}
			end += width
		}
		return "", limit, false
	}

	var path strings.Builder
	end := start
	for end < limit {
		r, width := utf8.DecodeRune(source[end:])
		if r == ':' && agentMentionDrivePrefix(source, start, end, width, limit) {
			path.WriteRune(r)
			end += width
			continue
		}
		if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`<>:"|?*`, r) {
			break
		}
		if r == '\\' {
			if end+width < len(source) && source[end+width] == ' ' {
				path.WriteByte(' ')
				end += width + 1
				continue
			}
			if os.PathSeparator != '\\' {
				break
			}
		}
		path.Write(source[end : end+width])
		end += width
	}
	if path.Len() == 0 {
		return "", start, false
	}
	return path.String(), end, true
}

func agentMentionDrivePrefix(source []byte, pathStart, colon, width, limit int) bool {
	if os.PathSeparator != '\\' || width != 1 || colon+width > limit {
		return false
	}
	return filepath.VolumeName(string(source[pathStart:colon+width])) != ""
}

func unescapeAgentMentionSpaces(path string) string {
	return strings.ReplaceAll(path, `\ `, " ")
}

func agentMentionLineEnd(source []byte, start, limit int) int {
	if newline := bytes.IndexAny(source[start:limit], "\r\n"); newline >= 0 {
		return start + newline
	}
	return limit
}
