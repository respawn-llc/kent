package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"core/server/llm"
	"core/shared/config"
	"core/shared/imagefileio"
	"core/shared/pathutil"
	"core/shared/textutil"
)

func TestMetaContextBuildAppendsMentionedAgentFile(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	rootContent := "root instructions\n\n@rules.md\n"
	childContent := "included rule body"
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "rules.md"), []byte(childContent), 0o600); err != nil {
		t.Fatalf("write mentioned file: %v", err)
	}

	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	if len(result.Agents) != 1 {
		t.Fatalf("agent messages = %d, want one root message", len(result.Agents))
	}
	content := messageContent(result.Agents[0])
	if !strings.Contains(content, rootContent) || !strings.Contains(content, childContent) {
		t.Fatalf("agent message omitted root or mentioned file content: %q", content)
	}
}

func TestMetaContextBuildSkipsIneligibleMentionedFilesAndKeepsValidSibling(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	rootContent := "@rules.kwf\n@invalid.data\n@binary.data\n@missing.data\n@directory\n"
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "rules.kwf"), []byte("valid text from an unknown extension"), 0o600); err != nil {
		t.Fatalf("write valid mentioned file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "invalid.data"), append([]byte("invalid file payload"), 0xff), 0o600); err != nil {
		t.Fatalf("write invalid UTF-8 file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "binary.data"), []byte("\x00binary file payload"), 0o600); err != nil {
		t.Fatalf("write NUL-containing file: %v", err)
	}
	if err := os.Mkdir(filepath.Join(workspace, "directory"), 0o700); err != nil {
		t.Fatalf("make mentioned directory: %v", err)
	}

	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	content := messageContent(result.Agents[0])
	if !strings.Contains(content, "valid text from an unknown extension") {
		t.Fatalf("eligible mentioned file was omitted: %q", content)
	}
	for _, rejected := range []string{"invalid file payload", "binary file payload"} {
		if strings.Contains(content, rejected) {
			t.Fatalf("ineligible mention %q contributed content: %q", rejected, content)
		}
	}
}

func TestMetaContextBuildSkipsSelectedRootAndExpandsUndeliveredRoot(t *testing.T) {
	t.Parallel()

	globalDirectory := t.TempDir()
	globalPath := filepath.Join(globalDirectory, agentsFileName)
	var globalInstructions strings.Builder
	for index := range agentMentionMaxPaths + 1 {
		fmt.Fprintf(&globalInstructions, "@missing-%03d\n", index)
	}
	if err := os.WriteFile(globalPath, []byte(globalInstructions.String()), 0o600); err != nil {
		t.Fatalf("write global instructions: %v", err)
	}

	workspace := t.TempDir()
	workspacePath := filepath.Join(workspace, agentsFileName)
	workspaceInstructions := "@workspace-rules.md\n"
	if err := os.WriteFile(workspacePath, []byte(workspaceInstructions), 0o600); err != nil {
		t.Fatalf("write workspace instructions: %v", err)
	}
	workspaceRules := "newly discovered workspace rule"
	if err := os.WriteFile(filepath.Join(workspace, "workspace-rules.md"), []byte(workspaceRules), 0o600); err != nil {
		t.Fatalf("write workspace rule: %v", err)
	}

	selectedGlobal := llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeAgentsMD),
		SourcePath:  textutil.Value(globalPath),
		Content:     textutil.Value("already selected global instructions"),
	}
	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(globalDirectory).
		Build(metaContextBuildOptions{
			ExistingMessages: []llm.Message{selectedGlobal},
			IncludeAgents:    true,
		})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	if len(result.Agents) != 2 {
		t.Fatalf("agent messages = %d, want selected global and discovered workspace roots", len(result.Agents))
	}
	if messageContent(result.Agents[0]) != "already selected global instructions" {
		t.Fatalf("selected root content changed: %q", messageContent(result.Agents[0]))
	}
	if !strings.Contains(messageContent(result.Agents[1]), workspaceRules) {
		t.Fatalf("undelivered workspace root was not expanded: %q", messageContent(result.Agents[1]))
	}
}

