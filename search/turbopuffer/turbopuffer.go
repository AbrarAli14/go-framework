// Package turbopuffer provides the turbopuffer [search.Engine], which keeps
// each searchable model's documents in a Turbopuffer namespace.
//
// SEARCH_ENGINE=turbopuffer selects it, and it reads TURBOPUFFER_API_KEY and
// TURBOPUFFER_REGION, which defaults to gcp-us-central1:
//
//	SEARCH_ENGINE=turbopuffer
//	TURBOPUFFER_API_KEY=tpuf_...
//	TURBOPUFFER_REGION=gcp-us-central1
//
// The engine sends each namespace's schema with every write: full-text
// search for each text field, which searches rank by BM25 with the fields'
// weights. A search matches its last word as the start of a longer word, as
// a reader types, and matches the other words whole, without typos. The
// first write creates a missing namespace. Turbopuffer ranks a query by its
// text or by one attribute, not both, so a search with terms and an order
// fails on it, and a search without terms orders by at most one attribute.
//
// A model that Laravel embeds gets a vector attribute called embedding, with
// an ANN index, and the namespace compares vectors by cosine distance. A
// semantic search ranks by the nearest neighbors to the terms' embedding,
// and a hybrid search sends a BM25 query and that nearest-neighbor query in
// one multi-query, which Turbopuffer fuses by reciprocal rank fusion with
// the search's weights. Turbopuffer has no similarity threshold, so a search
// with MinSimilarity returns an error. Every row of a namespace with a
// vector attribute needs a vector, so a row without text to embed gets a
// zero vector, which semantic searches rank last. For a model that Laravel
// doesn't embed, TURBOPUFFER_EMBEDDING_MODEL names a model that Turbopuffer
// embeds the text fields and the terms with, in an attribute called
// embedding_input.
//
// Options merge into each query, and into each query of a hybrid search,
// replacing Laravel's parameters of the same name.
//
// The engine sends its requests through package httpclient, so
// httpclienttest records them in tests.
package turbopuffer

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"

	"go.laravel.com/config"
	"go.laravel.com/httpclient"
	"go.laravel.com/search"
)

// maxWindow is the most rows a Turbopuffer query returns, so a search's
// matches past it are out of reach.
const maxWindow = 10000

// prefix is the option of a BM25 ranking or a token filter that matches its
// last word as the start of a longer word.
var prefix = map[string]any{"last_as_prefix": true}

// nativeInput is the attribute that holds the text Turbopuffer embeds with
// TURBOPUFFER_EMBEDDING_MODEL.
const nativeInput = "embedding_input"

// Engine is the turbopuffer [search.Engine].
type Engine struct {
	settings config.Turbopuffer
}

// New returns the turbopuffer engine for settings.
func New(settings config.Turbopuffer) *Engine {
	return &Engine{settings: settings}
}

// namespaces matches the names Turbopuffer allows.
var namespaces = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// send sends body with method to the route of the namespace called name,
// followed by rest, such as /query, and returns Turbopuffer's answer, or the
// error of the request or of an answer that isn't a success. A 404 answer
// isn't an error when missing is true.
func (e *Engine) send(ctx context.Context, method, name, rest string, body any, missing bool) (*httpclient.Response, error) {
	if !namespaces.MatchString(name) {
		return nil, fmt.Errorf("search: %q isn't a Turbopuffer namespace, whose name has at most 128 letters, digits, and the characters _ . -: give the model a SearchIndex method that returns one", name)
	}
	if e.settings.APIKey == "" {
		return nil, errors.New("search: the turbopuffer engine has no API key: set TURBOPUFFER_API_KEY")
	}
	route := "/v2/namespaces/" + name + rest
	if method == "GET" {
		// Turbopuffer reads a namespace's metadata on its v1 API.
		route = "/v1/namespaces/" + name + rest
	}
	c := httpclient.BaseURL("https://" + cmp.Or(e.settings.Region, "gcp-us-central1") + ".turbopuffer.com").Token(e.settings.APIKey).AcceptJSON()
	if body != nil {
		c = c.JSON(body)
	}
	var res *httpclient.Response
	var err error
	switch method {
	case "GET":
		res, err = c.Get(ctx, route)
	case "DELETE":
		res, err = c.Delete(ctx, route)
	default:
		res, err = c.Post(ctx, route)
	}
	switch {
	case err != nil:
		return nil, fmt.Errorf("search: couldn't reach Turbopuffer for `%s %s`: %w", method, route, err)
	case missing && res.Status == 404:
		return res, nil
	case res.Status == 202:
		return nil, fmt.Errorf("search: Turbopuffer answered `%s %s` with HTTP 202, because the index the query needs is still building; try again shortly", method, route)
	case !res.Successful():
		var failure struct {
			Error string `json:"error"`
		}
		message := strings.TrimSpace(res.Text())
		if json.Unmarshal(res.Body, &failure) == nil && failure.Error != "" {
			message = failure.Error
		}
		return nil, fmt.Errorf("search: Turbopuffer answered `%s %s` with HTTP %d: %s", method, route, res.Status, message)
	}

	return res, nil
}

