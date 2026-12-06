package process

import (
	"strings"
	"time"
)

// Command describes a process invocation and its resolved options for use by
// [Fake] implementations and test assertions.
type Command struct {
	// Program is the executable name or path, such as "git". It is empty for
	// shell commands.
	Program string
	// Args holds the arguments passed after Program, exactly as supplied.
	Args []string
	// Script is the shell command string passed to [Runner.Shell] or
	// [Runner.StartShell], and is empty for direct program invocations.
	Script string
	// Dir is the working directory resolved against the application's base
	// path.
	Dir string
	// Timeout is the maximum total run duration, or 0 for no limit.
	Timeout time.Duration
	// IdleTimeout is the maximum duration without output, or 0 for no limit.
	IdleTimeout time.Duration
	// Env holds environment variables explicitly set with [Runner.Env],
	// excluding inherited variables.
	Env map[string]string
	// UnsetEnv lists inherited environment variables removed with
	// [Runner.UnsetEnv].
	UnsetEnv []string
	// InheritEnv reports whether the process inherits the application's
	// environment.
	InheritEnv bool
	// Input is the text written to the process's standard input.
	Input string
}

// String formats the command line as a shell-quoted program and arguments (for
// example, "ls -la 'my files'"), or returns Script verbatim for shell commands.
// Fake matchers and test assertions compare against this string.
func (c *Command) String() string {
	if c.Script != "" {
		return c.Script
	}

	words := make([]string, 1+len(c.Args))
	words[0] = quote(c.Program)
	for i, arg := range c.Args {
		words[i+1] = quote(arg)
	}

	return strings.Join(words, " ")
}

// quote returns word quoted for a POSIX shell when it holds anything
// beyond letters, digits, and @%+=:,./-_.
func quote(word string) string {
	if word == "" {
		return "''"
	}
	if !strings.ContainsFunc(word, unsafe) {
		return word
	}

	return "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'"
}

func unsafe(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@%+=:,./-_", r))
}