func TestMetaContextBuildRecognizesMentionBoundariesAndPathForms(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	rootContent := "@start.md\nread @space.md\n(@paren.md [@square.md\n\"@quote.md\"\n" +
		"name@embedded.md\n\\@escaped.md\n@ missing.md\n@<unfinished.md\n" +
		"@README\n@📘指南\n「@cjk-open.md\n@notes,#.md\n@<angle space.md>\n@escaped\\ space.md\n@cut:ignored.md\n"
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}
	bodies := map[string]string{
		"start.md":         "body from line-start mention",
		"space.md":         "body from whitespace mention",
		"paren.md":         "body from parenthesis mention",
		"square.md":        "body from bracket mention",
		"quote.md":         "body from quote mention",
		"embedded.md":      "body from embedded at-sign",
		"escaped.md":       "body from escaped at-sign",
		"missing.md":       "body from separated at-sign",
		"unfinished.md":    "body from incomplete angle form",
		"README":           "body from extensionless mention",
		"📘指南":              "body from Unicode mention",
		"cjk-open.md":      "body from Unicode opening punctuation",
		"notes,#.md":       "body from literal punctuation",
		"angle space.md":   "body from angle-delimited path",
		"escaped space.md": "body from escaped-space path",
		"cut":              "body from forbidden-character boundary",
		"notes/_guide_.md": "body from source-spanning path",
	}
	for path, body := range bodies {
		targetPath := filepath.Join(workspace, path)
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
			t.Fatalf("create target directory for %q: %v", path, err)
		}
		if err := os.WriteFile(targetPath, []byte(body), 0o600); err != nil {
			t.Fatalf("write mention target %q: %v", path, err)
		}
	}
	rootContent += "@<notes/_guide_.md>\n"
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
		t.Fatalf("append source-spanning mention: %v", err)
	}

	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	content := messageContent(result.Agents[0])
	for _, body := range []string{
		bodies["start.md"], bodies["space.md"], bodies["paren.md"], bodies["square.md"],
		bodies["quote.md"], bodies["README"], bodies["📘指南"], bodies["cjk-open.md"], bodies["notes,#.md"],
		bodies["angle space.md"], bodies["escaped space.md"], bodies["cut"],
		bodies["notes/_guide_.md"],
	} {
		if !strings.Contains(content, body) {
			t.Errorf("eligible mention body %q is absent", body)
		}
	}
	orderedBodies := []string{
		bodies["start.md"], bodies["space.md"], bodies["paren.md"], bodies["square.md"],
		bodies["quote.md"], bodies["README"], bodies["📘指南"], bodies["cjk-open.md"], bodies["notes,#.md"],
		bodies["angle space.md"], bodies["escaped space.md"], bodies["cut"], bodies["notes/_guide_.md"],
	}
	last := -1
	for _, body := range orderedBodies {
		position := strings.Index(content, body)
		if position <= last {
			t.Fatalf("mention body %q appears out of source order", body)
		}
		last = position
	}
	for _, body := range []string{
		bodies["embedded.md"], bodies["escaped.md"], bodies["missing.md"], bodies["unfinished.md"],
	} {
		if strings.Contains(content, body) {
			t.Errorf("ineligible mention body %q was included", body)
		}
	}
}

