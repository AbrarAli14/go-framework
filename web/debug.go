package web

import (
	"cmp"
	_ "embed"
	"errors"
	"html/template"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/internal/reason"
	"go.laravel.com/internal/version"
)

// The debug page is a port of Laravel Classic's exception renderer; see
// renderer/README.md.
var (
	//go:embed renderer/page.html
	debugHTML string
	//go:embed renderer/dist/styles.css
	debugUpstreamStyle string
	//go:embed renderer/page.css
	errorStyle string
	//go:embed renderer/dist/scripts.js
	debugScript string

	debugTemplate = template.Must(template.New("debug").Parse(debugHTML))
)

type debugPage struct {
	StatusTitle, Type, Location, Message, Version, Method, URL string
	Status                                                     int
	Sources                                                    []sourcePanel
	Causes                                                     []string
	Stack                                                      string
	Context                                                    []contextSection

	UpstreamStyle, Style template.CSS
	Script               template.JS
}

type sourcePanel struct {
	Title, Location, Language string
	Lines                     []sourceLine
}

type sourceLine struct {
	Number  int
	Text    string
	Current bool
}

type contextSection struct {
	Title string
	Rows  [][2]string
}

// debugErrorPage renders the debug mode page for a server error. caller is
// the PC that failed with err, or 0.
func (k *Kernel) debugErrorPage(r *Request, err error, detail *errorDetail, status int, message string, caller uintptr) string {
	page := debugPage{
		StatusTitle:   reason.Phrase(status),
		Type:          detail.kind,
		Message:       message,
		Version:       version.Version,
		Status:        status,
		Stack:         detail.stack,
		Method:        r.Method,
		URL:           r.FullURL(),
		Context:       requestContext(r),
		UpstreamStyle: template.CSS(debugUpstreamStyle),
		Style:         template.CSS(errorStyle),
		Script:        template.JS(debugScript),
	}

	base := k.config().App.BasePath
	type titled struct {
		title string
		frame runtime.Frame
	}
	frames := []titled{{"Caller location", frameOf(caller)}}
	if panicked, ok := errors.AsType[*PanicError](err); ok {
		at, application := panicFrames(panicked.pcs, base)
		frames = []titled{{"Panic location", at}}
		if application.PC != at.PC {
			frames = append(frames, titled{"Application frame", application})
		}
	}
	for _, f := range frames {
		if f.frame.File == "" {
			continue
		}
		location := relative(base, f.frame.File) + ":" + strconv.Itoa(f.frame.Line)
		page.Location = cmp.Or(page.Location, location)
		page.Sources = append(page.Sources, sourcePanel{Title: f.title, Location: location, Language: "go", Lines: excerpt(f.frame.File, f.frame.Line)})
	}
	if panel, ok := templatePanel(base, err); ok {
		page.Sources = append(page.Sources, panel)
	}

	// An error often wraps another with the same message, such as a
	// driver's or a template's.
	previous := err.Error()
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(cause) {
		if message := cause.Error(); message != previous {
			page.Causes = append(page.Causes, message)
			previous = message
		}
	}

	var html strings.Builder
	debugTemplate.Execute(&html, page)

	return html.String()
}

