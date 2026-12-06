// Package viewset parses an application's views, which are html/template
// files, with the views of the framework and its packages, and renders them
// by name.
//
// A view is a file, named by its path without the extension and with dots
// for slashes, as in posts.show for posts/show.html. A namespace's views are
// named with the namespace first, as in mail::button, and an application
// replaces one with its own file in vendor/<namespace>/, such as
// vendor/mail/button.html.
//
// Each view renders from a set of its own: the files it includes, by
// {{template}} or by a name it passes to a function, and the files those
// include, with the view's own {{define}} blocks parsed last. So the blocks
// that a view defines to fill its layout's never leak into another view.
package viewset

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"text/template/parse"
	"time"

	texttemplate "text/template"

	"go.laravel.com/internal/viewrequest"
)

// Options are the views a set renders and the functions they call.
type Options struct {
	// Namespaces are the views of the framework and its packages, by
	// namespace, such as mail.
	Namespaces map[string]fs.FS
	// App is the application's views. Nil means it has none.
	App fs.FS
	// Reload reads App again when its files change, for development.
	Reload bool
	// Helpers returns a new map of the framework's view functions, bound to
	// ctx. Each pooled template binds them once, to a
	// [viewrequest.Scope] that stands for whichever render holds the
	// template, so they must read the render's context through
	// [viewrequest.Current] each time they're called.
	Helpers func(ctx context.Context) template.FuncMap
	// Funcs returns a new map of the other functions that views call,
	// bound to ctx, the context of each render, and replacing helpers of
	// the same name. It's called for every render, since its functions
	// may keep ctx past the render. Nil means there are none.
	//
	// Helpers and Funcs are also called with no render in progress, to
	// learn the functions' names.
	Funcs func(ctx context.Context) template.FuncMap
}

// A Set renders views by name.
type Set struct {
	options Options
	mu      sync.Mutex
	current atomic.Pointer[compiled]
}

// New parses the views, and fails on a file that doesn't parse, or that
// replaces a namespace's view that doesn't exist.
func New(options Options) (*Set, error) {
	s := &Set{options: options}
	if options.Reload {
		// During development, a view that doesn't parse fails the pages
		// that render it, until it's fixed.
		return s, nil
	}

	c := s.compile()
	if c.err != nil {
		return nil, c.err
	}
	s.current.Store(c)

	return s, nil
}

// Has reports whether there's an HTML view named name.
func (s *Set) Has(name string) bool {
	c, err := s.load()

	return err == nil && c.html[name] != nil
}

// Render renders the HTML view named name with data. Given fragments, it
// renders only those of the view's {{define}} blocks, in order, and skips a
// name the view doesn't define.
func (s *Set) Render(ctx context.Context, w io.Writer, name string, data any, fragments ...string) error {
	c, err := s.load()
	if err != nil {
		return err
	}
	v, err := c.view(name)
	if err != nil {
		return err
	}

	pooled := s.clone(v)
	pooled.scope.Set(ctx)
	defer func() {
		// A helper called after its render ends finds no context.
		pooled.scope.Context = nil
		v.pool.Put(pooled)
	}()
	t := pooled.t
	if s.options.Funcs != nil {
		if funcs := s.options.Funcs(ctx); len(funcs) > 0 {
			t.Funcs(funcs)
		}
	}
	if len(fragments) == 0 {
		return t.ExecuteTemplate(w, name, data)
	}
	for _, fragment := range fragments {
		if t.Lookup(fragment) == nil {
			continue
		}
		if err := t.ExecuteTemplate(w, fragment, data); err != nil {
			return err
		}
	}

	return nil
}

// RenderText renders the text view named name with data, with text/template,
// which escapes nothing.
func (s *Set) RenderText(ctx context.Context, w io.Writer, name string, data any) error {
	c, err := s.load()
	if err != nil {
		return err
	}
	if c.text[name] == nil {
		return missingView("text ", name, ".txt")
	}

	t := texttemplate.New(name)
	funcs := texttemplate.FuncMap(s.funcs(ctx))
	funcs["render"] = func(name string, data any) (string, error) {
		var text strings.Builder
		err := t.ExecuteTemplate(&text, name, data)

		return text.String(), err
	}
	t.Funcs(funcs)
	for _, f := range c.text.closure(name) {
		for _, tree := range f.ordered() {
			if _, err := t.AddParseTree(tree.Name, tree); err != nil {
				return err
			}
		}
	}

	return t.ExecuteTemplate(w, name, data)
}

func (s *Set) funcs(ctx context.Context) template.FuncMap {
	funcs := s.helpers(ctx)
	if s.options.Funcs != nil {
		maps.Copy(funcs, s.options.Funcs(ctx))
	}

	return funcs
}

func (s *Set) helpers(ctx context.Context) template.FuncMap {
	funcs := template.FuncMap{}
	if s.options.Helpers != nil {
		funcs = s.options.Helpers(ctx)
	}
	if _, ok := funcs["dict"]; !ok {
		funcs["dict"] = dict
	}

	return funcs
}