func TestMetaContextBuildPreservesWindowsNativeMentionPaths(t *testing.T) {
	t.Parallel()
	if os.PathSeparator != '\\' {
		t.Skip("Windows path syntax is exercised on Windows")
	}

	base := t.TempDir()
	targetPath := filepath.Join(base, "rules.md")
	targetBody := "resolved with native Windows path spelling"
	if err := os.WriteFile(targetPath, []byte(targetBody), 0o600); err != nil {
		t.Fatalf("write target file: %v", err)
	}
	currentDirectory, err := os.Getwd()
	if err != nil {
		t.Fatalf("resolve current directory: %v", err)
	}
	volume := filepath.VolumeName(targetPath)
	if !strings.HasSuffix(volume, ":") || !strings.EqualFold(volume, filepath.VolumeName(currentDirectory)) {
		t.Skip("temporary target and process current directory do not share a drive-letter volume")
	}
	rootedPath := strings.ReplaceAll(strings.TrimPrefix(targetPath, volume), " ", `\ `)
	bareTargetPath := strings.ReplaceAll(targetPath, " ", `\ `)
	relativePath, err := filepath.Rel(currentDirectory, targetPath)
	if err != nil {
		t.Fatalf("make drive-relative target: %v", err)
	}
	tests := []struct {
		label      string
		spelling   string
		targetPath string
		angled     bool
	}{
		{label: "absolute drive", spelling: targetPath, targetPath: targetPath, angled: true},
		{label: "bare absolute followed by colon", spelling: bareTargetPath + ":followup", targetPath: targetPath},
		{label: "non-letter prefix colon", spelling: "1:extra", targetPath: filepath.Join(base, "non-letter prefix colon", "1")},
		{label: "volume rooted", spelling: rootedPath, targetPath: targetPath},
		{label: "drive relative", spelling: volume + strings.ReplaceAll(relativePath, " ", `\ `), targetPath: targetPath},
	}
	for _, test := range tests {
		t.Run(test.label, func(t *testing.T) {
			workspace := filepath.Join(base, test.label)
			if err := os.MkdirAll(workspace, 0o700); err != nil {
				t.Fatalf("create workspace: %v", err)
			}
			if test.targetPath != targetPath {
				if err := os.WriteFile(test.targetPath, []byte(targetBody), 0o600); err != nil {
					t.Fatalf("write native path target: %v", err)
				}
			}
			mention := "@" + test.spelling
			if test.angled {
				mention = "@<" + test.spelling + ">"
			}
			if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(mention+"\n"), 0o600); err != nil {
				t.Fatalf("write root instructions: %v", err)
			}
			result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
				withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
				Build(metaContextBuildOptions{IncludeAgents: true})
			if err != nil {
				t.Fatalf("build meta context: %v", err)
			}
			if !strings.Contains(messageContent(result.Agents[0]), targetBody) {
				t.Fatalf("native Windows path %q did not resolve the target", test.spelling)
			}
		})
	}
}

func TestMetaContextBuildIgnoresMarkdownCodeButScansComments(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	rootContent := "` @inline-code.md ` then @after-code.md\n**` @nested-inline-code.md `** then @after-nested-code.md\n" +
		"``` @fence-info.md\n@fenced-code.md\n```\n" +
		"    @indented-code.md\n\n<!-- @comment-mention.md -->\n@normal.md\n@plain.txt\n@nested.mdx\n@nested.markdown\n"
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}
	bodies := map[string]string{
		"inline-code.md":        "body from inline code",
		"fence-info.md":         "body from fence info",
		"fenced-code.md":        "body from fenced code",
		"indented-code.md":      "body from indented code",
		"comment-mention.md":    "body from comment",
		"normal.md":             "body from normal text",
		"after-code.md":         "body after inline code",
		"nested-inline-code.md": "body from nested inline code",
		"after-nested-code.md":  "body after nested inline code",
		"plain.txt":             "    @indented-text.md\n",
		"indented-text.md":      "body from indented plain text",
		"nested.mdx":            "` @mdx-code.md `\n",
		"nested.markdown":       "    @markdown-code.md\n",
		"mdx-code.md":           "body from MDX code",
		"markdown-code.md":      "body from Markdown code",
	}
	for path, body := range bodies {
		if err := os.WriteFile(filepath.Join(workspace, path), []byte(body), 0o600); err != nil {
			t.Fatalf("write mention target %q: %v", path, err)
		}
	}

	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	content := messageContent(result.Agents[0])
	for _, body := range []string{
		bodies["comment-mention.md"], bodies["normal.md"], bodies["after-code.md"], bodies["after-nested-code.md"], bodies["indented-text.md"],
	} {
		if !strings.Contains(content, body) {
			t.Errorf("plain-text or comment mention body %q is absent", body)
		}
	}
	for _, body := range []string{
		bodies["inline-code.md"], bodies["fence-info.md"], bodies["fenced-code.md"], bodies["indented-code.md"],
		bodies["nested-inline-code.md"], bodies["mdx-code.md"], bodies["markdown-code.md"],
	} {
		if strings.Contains(content, body) {
			t.Errorf("Markdown code mention body %q was included", body)
		}
	}
}

