package postprocess

import (
	"bufio"
	"context"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"core/server/tools"
	"core/shared/toolspec"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

type sanitizerProcessor struct{}

func (sanitizerProcessor) ID() string {
	return "builtin/sanitize-output"
}

type gitWorktreeAdvisoryProcessor struct{}

func (gitWorktreeAdvisoryProcessor) ID() string {
	return "builtin/git-worktree-advisory"
}

func (p gitWorktreeAdvisoryProcessor) Process(_ context.Context, envelope Envelope) (Decision, error) {
	for _, invocation := range envelope.Request.Invocations {
		if len(invocation.Args) == 0 || tools.NormalizeShellCommandName(invocation.Args[0]) != "git" {
			continue
		}
		subcommand, ok := gitSubcommand(invocation.Args)
		if !ok || subcommand != "worktree" {
			continue
		}
		warning, err := NewWarning("[System note: prefer `kent worktree` commands for a better experience].")
		if err != nil {
			return Decision{}, err
		}
		return Decision{Action: ActionSkip, Next: envelope, Warning: warning}, nil
	}
	return Skip(envelope), nil
}

func gitSubcommand(args []string) (string, bool) {
	for index := 1; index < len(args); {
		arg := args[index]
		switch arg {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix":
			if index+1 >= len(args) {
				return "", false
			}
			index += 2
		case "-p", "--paginate", "-P", "--no-pager", "--no-replace-objects", "--bare",
			"--literal-pathspecs", "--glob-pathspecs", "--noglob-pathspecs", "--icase-pathspecs",
			"--no-optional-locks", "--no-advice", "--":
			index++
		default:
			if gitGlobalOptionWithInlineValue(arg) {
				index++
				continue
			}
			if strings.HasPrefix(arg, "-") {
				return "", false
			}
			return arg, true
		}
	}
	return "", false
}

func gitGlobalOptionWithInlineValue(arg string) bool {
	for _, prefix := range []string{
		"--git-dir=",
		"--work-tree=",
		"--namespace=",
		"--super-prefix=",
		"--config-env=",
		"--exec-path=",
	} {
		if strings.HasPrefix(arg, prefix) && len(arg) > len(prefix) {
			return true
		}
	}
	return false
}

func (p sanitizerProcessor) Process(_ context.Context, envelope Envelope) (Decision, error) {
	sanitized := SanitizeOutput(envelope.CurrentOutput)
	if sanitized == envelope.CurrentOutput {
		return Skip(envelope), nil
	}
	return Continue(envelope.WithCurrent(sanitized), p.ID()), nil
}

type goTestSuccessProcessor struct{}

func (goTestSuccessProcessor) ID() string {
	return "builtin/go-test-pass"
}

func (goTestSuccessProcessor) Scope() Scope {
	return Scope{
		ToolNames:    []toolspec.ID{toolspec.ToolExecCommand},
		CommandNames: []string{"go"},
		ExitCodes:    ExitCodeSuccess,
	}
}

func (p goTestSuccessProcessor) Process(_ context.Context, envelope Envelope) (Decision, error) {
	req := envelope.Request
	req.Output = envelope.CurrentOutput
	if len(req.ParsedArgs) < 2 {
		return Skip(envelope), nil
	}
	if strings.TrimSpace(req.ParsedArgs[1]) != "test" {
		return Skip(envelope), nil
	}
	if goTestRequiresDetailedOutput(req.ParsedArgs[2:]) {
		return Skip(envelope), nil
	}
	return Halt(envelope.WithCurrent("PASS"), p.ID()), nil
}

func goTestRequiresDetailedOutput(args []string) bool {
	for _, arg := range args {
		trimmed := strings.TrimSpace(arg)
		switch {
		case trimmed == "-bench", strings.HasPrefix(trimmed, "-bench="), strings.HasPrefix(trimmed, "--bench="):
			return true
		case trimmed == "-cover", strings.HasPrefix(trimmed, "-cover="), strings.HasPrefix(trimmed, "--cover="), strings.HasPrefix(trimmed, "-coverprofile="), strings.HasPrefix(trimmed, "-covermode="), strings.HasPrefix(trimmed, "-coverpkg="):
			return true
		case trimmed == "-json", trimmed == "--json":
			return true
		}
	}
	return false
}

func SanitizeOutput(s string) string {
	if s == "" {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	write := normalizedOutput(&b)
	for _, r := range xansi.Strip(s) {
		write(r)
	}
	return b.String()
}

// CopySanitizedOutput carries ANSI, UTF-8 and CRLF state across log reads.
func CopySanitizedOutput(dst io.Writer, src io.Reader) error {
	out := bufio.NewWriter(dst)
	write := normalizedOutput(out)
	p := xansi.NewParser()
	reader := bufio.NewReader(src)
	var encoded [utf8.UTFMax]byte
	n := 0
	for {
		b, err := reader.ReadByte()
		if err != nil && err != io.EOF {
			return err
		}
		if err == nil {
			action := p.Advance(b)
			if n == 0 && p.State() != parser.Utf8State {
				if action == parser.PrintAction || action == parser.ExecuteAction {
					write(rune(b))
				}
				continue
			}
			encoded[n] = b
			n++
			if p.State() == parser.Utf8State {
				continue
			}
		}
		// Like ansi.Strip, preserve every byte of the parser's UTF-8 group.
		// A malformed group can contain printable characters after RuneError.
		for _, r := range string(encoded[:n]) {
			write(r)
		}
		if err == io.EOF {
			return out.Flush()
		}
		n = 0
	}
}

func normalizedOutput(dst interface{ WriteRune(rune) (int, error) }) func(rune) {
	var prevCR bool
	return func(r rune) {
		skipLF := prevCR && r == '\n'
		prevCR = r == '\r'
		if prevCR {
			r = '\n'
		}
		if !skipLF && (r == '\n' || r == '\t' || !unicode.IsControl(r)) {
			// strings.Builder always succeeds; bufio.Writer reports errors on Flush.
			_, _ = dst.WriteRune(r)
		}
	}
}
