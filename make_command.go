package laravel

import (
	"context"
	"errors"
	"fmt"
	"go/format"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.laravel.com/console"
	"go.laravel.com/str"
)

var (
	commandNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(?:[:_-][A-Za-z0-9]+)*$`)
	commandTypePattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
)

// commandsDir is where make:command writes commands, relative to the
// application's base path.
const commandsDir = "commands"

type makeCommandCommand struct{ app *App }

func (*makeCommandCommand) Name() string        { return "make:command" }
func (*makeCommandCommand) Description() string { return "Create a command" }

func (*makeCommandCommand) Arguments() []Argument {
	return []Argument{{
		Name:        "NAME",
		Description: "The command's type, such as PrunePosts, or its name, such as posts:prune",
		Required:    true,
	}}
}

// Run writes a command to the commands directory and adds it to the All
// list in its commands.go.
func (m *makeCommandCommand) Run(_ context.Context, c *console.Console) error {
	name := c.Args[0]
	typeName, commandName, ok := commandNames(name)
	if !ok || !commandTypePattern.MatchString(typeName) || token.IsKeyword(typeName) {
		return fmt.Errorf("command name `%s` needs to start with a letter and have only letters, digits, colons, dashes, and underscores", name)
	}

	file := str.Snake(typeName)
	if strings.HasSuffix(file, "_test") {
		return fmt.Errorf("command name `%s` can't end in `test`, since Go builds a file whose name ends in `_test.go` only for tests", name)
	}

	dir := filepath.Join(m.app.Config().App.BasePath, commandsDir)
	display := func(file string) string { return filepath.ToSlash(filepath.Join(commandsDir, file)) }
	list, err := addToAll(filepath.Join(dir, "commands.go"), display("commands.go"), "&"+typeName+"{},", commandsFile)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	err = createFile(filepath.Join(dir, file+".go"), commandStub(list.pkg, typeName, commandName))
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("a command already exists in `%s`", display(file+".go"))
	}
	if err != nil {
		return err
	}
	if err := os.WriteFile(list.path, list.contents, 0o644); err != nil {
		return err
	}

	c.Success("Command created at `" + display(file+".go") + "`.")
	if list.created {
		c.Info("Register your commands with `Commands: commands.All` in `bootstrap/app.go`.")
	}

	return nil
}

// createFile writes data to a new file at path. Its error matches
// [fs.ErrExist] when there's a file at path already.
func createFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(data)

	return errors.Join(err, file.Close())
}

// commandNames returns a command's type name and its name on the command
// line: PrunePosts and posts:prune are PrunePosts and prune-posts or
// posts:prune.
func commandNames(name string) (typeName, commandName string, ok bool) {
	name = strings.TrimSpace(name)
	if !commandNamePattern.MatchString(name) {
		return "", "", false
	}
	if strings.ContainsAny(name, ":-_") {
		// posts:prune is the PrunePosts command, as Laravel names its own,
		// such as cache:clear for clearing the cache.
		group, action, _ := strings.Cut(name, ":")
		for _, word := range slices.Concat(strings.FieldsFunc(action, isSeparator), strings.FieldsFunc(group, isSeparator)) {
			typeName += strings.ToUpper(word[:1]) + word[1:]
		}

		return typeName, strings.ToLower(name), true
	}

	typeName = strings.ToUpper(name[:1]) + name[1:]

	return typeName, str.Kebab(typeName), true
}

func isSeparator(r rune) bool {
	return r == ':' || r == '-' || r == '_'
}

// commandsFile is a new commands.go, with %s for its first entry.
const commandsFile = `package commands

import laravel "go.laravel.com"

var All = []laravel.Command{
	%s
}
`

// commandStub returns a new command's source.
func commandStub(pkg, typeName, commandName string) []byte {
	source := fmt.Sprintf(`package %s

import (
	"context"
	"flag"

	"go.laravel.com/console"
)

type %[2]s struct {
	force bool
}

func (*%[2]s) Name() string        { return %[3]q }
func (*%[2]s) Description() string { return "Describe the command" }

func (cmd *%[2]s) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&cmd.force, "force", false, "Describe the option")
}

func (cmd *%[2]s) Run(ctx context.Context, c *console.Console) error {
	c.Success("Done.")

	return nil
}
`, pkg, typeName, commandName)

	formatted, err := format.Source([]byte(source))
	if err != nil {
		panic("laravel: the command stub doesn't parse: " + err.Error())
	}

	return formatted
}