func TestMetaContextBuildKeepsMentionsOutsideMarkdownCodeSpans(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	rootContent := "[`sample`](https://example.test \"read @title-rules.md\")\nRead @outside-rules.md` @code.md `\n"
	titleRulesBody := "rule from Markdown link title"
	outsideRulesBody := "rule before Markdown code span"
	codeBody := "inside-code-span rule"
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}
	for path, body := range map[string]string{
		"title-rules.md":   titleRulesBody,
		"outside-rules.md": outsideRulesBody,
		"code.md":          codeBody,
	} {
		if err := os.WriteFile(filepath.Join(workspace, path), []byte(body), 0o600); err != nil {
			t.Fatalf("write target %q: %v", path, err)
		}
	}

	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	content := messageContent(result.Agents[0])
	if strings.Count(content, titleRulesBody) != 1 ||
		strings.Count(content, outsideRulesBody) != 1 ||
		strings.Contains(content, codeBody) {
		t.Fatalf("code-span boundary content = %q", content)
	}
}

func TestMetaContextBuildFindsAngleMentionAfterMalformedControl(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		rootContent string
		files       []struct {
			name    string
			content []byte
		}
	}{
		{
			name:        "Markdown",
			rootContent: "@<broken\t @<./space name.md>\n",
		},
		{
			name:        "plain text",
			rootContent: "@source.txt\n",
			files: []struct {
				name    string
				content []byte
			}{
				{name: "source.txt", content: []byte("@<broken\t @<./space name.md>\n")},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(test.rootContent), 0o600); err != nil {
				t.Fatalf("write root instructions: %v", err)
			}
			for _, file := range test.files {
				if err := os.WriteFile(filepath.Join(workspace, file.name), file.content, 0o600); err != nil {
					t.Fatalf("write source file %q: %v", file.name, err)
				}
			}
			targetBody := "valid same-line angle mention after malformed control"
			if err := os.WriteFile(filepath.Join(workspace, "space name.md"), []byte(targetBody), 0o600); err != nil {
				t.Fatalf("write angle mention target: %v", err)
			}

			result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
				withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
				Build(metaContextBuildOptions{IncludeAgents: true})
			if err != nil {
				t.Fatalf("build meta context: %v", err)
			}
			if !strings.Contains(messageContent(result.Agents[0]), targetBody) {
				t.Fatal("valid angle mention after the malformed candidate was omitted")
			}
		})
	}
}

func TestMetaContextBuildFindsMentionAfterMalformedAngleFlood(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	rootContent := "@plain.txt\n"
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}
	plainText := strings.Repeat("@< ", 50_000) + "@same-line.md\n@after-malformed.md\n"
	if err := os.WriteFile(filepath.Join(workspace, "plain.txt"), []byte(plainText), 0o600); err != nil {
		t.Fatalf("write malformed text fixture: %v", err)
	}
	for path, body := range map[string]string{
		"same-line.md":       "same-line mention after malformed angle syntax",
		"after-malformed.md": "next-line mention after malformed angle syntax",
	} {
		if err := os.WriteFile(filepath.Join(workspace, path), []byte(body), 0o600); err != nil {
			t.Fatalf("write valid sibling target %q: %v", path, err)
		}
	}

	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	content := messageContent(result.Agents[0])
	for _, body := range []string{
		"same-line mention after malformed angle syntax",
		"next-line mention after malformed angle syntax",
	} {
		if !strings.Contains(content, body) {
			t.Errorf("valid mention body %q after malformed angle syntax was omitted", body)
		}
	}
}