// Upsert writes documents to the namespace, with the schema the tags
// derive. Turbopuffer creates a missing namespace.
func (e *Engine) Upsert(ctx context.Context, index *search.Index, documents []search.Document) error {
	rows := make([]map[string]any, len(documents))
	for i, d := range documents {
		row := maps.Clone(d.Values)
		row["id"] = d.Values[index.Key.Column]
		// Every row of a namespace with a vector attribute has a vector,
		// so a row without text has a zero vector, which ranks last, and
		// Turbopuffer refuses to embed empty text, so it embeds a space.
		if index.Dimensions > 0 && row[search.EmbeddingColumn] == nil {
			row[search.EmbeddingColumn] = make([]float32, index.Dimensions)
		}
		if e.native(index) {
			row[nativeInput] = cmp.Or(joined(index, d.Values), " ")
		}
		rows[i] = row
	}
	write := e.write(index)
	write["upsert_rows"] = rows
	_, err := e.send(ctx, "POST", index.Name, "", write, false)

	return err
}

// write returns the parameters of a write to the namespace: the schema the
// tags derive, and cosine distance for a namespace with vectors.
func (e *Engine) write(index *search.Index) map[string]any {
	write := map[string]any{"schema": e.schema(index)}
	if index.Dimensions > 0 || e.native(index) {
		write["distance_metric"] = "cosine_distance"
	}

	return write
}

// native reports whether Turbopuffer embeds the index's documents: when the
// model doesn't embed it and TURBOPUFFER_EMBEDDING_MODEL names a
// model.
func (e *Engine) native(index *search.Index) bool {
	return index.Dimensions == 0 && e.settings.EmbeddingModel != ""
}

// joined returns the text fields of the document values, joined with blank
// lines, which Turbopuffer embeds.
func joined(index *search.Index, values map[string]any) string {
	var parts []string
	for _, f := range index.Text() {
		if text, ok := values[f.Column].(string); ok && strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}

	return strings.Join(parts, "\n\n")
}

// Delete removes the documents with keys from the namespace.
func (e *Engine) Delete(ctx context.Context, index *search.Index, keys []any) error {
	_, err := e.send(ctx, "POST", index.Name, "", map[string]any{"deletes": keys}, true)

	return err
}

// Search returns the ids of the documents that match request: ranked by BM25
// with the fields' weights, by their nearest neighbors to the terms'
// embedding, or by both, fused by Turbopuffer's reciprocal rank fusion.
// Turbopuffer has no offsets, so it reads the matches up to the end of the
// page and keeps the page. Counting the matches is a second query.
func (e *Engine) Search(ctx context.Context, index *search.Index, request search.Request) (search.Hits, error) {
	switch {
	case request.Terms != "" && len(request.Orders) > 0:
		return search.Hits{}, fmt.Errorf("search: Turbopuffer can't order a search of namespace %s with terms by `%s`; Turbopuffer ranks a query by its text or by one attribute, not both, so remove OrderBy, or use another engine", index.Name, request.Orders[0].Column)
	case len(request.Orders) > 1:
		return search.Hits{}, fmt.Errorf("search: Turbopuffer orders a search of namespace %s by one attribute, but the search orders by `%s` and `%s`; keep one OrderBy", index.Name, request.Orders[0].Column, request.Orders[1].Column)
	case request.MinSimilarity != nil:
		return search.Hits{}, fmt.Errorf("search: Turbopuffer has no similarity cutoff, so a search of namespace %s can't use MinSimilarity; remove MinSimilarity, or use another engine", index.Name)
	}
	filter := filters(index, request.Filters)

	// A page past the first maxWindow matches, such as one a reader typed
	// into the URL, is empty.
	hits := search.Hits{Keys: []string{}}
	if window := min(request.Offset+request.Limit, maxWindow); request.Offset < window {
		query, err := e.query(index, request, filter, window)
		if err != nil {
			return search.Hits{}, err
		}
		res, err := e.send(ctx, "POST", index.Name, "/query", query, true)
		if err != nil {
			return search.Hits{}, err
		}
		if res.Status == 404 {
			return hits, nil
		}
		type row struct {
			ID jsontext.Value `json:"id"`
		}
		var found struct {
			Rows    []row `json:"rows"`
			Results []struct {
				Rows []row `json:"rows"`
			} `json:"results"`
		}
		if err := json.Unmarshal(res.Body, &found); err != nil {
			return search.Hits{}, fmt.Errorf("search: Turbopuffer's answer to a query of namespace %s isn't a query result: %w", index.Name, err)
		}
		if err := json.Unmarshal(res.Body, &hits.Raw); err != nil {
			return search.Hits{}, err
		}
		// A reranked multi-query's answer is one combined list.
		rows := found.Rows
		if request.Mode == search.HybridSearch && len(found.Results) > 0 {
			rows = found.Results[0].Rows
		}
		rows = rows[:min(window, len(rows))]
		for _, row := range rows[min(request.Offset, len(rows)):] {
			hits.Keys = append(hits.Keys, keyText(row.ID))
		}
		hits.Total = len(rows)
	}
	if !request.Count {
		return hits, nil
	}
	total, err := e.count(ctx, index, request, filter)
	if err != nil {
		return search.Hits{}, err
	}
	hits.Total = total

	return hits, nil
}

