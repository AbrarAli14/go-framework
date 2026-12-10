package inertia

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.laravel.com/internal/scope"
	"go.laravel.com/pagination"
	"go.laravel.com/web"
)

// Request headers that the Inertia client sends.
const (
	headerInertia          = "X-Inertia"
	headerVersion          = "X-Inertia-Version"
	headerPartialComponent = "X-Inertia-Partial-Component"
	headerPartialData      = "X-Inertia-Partial-Data"
	headerPartialExcept    = "X-Inertia-Partial-Except"
	headerReset            = "X-Inertia-Reset"
	headerErrorBag         = "X-Inertia-Error-Bag"
	headerExceptOnce       = "X-Inertia-Except-Once-Props"
	headerScrollIntent     = "X-Inertia-Infinite-Scroll-Merge-Intent"
	headerLocation         = "X-Inertia-Location"
	headerRedirect         = "X-Inertia-Redirect"
)

// metadata is what the page object says about its props.
type metadata struct {
	SharedProps    []string            `json:"sharedProps,omitempty"`
	MergeProps     []string            `json:"mergeProps,omitempty"`
	PrependProps   []string            `json:"prependProps,omitempty"`
	DeepMergeProps []string            `json:"deepMergeProps,omitempty"`
	MatchPropsOn   []string            `json:"matchPropsOn,omitempty"`
	DeferredProps  map[string][]string `json:"deferredProps,omitempty"`
	RescuedProps   []string            `json:"rescuedProps,omitempty"`
	OnceProps      map[string]onceProp `json:"onceProps,omitempty"`
	ScrollProps    map[string]scroll   `json:"scrollProps,omitempty"`
	LiveProps      map[string]liveProp `json:"liveProps,omitempty"`
}

// liveProp is the broadcast events that make the client reload a prop.
type liveProp struct {
	Listeners []liveListener `json:"listeners"`
	Throttle  *int64         `json:"throttle,omitzero"`
}

// liveListener is the events on one channel that a live prop listens for.
type liveListener struct {
	Channel liveChannel `json:"channel"`
	Events  []string    `json:"events"`
}

// liveChannel is a channel's name, without its prefix, and its type.
type liveChannel struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// scroll is where an infinite scroll prop's page sits among its pages.
type scroll struct {
	PageName     string `json:"pageName"`
	PreviousPage any    `json:"previousPage"`
	NextPage     any    `json:"nextPage"`
	CurrentPage  any    `json:"currentPage"`
	Reset        bool   `json:"reset"`
}

type onceProp struct {
	Prop      string `json:"prop"`
	ExpiresAt *int64 `json:"expiresAt"`
}

// resolver turns a page's props into the values the client receives, as
// the request's partial reload headers ask.
type resolver struct {
	r       *web.Request
	reload  *reload
	inertia bool
	reset   []string
	loaded  []string

	meta metadata
}

// reload is what a partial reload of the page asks for. A nil only asks
// for every prop.
type reload struct {
	only   []string
	except []string
}

func newResolver(r *web.Request, component string) *resolver {
	rs := &resolver{
		r:       r,
		inertia: r.Header.Get(headerInertia) != "",
		reset:   list(r.Header.Get(headerReset)),
		loaded:  list(r.Header.Get(headerExceptOnce)),
		meta:    metadata{DeferredProps: map[string][]string{}, OnceProps: map[string]onceProp{}, ScrollProps: map[string]scroll{}, LiveProps: map[string]liveProp{}},
	}
	if r.Header.Get(headerPartialComponent) == component {
		rs.reload = &reload{only: list(r.Header.Get(headerPartialData)), except: list(r.Header.Get(headerPartialExcept))}
	}

	return rs
}

func list(header string) []string {
	var items []string
	for item := range strings.SplitSeq(header, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}

	return items
}

// resolve returns the page's props, with the shared props first so the
// page's own replace them. The keys merge before their dots are unpacked,
// so a page's auth.can joins a shared auth.user.
func (rs *resolver) resolve(ctx context.Context, shared, props Props) (map[string]any, error) {
	for key := range shared {
		name, _, _ := strings.Cut(key, ".")
		if !slices.Contains(rs.meta.SharedProps, name) {
			rs.meta.SharedProps = append(rs.meta.SharedProps, name)
		}
	}
	slices.Sort(rs.meta.SharedProps)

	all := maps.Clone(shared)
	maps.Copy(all, props)

	return rs.props(ctx, unpack(all), "", false)
}

func (rs *resolver) props(ctx context.Context, props map[string]any, prefix string, parentResolved bool) (map[string]any, error) {
	result := make(map[string]any, len(props))
	for _, key := range slices.Sorted(maps.Keys(props)) {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}

		raw := props[key]
		prop := asProp(raw)
		if err := prop.checkLive(path); err != nil {
			return nil, err
		}
		if rs.reload != nil && prop.load != loadAlways && !parentResolved && !rs.reload.wants(path) {
			continue
		}

		value, ok, err := rs.prop(ctx, prop, path, parentResolved)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}

		if nested, ok := asMap(value); ok {
			// A reload takes a Func's map whole.
			_, wasMap := asMap(raw)
			if result[key], err = rs.props(ctx, nested, path, parentResolved || !wasMap); err != nil {
				return nil, err
			}
			continue
		}
		result[key] = value
	}

	return result, nil
}