func TestMetaContextBuildWalksNestedMentionsDepthFirstAndStopsCycles(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	outside := t.TempDir()
	rootPath := filepath.Join(workspace, agentsFileName)
	rootContent := "@linked.md\n@second.md\n"
	if err := os.WriteFile(rootPath, []byte(rootContent), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}

	firstPath := filepath.Join(outside, "first.md")
	thirdPath := filepath.Join(outside, "third.md")
	firstBody := "alpha nested instruction\n@third.md\n@<" + rootPath + ">\n"
	thirdBody := "charlie nested instruction"
	secondBody := "bravo sibling instruction\n@third-alias.md\n"
	for path, body := range map[string]string{
		firstPath:                             firstBody,
		thirdPath:                             thirdBody,
		filepath.Join(workspace, "second.md"): secondBody,
		filepath.Join(workspace, "third.md"):  "wrong workspace-relative target",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write nested mention target %q: %v", path, err)
		}
	}
	if err := os.Symlink(firstPath, filepath.Join(workspace, "linked.md")); err != nil {
		t.Fatalf("link outside nested target: %v", err)
	}
	if err := os.Symlink(thirdPath, filepath.Join(workspace, "third-alias.md")); err != nil {
		t.Fatalf("link repeated nested target: %v", err)
	}

	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	content := messageContent(result.Agents[0])
	orderedBodies := []string{
		"alpha nested instruction",
		"charlie nested instruction",
		"bravo sibling instruction",
	}
	last := -1
	for _, body := range orderedBodies {
		if strings.Count(content, body) != 1 {
			t.Fatalf("nested body %q count = %d, want one", body, strings.Count(content, body))
		}
		position := strings.Index(content, body)
		if position <= last {
			t.Fatalf("nested body %q appears out of depth-first order", body)
		}
		last = position
	}
	if strings.Contains(content, "wrong workspace-relative target") {
		t.Fatal("symlink child was resolved relative to the link's directory")
	}
	if strings.Count(content, rootContent) != 1 {
		t.Fatalf("root instructions appear %d times after cycle traversal", strings.Count(content, rootContent))
	}
	resolvedFirst, err := filepath.EvalSymlinks(firstPath)
	if err != nil {
		t.Fatalf("resolve outside target: %v", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("resolve home for heading assertion: %v", err)
	}
	workingDirectory := workspace
	if !strings.Contains(content, pathutil.Compact(resolvedFirst, &home, &workingDirectory)) {
		t.Fatalf("compact resolved target path is absent from its section heading: %q", content)
	}
}

func TestMetaContextBuildAllowsOneHundredDistinctMentionsAndSkipsRepeats(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	var rootContent strings.Builder
	for index := 0; index < 100; index++ {
		name := fmt.Sprintf("target-%03d.md", index)
		fmt.Fprintf(&rootContent, "@%s\n", name)
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(fmt.Sprintf("eligible mention body %03d", index)), 0o600); err != nil {
			t.Fatalf("write target %q: %v", name, err)
		}
	}
	rootContent.WriteString("@target-000.md\n@target-000.md\n")
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent.String()), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}

	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	content := messageContent(result.Agents[0])
	if !strings.Contains(content, "eligible mention body 099") {
		t.Fatal("the hundredth distinct mentioned file was omitted")
	}
	if strings.Count(content, "eligible mention body 099") != 1 {
		t.Fatalf("hundredth distinct body count = %d, want one", strings.Count(content, "eligible mention body 099"))
	}
	for index := 1; index < 99; index++ {
		body := fmt.Sprintf("eligible mention body %03d", index)
		if strings.Count(content, body) != 1 {
			t.Fatalf("eligible body %q count = %d, want one", body, strings.Count(content, body))
		}
	}
	if strings.Count(content, "eligible mention body 000") != 1 {
		t.Fatalf("repeated mention body count = %d, want one", strings.Count(content, "eligible mention body 000"))
	}
}

func TestMetaContextBuildDiscardsNestedAdditionsAtTheOneHundredFirstRequest(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	rootContent := "@sibling.md\n@nested.md\n"
	siblingBody := "staged sibling body"
	nestedBody := "staged nested body"
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "sibling.md"), []byte(siblingBody), 0o600); err != nil {
		t.Fatalf("write sibling target: %v", err)
	}
	var nestedContent strings.Builder
	nestedContent.WriteString(nestedBody)
	nestedContent.WriteByte('\n')
	for index := 0; index < 99; index++ {
		fmt.Fprintf(&nestedContent, "@missing-%03d.md\n", index)
	}
	if err := os.WriteFile(filepath.Join(workspace, "nested.md"), []byte(nestedContent.String()), 0o600); err != nil {
		t.Fatalf("write nested target: %v", err)
	}

	result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build meta context: %v", err)
	}
	content := messageContent(result.Agents[0])
	if !strings.Contains(content, rootContent) {
		t.Fatal("overflow discarded the original root instructions")
	}
	if strings.Contains(content, siblingBody) || strings.Contains(content, nestedBody) {
		t.Fatalf("overflow retained a partial nested expansion: %q", content)
	}
	extractOverflowNote := func(content, root string) string {
		t.Helper()
		rootIndex := strings.Index(content, root)
		if rootIndex < 0 {
			t.Fatal("overflow omitted the original root instructions")
		}
		suffix := content[rootIndex+len(root):]
		if !strings.HasPrefix(suffix, "\n\n") {
			t.Fatal("overflow omitted the separator before its note")
		}
		note := strings.TrimPrefix(suffix, "\n\n")
		noteLines := strings.Split(note, "\n")
		if len(noteLines) != 2 || noteLines[0] == "" || noteLines[1] == "" {
			t.Fatalf("overflow note has %d non-empty lines, want two", len(noteLines))
		}
		return note
	}
	lookupNote := extractOverflowNote(content, rootContent)

	sizeWorkspace := t.TempDir()
	sizeRoot := "@large.md\n"
	if err := os.WriteFile(filepath.Join(sizeWorkspace, agentsFileName), []byte(sizeRoot), 0o600); err != nil {
		t.Fatalf("write size-overflow root: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(sizeWorkspace, "large.md"),
		[]byte(strings.Repeat("x", agentMentionMaxFileBytes)),
		0o600,
	); err != nil {
		t.Fatalf("write size-overflow target: %v", err)
	}
	sizeResult, err := newMetaContextBuilder(sizeWorkspace, "", "", config.SkillPolicy{}, time.Time{}).
		withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
		Build(metaContextBuildOptions{IncludeAgents: true})
	if err != nil {
		t.Fatalf("build size-overflow meta context: %v", err)
	}
	sizeContent := messageContent(sizeResult.Agents[0])
	sizeNote := extractOverflowNote(sizeContent, sizeRoot)
	if sizeNote != lookupNote {
		t.Fatal("lookup and size overflow did not append the same note")
	}
}