// load returns the parsed views, parsing the application's again first when
// they've changed during development.
func (s *Set) load() (*compiled, error) {
	c := s.current.Load()
	if !s.options.Reload {
		return c, nil
	}
	stamp := fingerprint(s.options.App)
	if c != nil && stamp == c.stamp {
		return c, c.err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.current.Load(); c != nil && c.stamp == stamp {
		return c, c.err
	}
	c = s.compile()
	c.stamp = stamp
	s.current.Store(c)

	return c, c.err
}

// fingerprint describes the files of fsys, so a change to one changes it.
func fingerprint(fsys fs.FS) string {
	if fsys == nil {
		return ""
	}
	var stamp strings.Builder
	_ = fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			fmt.Fprintf(&stamp, "%s %d %s\n", name, info.Size(), info.ModTime().Format(time.RFC3339Nano))
		}

		return nil
	})

	return stamp.String()
}

// compiled is every view, parsed, or the error that kept them from
// parsing.
type compiled struct {
	html, text library
	views      sync.Map
	stamp      string
	err        error
}

// A library is the parsed files of one kind, HTML or text, by name.
type library map[string]*file

// A file is one view's parse trees: its own, named after it, and its
// {{define}} blocks.
type file struct {
	name  string
	trees map[string]*parse.Tree
	refs  []string
}

// ordered returns the file's blocks, then its own tree, in a fixed order.
func (f *file) ordered() []*parse.Tree {
	var trees []*parse.Tree
	for _, name := range slices.Sorted(maps.Keys(f.trees)) {
		if name != f.name {
			trees = append(trees, f.trees[name])
		}
	}
	if tree := f.trees[f.name]; tree != nil {
		trees = append(trees, tree)
	}

	return trees
}

func (s *Set) compile() *compiled {
	sources, err := s.sources()
	if err != nil {
		return &compiled{err: err}
	}

	stubs := texttemplate.FuncMap(s.funcs(context.Background()))
	stubs["render"] = func(string, any) (template.HTML, error) { return "", nil }
	c := &compiled{html: library{}, text: library{}}
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(sources)) {
		src := sources[id]
		lib := c.html
		if src.ext == ".txt" {
			lib = c.text
		}
		trees, err := parseTrees(src, stubs)
		if err != nil {
			errs = append(errs, fmt.Errorf("view: %s doesn't parse: %w", src.path, err))
			continue
		}
		f := &file{name: src.name, trees: trees}
		for _, tree := range f.ordered() {
			f.refs = append(f.refs, references(tree.Root)...)
		}
		lib[src.name] = f
	}
	if err := errors.Join(errs...); err != nil {
		return &compiled{err: err}
	}

	return c
}

// sources reads every view's file, by name and extension: the namespaces',
// then the application's, whose files in vendor/<namespace>/ replace the
// namespace's.
func (s *Set) sources() (map[string]source, error) {
	sources := map[string]source{}
	var errs []error
	for _, namespace := range slices.Sorted(maps.Keys(s.options.Namespaces)) {
		errs = append(errs, collect(s.options.Namespaces[namespace], namespace+"::", sources))
	}
	app := map[string]source{}
	if s.options.App != nil {
		errs = append(errs, collect(s.options.App, "", app))
	}
	for _, id := range slices.Sorted(maps.Keys(app)) {
		src := app[id]
		rest, vendored := strings.CutPrefix(src.name, "vendor.")
		namespace, view, ok := strings.Cut(rest, ".")
		if !vendored || !ok {
			sources[id] = src
			continue
		}
		replaced := namespace + "::" + view
		if _, exists := sources[replaced+src.ext]; !exists {
			errs = append(errs, fmt.Errorf("view: %s replaces %s, which isn't a view of the %s namespace", src.path, replaced, namespace))
			continue
		}
		src.name = replaced
		sources[replaced+src.ext] = src
	}

	return sources, errors.Join(errs...)
}

type source struct {
	name, ext, path string
	text            string
}

// collect reads the .html and .txt files of fsys into sources, named with
// prefix and their paths without extensions, with dots for slashes. It
// fails when two files have one name, such as a/b.c.html and a/b/c.html.
func collect(fsys fs.FS, prefix string, sources map[string]source) error {
	return fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		ext := path.Ext(name)
		if entry.IsDir() || ext != ".html" && ext != ".txt" {
			return nil
		}
		text, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		view := strings.ReplaceAll(strings.TrimSuffix(name, ext), "/", ".")
		src := source{name: prefix + view, ext: ext, path: cmp.Or(prefix, "resources/views/") + name, text: string(text)}
		if other, exists := sources[src.name+ext]; exists {
			return fmt.Errorf("view: %s and %s are both named %s: rename one of them", other.path, src.path, src.name)
		}
		sources[src.name+ext] = src

		return nil
	})
}

