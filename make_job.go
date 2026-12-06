package laravel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/console"
	"go.laravel.com/str"
)

// jobsDir is where make:job writes jobs, relative to the application's base
// path.
const jobsDir = "jobs"

type makeJobCommand struct{ app *App }

func (*makeJobCommand) Name() string        { return "make:job" }
func (*makeJobCommand) Description() string { return "Create a queued job" }

func (*makeJobCommand) Arguments() []Argument {
	return []Argument{{
		Name:        "NAME",
		Description: "The job's type, such as ProcessPodcast, or orders.Fulfill for a job in the orders package",
		Required:    true,
	}}
}

func (m *makeJobCommand) Run(_ context.Context, c *console.Console) error {
	return m.app.makeJob(c, c.Args[0])
}

// makeJob writes a job to the jobs directory, or to the package that name
// starts with, as in orders.Fulfill, and adds it to the All list in
// jobs/jobs.go.
func (a *App) makeJob(c *console.Console, name string) error {
	pkgDir, typeName, file, err := parseJobName(name)
	if err != nil {
		return err
	}

	base := a.Config().App.BasePath
	listDir := filepath.Join(base, jobsDir)
	display := func(dir, file string) string { return filepath.ToSlash(filepath.Join(dir, file)) }

	// A job in another package is listed by its package's name, and
	// jobs.go imports the package.
	pkg, entry, importPath := "", typeName+"{},", ""
	if pkgDir != jobsDir {
		module, err := modulePath(base)
		if err != nil {
			return err
		}
		pkg = packageName(filepath.Join(base, pkgDir))
		entry, importPath = pkg+"."+entry, module+"/"+pkgDir
	}
	list, err := addToAll(filepath.Join(listDir, "jobs.go"), display(jobsDir, "jobs.go"), entry, jobsFile)
	if err != nil {
		return err
	}
	if importPath != "" {
		if list.contents, err = addImport(list.contents, importPath); err != nil {
			return fmt.Errorf("`%s` can't import `%s`: %w", display(jobsDir, "jobs.go"), importPath, err)
		}
	} else {
		pkg = list.pkg
	}

	dir := filepath.Join(base, pkgDir)
	if err := errors.Join(os.MkdirAll(dir, 0o755), os.MkdirAll(listDir, 0o755)); err != nil {
		return err
	}
	err = createFile(filepath.Join(dir, file+".go"), jobStub(pkg, typeName))
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("a job already exists in `%s`", display(pkgDir, file+".go"))
	}
	if err != nil {
		return err
	}
	if err := os.WriteFile(list.path, list.contents, 0o644); err != nil {
		return err
	}

	c.Success("Job created at `" + display(pkgDir, file+".go") + "`.")
	if list.created {
		c.Info("Register your jobs with `Jobs: jobs.All` in `bootstrap/app.go`.")
	}

	return nil
}

var (
	jobPackagePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(/[a-z][a-z0-9_]*)*$`)
	jobTypePattern    = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
)

// parseJobName reads make:job's NAME as the job's package directory, its
// type, and its file's name without .go.
func parseJobName(name string) (pkgDir, typeName, file string, err error) {
	pkgDir, typeName = jobsDir, strings.TrimSpace(name)
	if before, after, ok := strings.Cut(typeName, "."); ok {
		pkgDir, typeName = before, after
		if !jobPackagePattern.MatchString(pkgDir) || token.IsKeyword(filepath.Base(pkgDir)) {
			return "", "", "", fmt.Errorf("package `%s` needs a lowercase path, such as `orders`", before)
		}
	}
	typeName = str.UpperFirst(typeName)
	if strings.ContainsAny(typeName, "-_ ") {
		typeName = str.Studly(typeName)
	}
	if !jobTypePattern.MatchString(typeName) || token.IsKeyword(typeName) {
		return "", "", "", fmt.Errorf("job name `%s` needs to start with a letter and have only letters, digits, dashes, and underscores", name)
	}
	file = str.Snake(typeName)
	if strings.HasSuffix(file, "_test") {
		return "", "", "", fmt.Errorf("job name `%s` can't end in `test`, since Go builds a file whose name ends in `_test.go` only for tests", name)
	}

	return pkgDir, typeName, file, nil
}

// jobsFile is a new jobs.go, with %s for its first entry.
const jobsFile = `// Package jobs holds the application's queued jobs.
package jobs

// All are the application's job types. The queue runs only the types it
// lists.
var All = []any{
	%s
}
`

// jobStub returns a new job's source.
func jobStub(pkg, typeName string) []byte {
	source := fmt.Sprintf(`package %s

import "context"

type %[2]s struct {
}

func (j %[2]s) Handle(ctx context.Context) error {
	return nil
}
`, pkg, typeName)

	formatted, err := format.Source([]byte(source))
	if err != nil {
		panic("laravel: the job stub doesn't parse: " + err.Error())
	}

	return formatted
}

// packageName returns the name that the Go files in dir declare for their
// package, or else the directory's own name.
func packageName(dir string) string {
	files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		if parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.PackageClauseOnly); err == nil {
			return parsed.Name.Name
		}
	}

	return filepath.Base(dir)
}

// addImport returns source with path imported, unless it imports path
// already.
func addImport(source []byte, path string) ([]byte, error) {
	parsed, err := parser.ParseFile(token.NewFileSet(), "", source, parser.ImportsOnly)
	if err != nil {
		return nil, err
	}
	quoted := strconv.Quote(path)
	for _, spec := range parsed.Imports {
		if spec.Path.Value == quoted {
			return source, nil
		}
	}

	offset := func(pos token.Pos) int { return int(pos - parsed.FileStart) }
	var decl *ast.GenDecl
	if len(parsed.Decls) > 0 {
		decl, _ = parsed.Decls[0].(*ast.GenDecl)
	}
	var edited []byte
	switch {
	case decl == nil || decl.Tok != token.IMPORT:
		at := offset(parsed.Name.End())
		edited = slices.Concat(source[:at], []byte("\n\nimport "+quoted+"\n"), source[at:])
	case decl.Lparen.IsValid():
		at := offset(decl.Rparen)
		edited = slices.Concat(source[:at], []byte("\t"+quoted+"\n"), source[at:])
	default:
		spec := source[offset(decl.Specs[0].Pos()):offset(decl.Specs[0].End())]
		edited = slices.Concat(source[:offset(decl.Pos())], []byte("import (\n\t"+string(spec)+"\n\t"+quoted+"\n)"), source[offset(decl.End()):])
	}

	return format.Source(edited)
}

// modulePath returns the module path that the go.mod in dir declares, such
// as app.
func modulePath(dir string) (string, error) {
	file, err := os.Open(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("the application's `go.mod` can't be read: %w", err)
	}
	defer file.Close()

	lines := bufio.NewScanner(file)
	for lines.Scan() {
		if path, ok := strings.CutPrefix(strings.TrimSpace(lines.Text()), "module "); ok {
			return strings.Trim(strings.TrimSpace(path), `"`), nil
		}
	}

	return "", errors.New("the application's `go.mod` declares no module")
}