func TestMetaContextBuildEnforcesTheCompleteReminderTokenBoundary(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	rootContent := "@payload.md\n"
	if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
		t.Fatalf("write root instructions: %v", err)
	}
	payloadPath := filepath.Join(workspace, "payload.md")
	globalDirectory := filepath.Join(t.TempDir(), "global")
	buildContent := func() string {
		t.Helper()
		result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
			withGlobalConfigDir(globalDirectory).
			Build(metaContextBuildOptions{IncludeAgents: true})
		if err != nil {
			t.Fatalf("build meta context: %v", err)
		}
		return messageContent(result.Agents[0])
	}
	rootOnlyContent := buildContent()
	if err := os.WriteFile(payloadPath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write baseline payload: %v", err)
	}
	baseline := buildContent()
	const maxReminderBytes = 4 * 40_000
	bodyLength := maxReminderBytes - (len(baseline) - 1)
	if bodyLength <= 0 {
		t.Fatalf("baseline message length %d exceeds the combined size boundary", len(baseline))
	}

	const startMarker = "unique-payload-start:"
	const endMarker = ":unique-payload-end"
	paddingLength := bodyLength - len(startMarker) - len(endMarker)
	if paddingLength < 0 {
		t.Fatalf("message overhead %d leaves no room for fixture markers", len(baseline)-1)
	}
	exactBody := startMarker + strings.Repeat("x", paddingLength) + endMarker
	if err := os.WriteFile(payloadPath, []byte(exactBody), 0o600); err != nil {
		t.Fatalf("write exact-boundary payload: %v", err)
	}
	exactContent := buildContent()
	if len(exactContent) != maxReminderBytes || textutil.ApproxTokenCount(len(exactContent)) != 40_000 {
		t.Fatalf("exact-boundary message size = %d bytes / %d tokens", len(exactContent), textutil.ApproxTokenCount(len(exactContent)))
	}
	if !strings.HasSuffix(exactContent, exactBody) {
		t.Fatal("payload at the combined limit was omitted")
	}

	overflowPaddingLength := bodyLength + 1 - len(startMarker) - len(endMarker)
	overflowBody := startMarker + strings.Repeat("x", overflowPaddingLength) + endMarker
	if err := os.WriteFile(payloadPath, []byte(overflowBody), 0o600); err != nil {
		t.Fatalf("write over-boundary payload: %v", err)
	}
	overflowContent := buildContent()
	overflowSuffix := strings.TrimPrefix(overflowContent, rootOnlyContent)
	noteLines := strings.Split(strings.TrimPrefix(overflowSuffix, "\n\n"), "\n")
	paddingMarker := strings.Repeat("x", 64)
	if !strings.HasPrefix(overflowContent, rootOnlyContent) ||
		!strings.HasPrefix(overflowSuffix, "\n\n") ||
		len(noteLines) != 2 || noteLines[0] == "" || noteLines[1] == "" ||
		strings.Contains(overflowContent, startMarker) ||
		strings.Contains(overflowContent, paddingMarker) ||
		strings.Contains(overflowContent, endMarker) {
		t.Fatal("one-byte combined overflow did not keep the root, append a note, and discard all file bytes")
	}
}