// parseTrees parses a view's file into its parse trees, by name. HTML views
// parse as text/template does too: html/template escapes a tree only when
// it executes.
func parseTrees(src source, funcs texttemplate.FuncMap) (map[string]*parse.Tree, error) {
	t, err := texttemplate.New(src.name).Funcs(funcs).Parse(src.text)
	if err != nil {
		return nil, err
	}
	trees := map[string]*parse.Tree{}
	for _, x := range t.Templates() {
		if x.Tree != nil {
			trees[x.Name()] = x.Tree
		}
	}

	return trees, nil
}

// references returns the names that a tree may include: those of the
// templates it calls, and those it gives render. Other strings, such as a
// route's name, aren't references, even when a view has the same name.
func references(node parse.Node) []string {
	var names []string
	var walk func(node parse.Node)
	walk = func(node parse.Node) {
		switch n := node.(type) {
		case *parse.ListNode:
			if n != nil {
				for _, child := range n.Nodes {
					walk(child)
				}
			}
		case *parse.ActionNode:
			walk(n.Pipe)
		case *parse.PipeNode:
			if n != nil {
				for _, cmd := range n.Cmds {
					walk(cmd)
				}
			}
		case *parse.CommandNode:
			if len(n.Args) > 1 {
				if fn, ok := n.Args[0].(*parse.IdentifierNode); ok && fn.Ident == "render" {
					if name, ok := n.Args[1].(*parse.StringNode); ok {
						names = append(names, name.Text)
					}
				}
			}
			for _, arg := range n.Args {
				walk(arg)
			}
		case *parse.ChainNode:
			walk(n.Node)
		case *parse.IfNode:
			walk(&n.BranchNode)
		case *parse.RangeNode:
			walk(&n.BranchNode)
		case *parse.WithNode:
			walk(&n.BranchNode)
		case *parse.BranchNode:
			walk(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
		case *parse.TemplateNode:
			names = append(names, n.Name)
			walk(n.Pipe)
		}
	}
	walk(node)

	return names
}

// closure returns the files that the view named name includes, directly or
// through other files, with each referenced file before the file that
// includes it so nested layouts override their parent's blocks. A name
// resolves only to the file it names, so a block that a view doesn't define
// fails rather than borrowing another view's.
func (l library) closure(name string) []*file {
	seen := map[string]bool{}
	var files []*file
	var visit func(name string)
	visit = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		f := l[name]
		for _, ref := range f.refs {
			if l[ref] != nil {
				visit(ref)
			}
		}
		files = append(files, f)
	}
	visit(name)

	return files
}

// A view is one HTML view's set, parsed and never executed, which renders
// clone and then reuse.
type view struct {
	pristine *template.Template
	pool     sync.Pool
}

// A clone is a view's set ready to execute, with the framework's helpers
// bound once to its scope, which each render points at its own context.
type clone struct {
	t     *template.Template
	scope *viewrequest.Scope
}

func (c *compiled) view(name string) (*view, error) {
	if v, ok := c.views.Load(name); ok {
		return v.(*view), nil
	}
	if c.html[name] == nil {
		return nil, missingView("", name, ".html")
	}

	pristine := template.New(name)
	for _, f := range c.html.closure(name) {
		for _, tree := range f.ordered() {
			if _, err := pristine.AddParseTree(tree.Name, tree.Copy()); err != nil {
				return nil, err
			}
		}
	}
	v, _ := c.views.LoadOrStore(name, &view{pristine: pristine})

	return v.(*view), nil
}

func (s *Set) clone(v *view) *clone {
	if c, ok := v.pool.Get().(*clone); ok {
		return c
	}

	// The pristine set is never executed, so it always clones.
	t, _ := v.pristine.Clone()
	c := &clone{t: t, scope: &viewrequest.Scope{}}
	funcs := s.helpers(c.scope)
	funcs["render"] = func(name string, data any) (template.HTML, error) {
		var html strings.Builder
		err := t.ExecuteTemplate(&html, name, data)

		return template.HTML(html.String()), err
	}
	t.Funcs(funcs)

	return c
}

func missingView(kind, name, ext string) error {
	if namespace, _, ok := strings.Cut(name, "::"); ok {
		return fmt.Errorf("view: there's no %sview named %s: check the views registered for the %s namespace", kind, name, namespace)
	}

	return fmt.Errorf("view: there's no %sview named %s: add resources/views/%s%s", kind, name, strings.ReplaceAll(name, ".", "/"), ext)
}

// dict returns a map of the names and values given in pairs, for a
// component that takes more than one value.
func dict(pairs ...any) (map[string]any, error) {
	if len(pairs)%2 != 0 {
		return nil, fmt.Errorf("dict takes names and values in pairs, but has %d arguments", len(pairs))
	}
	values := make(map[string]any, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		name, ok := pairs[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict's argument %d is a name, so it must be a string, not %T", i+1, pairs[i])
		}
		values[name] = pairs[i+1]
	}

	return values, nil
}
