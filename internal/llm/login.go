package llm

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"time"
)

// LoginState says whether a subscription CLI can be used right now.
type LoginState int

const (
	// LoginUnknown means the state could not be determined (e.g. an older
	// CLI without a status command); xlocal then just tries.
	LoginUnknown LoginState = iota
	NotInstalled
	LoggedOut
	LoggedIn
)

// loginCheckTimeout bounds a status call; both CLIs answer in well under a
// second.
const loginCheckTimeout = 10 * time.Second

// statusRunner runs a status command and returns its stdout and exit error.
type statusRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func execStatus(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// LoginChecker reports the login state of the subscription CLIs.
type LoginChecker struct {
	lookPath func(string) (string, error)
	run      statusRunner
}

// NewLoginChecker checks the real CLIs in PATH.
func NewLoginChecker() *LoginChecker {
	return &LoginChecker{lookPath: exec.LookPath, run: execStatus}
}

// Check returns the login state of a subscription provider. The API provider
// always reports LoginUnknown.
func (c *LoginChecker) Check(p Provider) LoginState {
	switch p {
	case ClaudeCLI:
		return c.check("claude", func(out []byte, err error) LoginState {
			// `claude auth status` prints JSON and exits 1 when signed out.
			var status struct {
				LoggedIn *bool `json:"loggedIn"`
			}
			if json.Unmarshal(out, &status) != nil || status.LoggedIn == nil {
				return LoginUnknown
			}
			if *status.LoggedIn {
				return LoggedIn
			}
			return LoggedOut
		}, "auth", "status", "--json")
	case CodexCLI:
		return c.check("codex", func(out []byte, err error) LoginState {
			// `codex login status` exits 0 when signed in, 1 when not.
			var exitErr *exec.ExitError
			switch {
			case err == nil:
				return LoggedIn
			case asExitError(err, &exitErr) && exitErr.ExitCode() == 1:
				return LoggedOut
			}
			return LoginUnknown
		}, "login", "status")
	}
	return LoginUnknown
}

func (c *LoginChecker) check(bin string, interpret func([]byte, error) LoginState, args ...string) LoginState {
	path, err := c.lookPath(bin)
	if err != nil {
		return NotInstalled
	}
	ctx, cancel := context.WithTimeout(context.Background(), loginCheckTimeout)
	defer cancel()
	out, err := c.run(ctx, path, args...)
	if ctx.Err() != nil {
		return LoginUnknown
	}
	return interpret(out, err)
}

// LoginCommand is what the user runs to sign in to a subscription CLI.
func LoginCommand(p Provider) string {
	if p == CodexCLI {
		return "codex login"
	}
	return "claude auth login"
}

func asExitError(err error, target **exec.ExitError) bool {
	return errors.As(err, target)
}