// count returns how many documents match request, which passes filter, up
// to maxWindow. A BM25 query ranks the documents with any of the terms'
// tokens in a text field, or a word that starts with the last, above zero,
// and a nearest-neighbor query ranks every document.
func (e *Engine) count(ctx context.Context, index *search.Index, request search.Request, filter any) (int, error) {
	matching := filter
	if request.Terms != "" && request.Mode == search.TextSearch {
		var tokens []any
		for _, f := range index.Text() {
			tokens = append(tokens, []any{f.Column, "ContainsAnyToken", request.Terms, prefix})
		}
		matching = []any{"Or", tokens}
		if len(tokens) == 1 {
			matching = tokens[0]
		}
		if filter != nil {
			matching = []any{"And", []any{filter, matching}}
		}
	}
	count := map[string]any{"aggregate_by": map[string]any{"count": []any{"Count"}}}
	if matching != nil {
		count["filters"] = matching
	}
	res, err := e.send(ctx, "POST", index.Name, "/query", count, false)
	if err != nil {
		return 0, err
	}
	var counted struct {
		Aggregations struct {
			Count int `json:"count"`
		} `json:"aggregations"`
	}
	if err := json.Unmarshal(res.Body, &counted); err != nil {
		return 0, fmt.Errorf("search: Turbopuffer's answer to a count of namespace %s isn't a count: %w", index.Name, err)
	}

	return min(counted.Aggregations.Count, maxWindow), nil
}

// query returns the query of request's first window matches that pass
// filter, with the application's options. A text search ranks by BM25, or
// without terms by its order, and a semantic search by the nearest neighbors
// to the terms' embedding. A hybrid search is a multi-query of both rankings,
// which Turbopuffer fuses by reciprocal rank fusion with the search's
// weights.
func (e *Engine) query(index *search.Index, request search.Request, filter any, window int) (any, error) {
	query := map[string]any{"limit": window}
	if filter != nil {
		query["filters"] = filter
	}
	switch {
	case request.Mode == search.TextSearch && request.Terms == "":
		query["rank_by"] = orderBy(index, request.Orders)
	case request.Mode == search.TextSearch:
		query["rank_by"] = rankBy(index, request.Terms)
	default:
		var nearest []any
		switch {
		case index.Dimensions > 0:
			nearest = []any{search.EmbeddingColumn, "ANN", request.Vector}
		case e.native(index):
			nearest = []any{nativeInput, "ANN", []any{"Embed", request.Terms}}
		default:
			return nil, fmt.Errorf("search: a semantic or hybrid search of namespace %s needs embeddings; give %s a SearchEmbeddingDimensions method and set laravel.Options.SearchEmbedder, or set TURBOPUFFER_EMBEDDING_MODEL to a model Turbopuffer embeds with", index.Name, index.Model)
		}
		if request.Mode == search.HybridSearch {
			text, semantic := maps.Clone(query), query
			text["rank_by"], semantic["rank_by"] = rankBy(index, request.Terms), nearest
			maps.Copy(text, request.Options)
			maps.Copy(semantic, request.Options)
			return map[string]any{
				"queries":   []any{text, semantic},
				"rerank_by": []any{"RRF", map[string]any{"weights": []float64{request.TextWeight, request.SemanticWeight}}},
			}, nil
		}
		query["rank_by"] = nearest
	}
	maps.Copy(query, request.Options)

	return query, nil
}

