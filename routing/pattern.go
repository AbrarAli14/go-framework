package routing

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"go.laravel.com/internal/routepattern"
	"go.laravel.com/web"
)

// expand returns the [http.ServeMux] paths a route's URI stands for, and
// its parameters' names. A URI with optional parameters is one path for
// each form: /posts/{post?} is /posts/{post} and /posts.
func expand(uri string) (paths, params []string, err error) {
	if strings.ContainsAny(uri, " \t") {
		return nil, nil, errors.New("a route's path can't contain spaces")
	}
	if uri == "/" {
		return []string{"/{$}"}, nil, nil
	}

	segments := strings.Split(strings.TrimPrefix(uri, "/"), "/")
	required := len(segments)
	for i, segment := range segments {
		name, _, kind, err := routepattern.Parse(segment)
		if err != nil {
			return nil, nil, err
		}

		switch kind {
		case routepattern.Parameter, routepattern.Optional:
			segments[i] = "{" + name + "}"
		case routepattern.Wildcard:
			segments[i] = "{" + name + "...}"
		}

		switch {
		case kind == routepattern.Optional:
			required = min(required, i)
		case required < len(segments):
			return nil, nil, fmt.Errorf("only the last parameters of a path may be optional, and %q follows one", segment)
		case kind == routepattern.Wildcard && i < len(segments)-1:
			return nil, nil, fmt.Errorf("%q matches the rest of the path, so it must come last", segment)
		}

		if kind != routepattern.Literal {
			if slices.Contains(params, name) {
				return nil, nil, fmt.Errorf("the parameter %q appears twice", name)
			}
			params = append(params, name)
		}
	}

	for n := len(segments); n >= max(required, 1); n-- {
		paths = append(paths, "/"+strings.Join(segments[:n], "/"))
	}
	if required == 0 {
		paths = append(paths, "/{$}")
	}

	return paths, params, nil
}

// fields returns the field each parameter of uri names after a colon, as
// slug in {post:slug}, or nil when none does.
func fields(uri string) map[string]string {
	var named map[string]string
	for segment := range strings.SplitSeq(uri, "/") {
		if name, field, _, err := routepattern.Parse(segment); err == nil && field != "" {
			if named == nil {
				named = map[string]string{}
			}
			named[name] = field
		}
	}

	return named
}

// A domain is a host pattern, such as {account}.example.com.
type domain struct {
	labels []label
	params []string
}

// A label is one of a domain's labels: a lowercase host label, or the name
// of a parameter.
type label struct {
	text  string
	param bool
}

func parseDomain(pattern string) (*domain, error) {
	parsed := &domain{}
	for _, text := range strings.Split(pattern, ".") {
		if name, ok := strings.CutPrefix(text, "{"); ok && strings.HasSuffix(name, "}") {
			name = strings.TrimSuffix(name, "}")
			if !routepattern.IsName(name) {
				return nil, fmt.Errorf("%q isn't a domain parameter: write {name}", text)
			}
			parsed.labels = append(parsed.labels, label{text: name, param: true})
			parsed.params = append(parsed.params, name)
			continue
		}

		if !routepattern.IsHostLabel(text) {
			return nil, fmt.Errorf("the domain %q must be host labels or {parameters}, without a scheme or a port", pattern)
		}
		parsed.labels = append(parsed.labels, label{text: strings.ToLower(text)})
	}

	return parsed, nil
}

// match reports whether host fits the pattern, and returns its parameters
// as name and value pairs.
func (d *domain) match(host string) (params []string, ok bool) {
	labels := strings.Split(strings.ToLower(host), ".")
	if len(labels) != len(d.labels) {
		return nil, false
	}

	for i, label := range d.labels {
		switch {
		case label.param && routepattern.IsHostLabel(labels[i]):
			params = append(params, label.text, labels[i])
		case label.param || label.text != labels[i]:
			return nil, false
		}
	}

	return params, true
}

var placeholder = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)(?::[A-Za-z_][A-Za-z0-9_]*)?(\?|\.\.\.)?\}`)

// destination fills a redirect's destination with the request's parameters.
// An optional parameter the request left out takes its segment's slash with
// it, so /old/{page?} to /posts/{page?} sends /old to /posts.
func destination(to string, r *web.Request) string {
	var filled strings.Builder
	end := 0
	for _, match := range placeholder.FindAllStringSubmatchIndex(to, -1) {
		before := to[end:match[0]]
		name, suffix := to[match[2]:match[3]], ""
		if match[4] >= 0 {
			suffix = to[match[4]:match[5]]
		}
		end = match[1]

		value := r.PathValue(name)
		endsSegment := end == len(to) || strings.ContainsRune("/?#", rune(to[end]))
		if value == "" && suffix == "?" && endsSegment {
			before = strings.TrimSuffix(before, "/")
		}
		filled.WriteString(before)

		if suffix != "..." {
			filled.WriteString(url.PathEscape(value))
			continue
		}
		// A leading slash in a wildcard came from an encoded %2F; keeping it
		// escaped stops "/{slug...}" from becoming a protocol-relative redirect.
		leading := len(value) - len(strings.TrimLeft(value, "/"))
		filled.WriteString(strings.Repeat("%2F", leading))
		if rest := value[leading:]; rest != "" {
			segments := strings.Split(rest, "/")
			for i, segment := range segments {
				segments[i] = url.PathEscape(segment)
			}
			filled.WriteString(strings.Join(segments, "/"))
		}
	}
	filled.WriteString(to[end:])

	if location := filled.String(); location != "" && location[0] != '?' && location[0] != '#' {
		return location
	}

	return "/" + filled.String()
}

// checkDestination reports a redirect destination that uses a parameter its
// route doesn't have.
func checkDestination(to string, params []string) error {
	for _, groups := range placeholder.FindAllStringSubmatch(to, -1) {
		if !slices.Contains(params, groups[1]) {
			return fmt.Errorf("it redirects to %q, but the route has no %q parameter", to, groups[1])
		}
	}

	return nil
}