func frameOf(pc uintptr) runtime.Frame {
	if pc == 0 {
		return runtime.Frame{}
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()

	return frame
}

// panicFrames returns the frame that panicked, which is the first one outside
// the runtime after the runtime's panic function, and the first of those
// frames in the application's own code.
func panicFrames(pcs []uintptr, base string) (panicked, application runtime.Frame) {
	frames := runtime.CallersFrames(pcs)
	panicking := false
	for {
		frame, more := frames.Next()
		if panicking && !strings.HasPrefix(frame.Function, "runtime.") {
			if panicked.PC == 0 {
				panicked = frame
			}
			if inApplication(base, frame.File) {
				return panicked, frame
			}
		}
		panicking = panicking || frame.Function == "runtime.gopanic"
		if !more {
			return panicked, runtime.Frame{}
		}
	}
}

// applicationCaller returns the first of pcs in the application's own code,
// or the first of pcs when none is.
func (k *Kernel) applicationCaller(pcs []uintptr) uintptr {
	for _, pc := range pcs {
		if pc != 0 && inApplication(k.config().App.BasePath, frameOf(pc).File) {
			return pc
		}
	}

	return pcs[0]
}

// inApplication reports whether file is the application's own source: beneath
// its base path, outside vendor and the framework, except the framework's
// tests.
func inApplication(base, file string) bool {
	rel := relative(base, file)
	if rel == file || strings.HasPrefix(rel, "vendor"+string(filepath.Separator)) {
		return false
	}
	if strings.HasSuffix(file, "_test.go") {
		return true
	}

	// runtime.CallersFrames always reports forward slashes while frameworkDir uses
	// OS separators; filepath.Rel normalizes both.
	inFramework, err := filepath.Rel(frameworkDir, file)

	return err != nil || !filepath.IsLocal(inFramework)
}

// frameworkDir is the framework's source directory, the parent of this
// package's.
var frameworkDir = func() string {
	_, file, _, _ := runtime.Caller(0)

	return filepath.Dir(filepath.Dir(file))
}()

// relative returns file relative to the application's base path, or file
// when it's outside it.
func relative(base, file string) string {
	base, err := filepath.Abs(base)
	if err != nil {
		return file
	}
	if rel, err := filepath.Rel(base, file); err == nil && filepath.IsLocal(rel) {
		return rel
	}

	return file
}

// excerpt returns the lines of file around line, or nil when it can't be
// read.
func excerpt(file string, line int) []sourceLine {
	source, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(string(source), "\n"), "\n")
	if line < 1 || line > len(lines) {
		return nil
	}

	first := max(line-5, 1)
	last := min(first+16, len(lines))
	shown := make([]sourceLine, 0, last-first+1)
	for number := first; number <= last; number++ {
		shown = append(shown, sourceLine{Number: number, Text: lines[number-1], Current: number == line})
	}

	return shown
}

// templateLocation matches the view name and line at the start of a template
// error's message, such as "template: posts.show:12:5: executing ...".
var templateLocation = regexp.MustCompile(`template: ([\w.-]+):(\d+):`)

// templatePanel returns the source of the application's view that err failed
// in, when err is a template error.
func templatePanel(base string, err error) (sourcePanel, bool) {
	match := templateLocation.FindStringSubmatch(err.Error())
	if match == nil {
		return sourcePanel{}, false
	}
	file := filepath.Join("resources", "views", strings.ReplaceAll(match[1], ".", string(filepath.Separator))+".html")
	line, _ := strconv.Atoi(match[2])
	lines := excerpt(filepath.Join(base, file), line)
	if lines == nil {
		return sourcePanel{}, false
	}

	return sourcePanel{Title: "Template", Location: file + ":" + match[2], Language: "text", Lines: lines}, true
}

var routeParam = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)`)

// requestContext returns the request's headers, without its credentials, and
// its route.
func requestContext(r *Request) []contextSection {
	headers := contextSection{Title: "Headers"}
	for _, name := range slices.Sorted(maps.Keys(r.Header)) {
		if name != "Cookie" && name != "Authorization" {
			headers.Rows = append(headers.Rows, [2]string{name, strings.Join(r.Header[name], ", ")})
		}
	}
	if r.Host != "" {
		headers.Rows = slices.Insert(headers.Rows, 0, [2]string{"Host", r.Host})
	}
	context := []contextSection{headers}

	route := r.Route()
	if route.URI == "" {
		return context
	}
	context = append(context, contextSection{Title: "Routing", Rows: [][2]string{{"Handler", route.Handler}, {"URI", route.URI}}})
	var params contextSection
	for _, match := range routeParam.FindAllStringSubmatch(route.Domain+route.URI, -1) {
		params.Rows = append(params.Rows, [2]string{match[1], r.PathValue(match[1])})
	}
	if params.Rows != nil {
		params.Title = "Routing parameters"
		context = append(context, params)
	}

	return context
}
