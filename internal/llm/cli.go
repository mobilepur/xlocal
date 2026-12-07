package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// cliTimeout bounds a single CLI invocation; it has to cover a whole chunk of
// strings.
const cliTimeout = 10 * time.Minute

// runner executes a binary with the prompt on stdin. It is a variable on the
// backends so tests can replace it. stdout is returned even when the command
// fails, because Claude Code reports its errors there.
type runner func(ctx context.Context, name string, args []string, stdin string) (stdout []byte, err error)

func execRunner(ctx context.Context, name string, args []string, stdin string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, cliTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	// Run from a neutral directory so the CLI does not pick up a project's
	// CLAUDE.md, AGENTS.md or local settings.
	cmd.Dir = os.TempDir()
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return stdout.Bytes(), fmt.Errorf("%s failed: %w%s", filepath.Base(name), err, detail(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// detail formats a stderr tail for an error message ("" when empty).
func detail(stderr string) string {
	if t := tail(stderr); t != "" {
		return ": " + t
	}
	return ""
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	const max = 400
	if len(s) > max {
		return "…" + s[len(s)-max:]
	}
	return s
}

// Claude translates through `claude -p` using the Claude subscription login.
type Claude struct {
	Binary string // resolved path of the claude binary
	Model  string // alias ("sonnet") or full ID; empty = CLI default
	run    runner
}

// NewClaude looks up the claude binary.
func NewClaude(model string) (*Claude, error) {
	path, err := exec.LookPath("claude")
	if err != nil {
		return nil, fmt.Errorf("the claude CLI was not found in PATH — install Claude Code and sign in with `claude`")
	}
	return &Claude{Binary: path, Model: model, run: execRunner}, nil
}

// BatchesStrings implements Batcher.
func (c *Claude) BatchesStrings() {}

func (c *Claude) args() []string {
	// No tools, no persisted session, no user/project settings: a plain
	// text-in/text-out call. --bare would also skip the subscription login.
	args := []string{"-p", "--output-format", "json", "--tools", "", "--no-session-persistence", "--setting-sources", ""}
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	return args
}

type claudeResult struct {
	Result  string `json:"result"`
	IsError bool   `json:"is_error"`
}

func (c *Claude) Complete(ctx context.Context, prompt string) (string, error) {
	out, runErr := c.run(ctx, c.Binary, c.args(), prompt)
	var res claudeResult
	if err := json.Unmarshal(out, &res); err != nil {
		if runErr != nil {
			return "", runErr
		}
		return "", fmt.Errorf("unexpected claude output: %w", err)
	}
	text := strings.TrimSpace(res.Result)
	if res.IsError || runErr != nil {
		if text == "" {
			return "", runErr
		}
		return "", fmt.Errorf("claude: %s%s", text, loginHint(ClaudeCLI, text))
	}
	if text == "" {
		return "", fmt.Errorf("no text in response")
	}
	return text, nil
}

// loginHint suggests the sign-in command when a CLI error says the user is
// not signed in.
func loginHint(p Provider, msg string) string {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "not logged in") || strings.Contains(lower, "login") || strings.Contains(lower, "log in") || strings.Contains(lower, "sign in") {
		return " — sign in with `" + LoginCommand(p) + "`"
	}
	return ""
}

// Codex translates through `codex exec` using the ChatGPT subscription login.
type Codex struct {
	Binary string
	Model  string // empty = Codex default
	run    runner
}

// NewCodex looks up the codex binary.
func NewCodex(model string) (*Codex, error) {
	path, err := exec.LookPath("codex")
	if err != nil {
		return nil, fmt.Errorf("the codex CLI was not found in PATH — install Codex and sign in with `codex login`")
	}
	return &Codex{Binary: path, Model: model, run: execRunner}, nil
}

// BatchesStrings implements Batcher.
func (c *Codex) BatchesStrings() {}

func (c *Codex) args(outFile string) []string {
	// --ignore-user-config keeps the user's MCP servers and model choice out
	// of the call; auth still comes from CODEX_HOME.
	args := []string{"exec", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "--ephemeral", "-s", "read-only", "-o", outFile}
	if c.Model != "" {
		args = append(args, "-m", c.Model)
	}
	return append(args, "-")
}

func (c *Codex) Complete(ctx context.Context, prompt string) (string, error) {
	f, err := os.CreateTemp("", "xlocal-codex-*.txt")
	if err != nil {
		return "", err
	}
	f.Close()
	defer os.Remove(f.Name())

	if _, err := c.run(ctx, c.Binary, c.args(f.Name()), prompt); err != nil {
		return "", fmt.Errorf("%w%s", err, loginHint(CodexCLI, err.Error()))
	}
	data, err := os.ReadFile(f.Name())
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "", fmt.Errorf("no text in response")
	}
	return text, nil
}