// prop returns the prop's value, running its Func, and reports false when
// the page leaves it out.
func (rs *resolver) prop(ctx context.Context, prop Prop, path string, parentResolved bool) (any, bool, error) {
	if rs.reload == nil && rs.skipsFullVisit(prop, path) {
		return nil, false, nil
	}

	value := prop.value
	if fn, ok := asFunc(value); ok {
		var err error
		if value, err = fn(ctx); err != nil {
			if !prop.rescue {
				return nil, false, err
			}
			rs.r.Report(err)
			rs.meta.RescuedProps = append(rs.meta.RescuedProps, path)
			return nil, false, nil
		}
	}
	// A Func may return a Prop, which then takes part like one.
	if inner, ok := value.(*Prop); ok {
		if inner != nil {
			if err := inner.checkLive(path); err != nil {
				return nil, false, err
			}
			return rs.prop(ctx, *inner, path, parentResolved)
		}
		value = nil
	}
	if prop.scroll {
		page, ok := value.(interface {
			ScrollMetadata() pagination.ScrollMetadata
		})
		if !ok {
			return nil, false, fmt.Errorf("inertia: the scroll prop %s is a %T, which isn't a page of items: pass a paginator, such as a query's CursorPaginate returns", path, value)
		}
		m := page.ScrollMetadata()
		rs.meta.ScrollProps[path] = scroll{m.PageName, m.PreviousPage, m.NextPage, m.CurrentPage, slices.Contains(rs.reset, path)}
	}
	rs.collect(prop, path)
	rs.collectLive(prop, path, parentResolved)

	return value, true, nil
}

func asProp(value any) Prop {
	if prop, ok := value.(*Prop); ok {
		if prop != nil {
			return *prop
		}
		value = nil
	}

	return Prop{value: value, load: loadEager}
}

// asFunc returns value as a Func when it's a function that takes a context
// and returns a value of any type and an error, such as a query's Get
// method.
func asFunc(value any) (Func, bool) {
	switch value := value.(type) {
	case nil:
		return nil, false
	case Func:
		return value, true
	case func(context.Context) (any, error):
		return value, true
	}

	fn := reflect.ValueOf(value)
	kind := fn.Type()
	if kind.Kind() != reflect.Func || fn.IsNil() || kind.NumIn() != 1 || kind.In(0) != contextType || kind.NumOut() != 2 || kind.Out(1) != errorType || kind.IsVariadic() {
		return nil, false
	}

	return func(ctx context.Context) (any, error) {
		out := fn.Call([]reflect.Value{reflect.ValueOf(&ctx).Elem()})
		err, _ := out[1].Interface().(error)

		return out[0].Interface(), err
	}, true
}

var (
	contextType = reflect.TypeFor[context.Context]()
	errorType   = reflect.TypeFor[error]()
)

func asMap(value any) (map[string]any, bool) {
	switch value := value.(type) {
	case Props:
		return value, true
	case map[string]any:
		return value, true
	}

	return nil, false
}

// skipsFullVisit reports whether a full visit leaves the prop out, and
// records what the client needs to know about it.
func (rs *resolver) skipsFullVisit(prop Prop, path string) bool {
	switch {
	case prop.load == loadOptional || prop.load == loadDeferred:
		if prop.load == loadDeferred && !rs.alreadyLoaded(prop, path) {
			rs.meta.DeferredProps[prop.group] = append(rs.meta.DeferredProps[prop.group], path)
		}
		rs.collect(prop, path)
		rs.collectLive(prop, path, false)
		return true
	case rs.inertia && rs.alreadyLoaded(prop, path):
		rs.collectOnce(prop, path)
		rs.collectLive(prop, path, false)
		return true
	}

	return false
}

func (rs *resolver) alreadyLoaded(prop Prop, path string) bool {
	return prop.once && !prop.fresh && slices.Contains(rs.loaded, cmp.Or(prop.onceKey, path))
}