func TestAgentMentionReadRejectsGrowthPastTheIndividualLimit(t *testing.T) {
	t.Parallel()

	const individualLimit = 278_528
	path := filepath.Join(t.TempDir(), "growing.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", individualLimit)), 0o600); err != nil {
		t.Fatalf("write initial file: %v", err)
	}
	file, info, err := imagefileio.OpenRegularFile(path)
	if err != nil {
		t.Fatalf("open regular file: %v", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Errorf("close opened file: %v", err)
		}
	}()
	if info.Size() != individualLimit {
		t.Fatalf("opened file size = %d, want exact individual limit", info.Size())
	}

	appender, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open file for growth: %v", err)
	}
	if _, err := appender.Write([]byte("x")); err != nil {
		_ = appender.Close()
		t.Fatalf("append after open: %v", err)
	}
	if err := appender.Close(); err != nil {
		t.Fatalf("close file after growth: %v", err)
	}

	data, oversized, err := imagefileio.ReadLimited(file, individualLimit)
	if err != nil {
		t.Fatalf("read bounded file: %v", err)
	}
	if !oversized || len(data) != 0 {
		t.Fatalf("bounded read returned %d bytes and oversized=%t, want no data and overflow", len(data), oversized)
	}
}

func TestMetaContextBuildHandlesIndividualMentionSizeBoundary(t *testing.T) {
	t.Parallel()

	const individualLimit = 278_528
	t.Run("equal limit participates in complete reminder limit", func(t *testing.T) {
		workspace := t.TempDir()
		rootContent := "@small.md\n@exact.md\n"
		smallBody := "small sibling staged before exact-size file"
		exactBody := strings.Repeat("q", individualLimit)
		for path, body := range map[string][]byte{
			filepath.Join(workspace, agentsFileName): []byte(rootContent),
			filepath.Join(workspace, "small.md"):     []byte(smallBody),
			filepath.Join(workspace, "exact.md"):     []byte(exactBody),
		} {
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatalf("write file %q: %v", path, err)
			}
		}

		result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
			withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
			Build(metaContextBuildOptions{IncludeAgents: true})
		if err != nil {
			t.Fatalf("build meta context: %v", err)
		}
		content := messageContent(result.Agents[0])
		if !strings.Contains(content, rootContent) || strings.Contains(content, smallBody) || strings.Contains(content, strings.Repeat("q", 32)) {
			t.Fatal("eligible exact-size file did not discard every addition on combined overflow")
		}
	})

	t.Run("over limit file is skipped and valid sibling survives", func(t *testing.T) {
		workspace := t.TempDir()
		rootContent := "@oversized.md\n@valid.md\n"
		oversizedMarker := "oversized individual body"
		oversizedBody := oversizedMarker + strings.Repeat("z", individualLimit+1-len(oversizedMarker))
		validBody := "valid sibling after oversized file"
		if len(oversizedBody) != individualLimit+1 {
			t.Fatalf("oversized fixture size = %d, want exactly one byte above boundary", len(oversizedBody))
		}
		if err := os.WriteFile(filepath.Join(workspace, agentsFileName), []byte(rootContent), 0o600); err != nil {
			t.Fatalf("write root instructions: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workspace, "oversized.md"), []byte(oversizedBody), 0o600); err != nil {
			t.Fatalf("write oversized file: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workspace, "valid.md"), []byte(validBody), 0o600); err != nil {
			t.Fatalf("write valid sibling: %v", err)
		}

		result, err := newMetaContextBuilder(workspace, "", "", config.SkillPolicy{}, time.Time{}).
			withGlobalConfigDir(filepath.Join(t.TempDir(), "global")).
			Build(metaContextBuildOptions{IncludeAgents: true})
		if err != nil {
			t.Fatalf("build meta context: %v", err)
		}
		content := messageContent(result.Agents[0])
		if !strings.Contains(content, validBody) || strings.Contains(content, oversizedMarker) {
			t.Fatal("individually oversized file was not skipped independently of its valid sibling")
		}
	})
}
