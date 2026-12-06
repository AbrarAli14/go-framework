package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

// Env reads environment variables from the process environment, a .env file,
// or an explicit map in tests.
//
// When a variable holds an invalid value, the read returns its fallback and
// records the error instead of failing immediately. Call [Env.Err] at startup
// to report every configuration problem at once:
//
//	env := config.NewEnv(map[string]string{"SESSION_LIFETIME": "60", "APP_DEBUG": "maybe"})
//
//	env.Int("SESSION_LIFETIME", 120) // 60
//	env.Bool("APP_DEBUG", false)     // false
//	env.Err()                        // config: APP_DEBUG is set to "maybe", ...
//
// An empty value, or one set to null, (null), empty, or (empty), counts as
// unset.
type Env struct {
	vars   map[string]string
	dotenv map[string]string

	problems []error
	reported map[string]bool
}

// NewEnv returns an [Env] populated only from vars, intended for tests.
func NewEnv(vars map[string]string) *Env {
	return &Env{vars: vars}
}

// ReadEnv loads the process environment and any variables from the .env file
// in dir. Process environment variables take precedence over .env, and a
// missing .env file is ignored. If .env exists but cannot be read or parsed,
// [Env.Err] reports the error.
func ReadEnv(dir string) *Env {
	return readEnvFiles(dir, ".env")
}

// ReadTestingEnv loads the process environment and any variables from
// .env.testing in dir when it exists, or from .env otherwise. Process
// environment variables take precedence over the file, and missing files are
// ignored. If the chosen file exists but cannot be read or parsed, [Env.Err]
// reports the error.
func ReadTestingEnv(dir string) *Env {
	return readEnvFiles(dir, ".env.testing", ".env")
}

func readEnvFiles(dir string, files ...string) *Env {
	env := &Env{vars: map[string]string{}}

	for _, name := range files {
		path := filepath.Join(dir, name)
		dotenv, err := godotenv.Read(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			env.record(name, fmt.Errorf("config: %s: %w", path, err))
		} else {
			env.dotenv = dotenv
			maps.Copy(env.vars, dotenv)
		}

		break
	}

	for _, pair := range os.Environ() {
		if name, value, ok := strings.Cut(pair, "="); ok {
			env.vars[name] = value
		}
	}

	return env
}

// With returns a copy of e with vars overlaid on top, replacing any existing
// variables with the same names.
func (e *Env) With(vars map[string]string) *Env {
	if e == nil {
		return NewEnv(maps.Clone(vars))
	}

	merged := make(map[string]string, len(e.vars)+len(vars))
	maps.Copy(merged, e.vars)
	maps.Copy(merged, vars)

	return &Env{
		vars:     merged,
		dotenv:   maps.Clone(e.dotenv),
		problems: slices.Clone(e.problems),
		reported: maps.Clone(e.reported),
	}
}

// Root returns the application's root directory, where Laravel looks for .env.
// It walks upward from the working directory until it finds go.mod so a
// process started in a subdirectory still locates the project root. When no
// go.mod is found, Root returns the working directory.
func Root() string {
	working, err := os.Getwd()
	if err != nil {
		return "."
	}

	for dir := working; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		if dir == filepath.Dir(dir) {
			return working
		}
	}
}

// Export copies variables loaded from .env into the process environment so
// libraries that call [os.Getenv] directly can read them. It leaves variables
// already present in the process environment unchanged, and returns an error
// if [os.Setenv] fails.
func (e *Env) Export() error {
	for name, value := range e.dotenv {
		if _, set := os.LookupEnv(name); set {
			continue
		}
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}

	return nil
}

// Lookup returns the trimmed, unquoted value of name and whether it is set.
func (e *Env) Lookup(name string) (string, bool) {
	value := unquote(strings.TrimSpace(e.vars[name]))
	if isBlank(value) {
		return "", false
	}

	return value, true
}

// String returns the value of name, or fallback when name is unset.
func (e *Env) String(name, fallback string) string {
	if value, ok := e.Lookup(name); ok {
		return value
	}

	return fallback
}

// Require returns the value of name. When name is unset, Require returns an
// empty string and records an error on e so [Env.Err] reports it at startup.
func (e *Env) Require(name string) string {
	if value, ok := e.Lookup(name); ok {
		return value
	}
	e.record(name, fmt.Errorf("config: %s is required", name))

	return ""
}

// Bool parses name as a boolean, returning fallback when name is unset or
// invalid. It accepts true, 1, on, yes, and (true) for true, and false, 0,
// off, no, and (false) for false, in any letter case.
func (e *Env) Bool(name string, fallback bool) bool {
	return e.Value(name, fallback, parseBool)
}

// Int parses name as a base-10 integer, returning fallback when name is unset
// or invalid.
func (e *Env) Int(name string, fallback int) int {
	return e.Value(name, fallback, func(value string) (int, error) {
		n, err := strconv.Atoi(value)
		if err != nil {
			return 0, errors.New("isn't a whole number")
		}

		return n, nil
	})
}

// List splits name on commas, trims whitespace from each element, and drops
// empty items.
func (e *Env) List(name string) []string {
	value, _ := e.Lookup(name)

	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}

	return items
}

// Value parses name with parse, returning fallback when name is unset or when
// parse returns an error. On a parse error, e records the failure so
// [Env.Err] reports it; the error text should complete the phrase
// `NAME is set to "value", which ...`:
//
//	level := env.Value("COMPRESSION", gzip.DefaultCompression, func(value string) (int, error) {
//		if level, err := strconv.Atoi(value); err == nil && level <= gzip.BestCompression {
//			return level, nil
//		}
//
//		return 0, errors.New("isn't a compression level from 0 to 9")
//	})
func (e *Env) Value[T any](name string, fallback T, parse func(string) (T, error)) T {
	raw, ok := e.Lookup(name)
	if !ok {
		return fallback
	}

	value, err := parse(raw)
	if err != nil {
		e.record(name, fmt.Errorf("config: %s is set to %q, which %w", name, raw, err))

		return fallback
	}

	return value
}

// Err returns all recorded configuration errors joined with [errors.Join], or
// nil when every read succeeded.
func (e *Env) Err() error {
	return errors.Join(e.problems...)
}

// record keeps the first problem for each variable, since a variable may be
// read more than once.
func (e *Env) record(name string, problem error) {
	if e.reported[name] {
		return
	}
	if e.reported == nil {
		e.reported = map[string]bool{}
	}
	e.reported[name] = true
	e.problems = append(e.problems, problem)
}

func parseBool(value string) (bool, error) {
	switch strings.ToLower(value) {
	case "true", "1", "on", "yes", "(true)":
		return true, nil
	case "false", "0", "off", "no", "(false)":
		return false, nil
	}

	return false, errors.New("isn't true or false")
}

func isBlank(value string) bool {
	switch strings.ToLower(value) {
	case "", "null", "(null)", "empty", "(empty)":
		return true
	}

	return false
}

// unquote removes the quotes that some tools, such as Docker's env files,
// leave around a value.
func unquote(value string) string {
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}

	return value
}