// collect records how the client merges and keeps the prop. A partial
// reload describes only the props it asks for.
func (rs *resolver) collect(prop Prop, path string) {
	if rs.reload != nil && !rs.reload.asksFor(path) {
		return
	}

	if (prop.merge != noMerge || prop.scroll) && !slices.Contains(rs.reset, path) {
		switch {
		case prop.scroll && rs.r.Header.Get(headerScrollIntent) == "prepend":
			rs.meta.PrependProps = append(rs.meta.PrependProps, path+"."+cmp.Or(prop.wrapper, "data"))
		case prop.scroll:
			rs.meta.MergeProps = append(rs.meta.MergeProps, path+"."+cmp.Or(prop.wrapper, "data"))
		case prop.merge == deepMerge:
			rs.meta.DeepMergeProps = append(rs.meta.DeepMergeProps, path)
		case len(prop.appendsAt) > 0 || len(prop.prependsAt) > 0:
			for _, at := range prop.appendsAt {
				rs.meta.MergeProps = append(rs.meta.MergeProps, path+"."+at)
			}
			for _, at := range prop.prependsAt {
				rs.meta.PrependProps = append(rs.meta.PrependProps, path+"."+at)
			}
		case prop.merge == appendItems:
			rs.meta.MergeProps = append(rs.meta.MergeProps, path)
		case prop.merge == prependItems:
			rs.meta.PrependProps = append(rs.meta.PrependProps, path)
		}
		for _, field := range prop.matchOn {
			rs.meta.MatchPropsOn = append(rs.meta.MatchPropsOn, path+"."+field)
		}
	}
	rs.collectOnce(prop, path)
}

func (rs *resolver) collectOnce(prop Prop, path string) {
	if !prop.once {
		return
	}

	once := onceProp{Prop: path}
	switch {
	case prop.hasTTL:
		at := scope.Now(rs.r).Add(prop.ttl).UnixMilli()
		once.ExpiresAt = &at
	case !prop.expires.IsZero():
		at := prop.expires.UnixMilli()
		once.ExpiresAt = &at
	}
	rs.meta.OnceProps[cmp.Or(prop.onceKey, path)] = once
}

// collectLive records a live prop's listeners. A partial reload describes
// the props it asks for, and also those it sends without asking, as always
// props and the props inside a resolved one are, whose listeners may have
// changed with their values.
func (rs *resolver) collectLive(prop Prop, path string, parentResolved bool) {
	if prop.live == nil {
		return
	}
	if rs.reload != nil && prop.load != loadAlways && !parentResolved && !rs.reload.asksFor(path) {
		return
	}

	rs.meta.LiveProps[path] = liveProp{Listeners: prop.live, Throttle: prop.throttle}
}

func (p Prop) checkLive(path string) error {
	switch {
	case len(p.liveErrs) > 0:
		return fmt.Errorf("inertia: the live prop %s: %w", path, errors.Join(p.liveErrs...))
	case p.live == nil && p.throttle != nil:
		return fmt.Errorf("inertia: the prop %s has a Throttle but isn't live: give it Live or LiveOn", path)
	case p.live != nil && (p.merge != noMerge || p.scroll):
		// A reload would merge into the old value instead of replacing it.
		return fmt.Errorf("inertia: the prop %s is live, and live props can't merge", path)
	}

	return nil
}

// wants reports whether the reload asks for the prop at path or for a prop
// inside it.
func (p *reload) wants(path string) bool {
	leads := slices.ContainsFunc(p.only, func(only string) bool {
		return strings.HasPrefix(only, path+".")
	})

	return (p.only == nil || within(path, p.only) || leads) && !within(path, p.except)
}

// asksFor reports whether the reload asks for the prop at path, or for a
// prop it is inside.
func (p *reload) asksFor(path string) bool {
	return (p.only == nil || within(path, p.only)) && !within(path, p.except)
}

func within(path string, paths []string) bool {
	return slices.ContainsFunc(paths, func(parent string) bool {
		return path == parent || strings.HasPrefix(path, parent+".")
	})
}

// unpack returns props with each dotted key, such as auth.user, set as a
// nested prop.
func unpack(props Props) map[string]any {
	result := make(map[string]any, len(props))
	var dotted []string
	for _, key := range slices.Sorted(maps.Keys(props)) {
		if strings.Contains(key, ".") {
			dotted = append(dotted, key)
		} else {
			result[key] = props[key]
		}
	}
	for _, key := range dotted {
		set(result, strings.Split(key, "."), props[key])
	}

	return result
}

// set sets value at the path of segments inside node. It copies the maps and
// Props on the path, so the props a handler passed stay as they were. A Func
// or Prop on the path keeps its behavior: the value joins its result.
func set(node map[string]any, segments []string, value any) {
	key := segments[0]
	if len(segments) == 1 {
		node[key] = value
		return
	}

	node[key] = mergeInto(node[key], segments[1:], value)
}

func mergeInto(target any, segments []string, value any) any {
	if prop, ok := target.(*Prop); ok && prop != nil {
		merged := *prop
		merged.value = mergeInto(merged.value, segments, value)
		return &merged
	}
	if fn, ok := asFunc(target); ok {
		return Func(func(ctx context.Context) (any, error) {
			resolved, err := fn(ctx)
			if err != nil {
				return nil, err
			}

			return mergeInto(resolved, segments, value), nil
		})
	}

	nested := branch(target)
	set(nested, segments, value)

	return nested
}

// branch returns a copy of value to set nested props in when it is a map,
// and an empty map when it isn't.
func branch(value any) map[string]any {
	if m, ok := asMap(value); ok && m != nil {
		return maps.Clone(m)
	}

	return map[string]any{}
}