// rankBy returns the BM25 ranking of the terms in the text fields, each
// weighted by its weight. Each field adds the BM25 score of the terms and a
// score of 1 when it holds a word that starts with the terms' last word, so
// a reader typing "carb" finds carbonara. Turbopuffer scores a prefix match
// 1, which would replace a whole last word's BM25 score, so the prefix is
// only the last word, ranked beside the terms.
func rankBy(index *search.Index, terms string) any {
	words := strings.Fields(terms)
	last := words[len(words)-1]
	var ranks []any
	for _, f := range index.Text() {
		rank := []any{"Sum", []any{[]any{f.Column, "BM25", terms}, []any{f.Column, "BM25", last, prefix}}}
		if f.Weight != 1 {
			rank = []any{"Product", f.Weight, rank}
		}
		ranks = append(ranks, rank)
	}
	if len(ranks) == 1 {
		return ranks[0]
	}

	return []any{"Sum", ranks}
}

// orderBy returns the ranking of a search without terms: by its one order,
// or by the key, ascending.
func orderBy(index *search.Index, orders []search.Order) any {
	order := search.Order{Column: index.Key.Column}
	if len(orders) > 0 {
		order = orders[0]
	}
	column := order.Column
	if column == index.Key.Column {
		column = "id"
	}

	return []any{column, direction(order.Desc)}
}

func direction(desc bool) string {
	if desc {
		return "desc"
	}

	return "asc"
}

var filterOps = [...]string{
	search.Equal:          "Eq",
	search.NotEqual:       "NotEq",
	search.Less:           "Lt",
	search.LessOrEqual:    "Lte",
	search.Greater:        "Gt",
	search.GreaterOrEqual: "Gte",
	search.In:             "In",
	search.NotIn:          "NotIn",
}

// filters returns the Turbopuffer filter that keeps the documents passing
// every filter, or nil without any. A filter on the key compares the
// documents' ids.
func filters(index *search.Index, filters []search.Filter) any {
	all := make([]any, len(filters))
	for i, f := range filters {
		attribute := f.Column
		if attribute == index.Key.Column {
			attribute = "id"
		}
		op := filterOps[f.Op]
		if f.Op == search.In || f.Op == search.NotIn {
			all[i] = []any{attribute, op, f.Values}
		} else {
			all[i] = []any{attribute, op, f.Value}
		}
	}
	switch len(all) {
	case 0:
		return nil
	case 1:
		return all[0]
	}

	return []any{"And", all}
}

// schema returns the namespace's schema: the type of the id and of each
// tagged field, with full-text search for each text field, which stays
// filterable when it's tagged filterable, and an ANN index for an embedding.
// With TURBOPUFFER_EMBEDDING_MODEL, a model that Laravel doesn't embed gets
// an attribute of its text that Turbopuffer embeds.
func (e *Engine) schema(index *search.Index) map[string]any {
	types := [...]string{search.String: "string", search.Int: "int", search.Float: "float", search.Bool: "bool"}
	id := "string"
	if index.Key.Kind == search.Int {
		id = "uint"
	}
	held := map[string]any{"id": id}
	for _, f := range index.Fields {
		if f.Column == index.Key.Column || f.Column == "id" {
			continue
		}
		if f.Match == search.NoMatch {
			held[f.Column] = types[f.Kind]
			continue
		}
		attribute := map[string]any{"type": "string", "full_text_search": true}
		if f.Filter {
			attribute["filterable"] = true
		}
		held[f.Column] = attribute
	}
	if index.Dimensions > 0 {
		held[search.EmbeddingColumn] = map[string]any{"type": fmt.Sprintf("[%d]f32", index.Dimensions), "ann": true}
	}
	if e.native(index) {
		held[nativeInput] = map[string]any{"type": "string", "embed": e.settings.EmbeddingModel, "filterable": false}
	}

	return held
}

// keyText returns a row's id, as Turbopuffer's answer holds it, as text.
func keyText(raw jsontext.Value) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}

	return string(raw)
}

// Flush deletes the namespace, which the next write creates again.
func (e *Engine) Flush(ctx context.Context, index *search.Index) error {
	_, err := e.DeleteIndex(ctx, index.Name)

	return err
}

// SyncIndex creates the namespace when it's missing, and sends the schema the
// tags derive, through a write without rows. Turbopuffer rejects a change it
// can't make, such as an attribute's new type.
func (e *Engine) SyncIndex(ctx context.Context, index *search.Index) error {
	res, err := e.send(ctx, "GET", index.Name, "/metadata", nil, true)
	if err != nil {
		return err
	}
	write := e.write(index)
	if res.Status == 404 {
		write["create_namespace"] = true
	}
	_, err = e.send(ctx, "POST", index.Name, "", write, false)

	return err
}

// DeleteIndex deletes the namespace called name. It deletes only that
// namespace, and a missing namespace isn't an error.
func (e *Engine) DeleteIndex(ctx context.Context, name string) (bool, error) {
	res, err := e.send(ctx, "DELETE", name, "", nil, true)
	if err != nil {
		return false, err
	}

	return res.Status != 404, nil
}
