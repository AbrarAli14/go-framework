// Package typesense provides the typesense [search.Engine], which keeps each
// searchable model's documents in a Typesense collection.
//
// SEARCH_ENGINE=typesense selects it, and it reads TYPESENSE_HOST,
// TYPESENSE_PORT, TYPESENSE_PROTOCOL, and TYPESENSE_API_KEY:
//
//	SEARCH_ENGINE=typesense
//	TYPESENSE_HOST=127.0.0.1
//	TYPESENSE_PORT=8108
//	TYPESENSE_PROTOCOL=http
//	TYPESENSE_API_KEY=xyz
//
// The engine derives each collection's schema from the model's search tags:
// each tagged field with the Typesense type of its Go type, as a facet when
// it's filterable and with sort when it's sortable. The first write to a
// missing collection creates it, and search:index creates it or adds the
// fields a tag added. Typesense stores the model's key as each document's id,
// as text.
//
// A model that Laravel embeds gets a float[] field called embedding, and
// semantic and hybrid searches send the terms' embedding in a vector_query
// through multi-search, since an embedding overflows a query string. A hybrid
// search's vector_query holds an alpha, the semantic weight's share of both
// weights, and Typesense fuses the text and semantic rankings itself. For a
// model that Laravel doesn't embed, TYPESENSE_EMBEDDING_MODEL names a model
// that Typesense embeds the text fields and the terms with, such as the
// built-in ts/all-MiniLM-L12-v2, in a field called embedding.
//
// The engine sends its requests through package httpclient, so
// httpclienttest records them in tests.
package typesense

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/config"
	"go.laravel.com/httpclient"
	"go.laravel.com/internal/refusal"
	"go.laravel.com/search"
)

// maxPerPage is the most hits Typesense returns for one search request.
const maxPerPage = 250

// neighbors is how many nearest neighbors a semantic or hybrid search asks
// for at least. Typesense counts only the neighbors it's asked for, which
// are as many as the page reaches without a k, so a paginator would find no
// page after the current one.
const neighbors = 1000

// Engine is the typesense [search.Engine].
type Engine struct {
	settings config.Typesense
}

// New returns the typesense engine for settings.
func New(settings config.Typesense) *Engine {
	return &Engine{settings: settings}
}

// errNoKey is the error of a request without an API key, which Typesense
// always needs.
var errNoKey = errors.New("search: the typesense engine has no API key: set TYPESENSE_API_KEY")

// client returns a client of the Typesense API.
func (e *Engine) client() *httpclient.Client {
	base := fmt.Sprintf("%s://%s:%d", cmp.Or(e.settings.Protocol, "http"), cmp.Or(e.settings.Host, "localhost"), cmp.Or(e.settings.Port, 8108))

	return httpclient.BaseURL(base).AcceptJSON().Header("X-TYPESENSE-API-KEY", e.settings.APIKey)
}

// path returns the API path of the collection called name, followed by rest.
func path(name, rest string) string {
	return "/collections/" + url.PathEscape(name) + rest
}

// Upsert imports documents into the collection, replacing the documents
// with their ids, and creates the collection when it's missing.
func (e *Engine) Upsert(ctx context.Context, index *search.Index, documents []search.Document) error {
	if e.settings.APIKey == "" {
		return errNoKey
	}
	var body bytes.Buffer
	var unembedded []any
	for _, d := range documents {
		values := maps.Clone(d.Values)
		values["id"] = text(d.Values[index.Key.Column])
		if index.Dimensions > 0 && values[search.EmbeddingColumn] == nil {
			// The field is optional, and Typesense rejects a null vector.
			delete(values, search.EmbeddingColumn)
			unembedded = append(unembedded, d.Values[index.Key.Column])
		}
		line, err := json.Marshal(values)
		if err != nil {
			return err
		}
		body.Write(line)
		body.WriteByte('\n')
	}

	// Typesense's vector index keeps the vector of a document that an
	// upsert leaves without one, so those documents are deleted first.
	if len(unembedded) > 0 {
		if err := e.Delete(ctx, index, unembedded); err != nil {
			return err
		}
	}
	route := path(index.Name, "/documents/import?action=upsert")
	send := func() (*httpclient.Response, error) {
		return e.client().Body(body.Bytes(), "text/plain").Post(ctx, route)
	}
	res, err := send()
	if err == nil && res.Status == 404 {
		if err := e.create(ctx, index); err != nil {
			return err
		}
		res, err = send()
	}
	if err := answered(res, err, "POST", route); err != nil {
		return err
	}
	for line := range bytes.Lines(res.Body) {
		var result struct {
			Success  bool   `json:"success"`
			Error    string `json:"error"`
			Document string `json:"document"`
		}
		if err := json.Unmarshal(line, &result); err != nil {
			return fmt.Errorf("search: Typesense's answer to `POST %s` isn't an import result: %w", route, err)
		}
		if !result.Success {
			return fmt.Errorf("search: Typesense couldn't import a document into collection %s: %s: %s", index.Name, result.Error, result.Document)
		}
	}

	return nil
}

// Delete removes the documents with keys from the collection.
func (e *Engine) Delete(ctx context.Context, index *search.Index, keys []any) error {
	if e.settings.APIKey == "" {
		return errNoKey
	}
	ids := make([]string, len(keys))
	for i, key := range keys {
		id, err := quote(text(key))
		if err != nil {
			return err
		}
		ids[i] = id
	}
	return e.delete(ctx, path(index.Name, "/documents?"+url.Values{"filter_by": {"id:=[" + strings.Join(ids, ", ") + "]"}}.Encode()))
}

// Search returns the ids of the documents that match request, best match
// first, or in request's order. Typesense returns at most 250 hits a
// request, so a search for more sends a request for each 250.
func (e *Engine) Search(ctx context.Context, index *search.Index, request search.Request) (search.Hits, error) {
	if e.settings.APIKey == "" {
		return search.Hits{}, errNoKey
	}
	params, err := parameters(index, request)
	if err != nil {
		return search.Hits{}, err
	}
	if request.Mode != search.TextSearch {
		if err := e.semantic(index, request, params); err != nil {
			return search.Hits{}, err
		}
	}

	hits := search.Hits{Keys: []string{}}
	for offset := request.Offset; offset < request.Offset+request.Limit; offset += maxPerPage {
		limit := min(request.Offset+request.Limit-offset, maxPerPage)
		page := maps.Clone(params)
		if offset%limit == 0 {
			page.Set("page", strconv.Itoa(offset/limit+1))
			page.Set("per_page", strconv.Itoa(limit))
		} else {
			page.Set("offset", strconv.Itoa(offset))
			page.Set("limit", strconv.Itoa(limit))
		}
		for name, v := range request.Options {
			page.Set(name, option(v))
		}

		body, found404, err := e.searchPage(ctx, index, page)
		if err != nil {
			return search.Hits{}, err
		}
		if found404 {
			return hits, nil
		}
		var found struct {
			Found int `json:"found"`
			Hits  []struct {
				Document struct {
					ID string `json:"id"`
				} `json:"document"`
			} `json:"hits"`
		}
		if err := json.Unmarshal(body, &found); err != nil {
			return search.Hits{}, fmt.Errorf("search: Typesense's answer to a search of collection %s isn't a search result: %w", index.Name, err)
		}
		if offset == request.Offset {
			hits.Total = found.Found
			if err := json.Unmarshal(body, &hits.Raw); err != nil {
				return search.Hits{}, err
			}
		}
		for _, hit := range found.Hits {
			hits.Keys = append(hits.Keys, hit.Document.ID)
		}
		if len(found.Hits) < limit {
			break
		}
	}

	return hits, nil
}

// searchPage sends the search with params, and returns Typesense's answer,
// or reports that the collection is missing. A search with a vector query
// goes through multi-search, in a JSON body, since an embedding overflows a
// query string.
func (e *Engine) searchPage(ctx context.Context, index *search.Index, params url.Values) ([]byte, bool, error) {
	if !params.Has("vector_query") {
		route := path(index.Name, "/documents/search")
		res, err := e.client().Query(params).Get(ctx, route)
		if err == nil && res.Status == 404 {
			return nil, true, nil
		}
		if err := answered(res, err, "GET", route); err != nil {
			return nil, false, err
		}
		return res.Body, false, nil
	}

	one := map[string]any{"collection": index.Name}
	for name := range params {
		one[name] = params.Get(name)
	}
	res, err := e.client().JSON(map[string]any{"searches": []any{one}}).Post(ctx, "/multi_search")
	if err := answered(res, err, "POST", "/multi_search"); err != nil {
		return nil, false, err
	}
	var answer struct {
		Results []jsontext.Value `json:"results"`
	}
	if err := json.Unmarshal(res.Body, &answer); err != nil {
		return nil, false, fmt.Errorf("search: Typesense's answer to a multi-search of collection %s isn't a search result: %w", index.Name, err)
	}
	if len(answer.Results) != 1 {
		return nil, false, fmt.Errorf("search: Typesense's answer to a multi-search of collection %s has %d results, want 1", index.Name, len(answer.Results))
	}
	var failure struct {
		Code  int    `json:"code"`
		Error string `json:"error"`
	}
	if json.Unmarshal(answer.Results[0], &failure) == nil && failure.Error != "" {
		if failure.Code == 404 {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("search: Typesense answered a search of collection %s with HTTP %d: %s", index.Name, failure.Code, failure.Error)
	}

	return answer.Results[0], false, nil
}

// semantic sets the parameters of a semantic or hybrid search in params. With
// the application's embeddings, a semantic search lists every document by its
// vector, and a hybrid search queries the text fields beside it. With
// Typesense's embeddings, a semantic search queries the embedding field with
// the terms, and a hybrid search queries it after the text fields, with a
// weight of 0. The vector_query holds the terms' embedding when the
// application embeds, how many neighbors to count, a hybrid search's alpha,
// the semantic weight's share of both weights, and MinSimilarity as a
// distance threshold.
func (e *Engine) semantic(index *search.Index, request search.Request, params url.Values) error {
	vector := ""
	switch {
	case index.Dimensions > 0:
		components := make([]string, len(request.Vector))
		for i, c := range request.Vector {
			components[i] = strconv.FormatFloat(float64(c), 'g', -1, 32)
		}
		vector = strings.Join(components, ", ")
		if request.Mode == search.SemanticSearch {
			params.Set("q", "*")
		}
	case e.settings.EmbeddingModel == "":
		return fmt.Errorf("search: a semantic or hybrid search of collection %s needs embeddings; give %s a SearchEmbeddingDimensions method and set laravel.Options.SearchEmbedder, or set TYPESENSE_EMBEDDING_MODEL to a model Typesense embeds with, such as ts/all-MiniLM-L12-v2", index.Name, index.Model)
	case request.Mode == search.SemanticSearch:
		// Remote embedders reject prefix searches on embedding fields.
		params.Set("query_by", search.EmbeddingColumn)
		params.Del("query_by_weights")
		params.Set("prefix", "false")
	default:
		queryBy := params.Get("query_by")
		fields := strings.Count(queryBy, ",") + 1
		params.Set("query_by", queryBy+","+search.EmbeddingColumn)
		if params.Has("query_by_weights") {
			params.Set("query_by_weights", params.Get("query_by_weights")+",0")
		}
		params.Set("prefix", strings.Repeat("true,", fields)+"false")
	}

	options := []string{"k: " + strconv.Itoa(max(request.Offset+request.Limit, neighbors))}
	if request.Mode == search.HybridSearch {
		options = append(options, "alpha: "+strconv.FormatFloat(request.SemanticWeight/(request.TextWeight+request.SemanticWeight), 'f', -1, 64))
	}
	if request.MinSimilarity != nil {
		options = append(options, "distance_threshold: "+strconv.FormatFloat(1-*request.MinSimilarity, 'f', -1, 64))
	}
	params.Set("vector_query", fmt.Sprintf("%s:([%s], %s)", search.EmbeddingColumn, vector, strings.Join(options, ", ")))
	params.Set("exclude_fields", search.EmbeddingColumn)

	return nil
}

// parameters returns the search parameters of request, without its page:
// the terms, the fields to query with their weights, and the filters and
// orders.
func parameters(index *search.Index, request search.Request) (url.Values, error) {
	text := searched(index)
	columns, weights := make([]string, len(text)), make([]string, len(text))
	weighted := false
	for i, f := range text {
		columns[i], weights[i] = f.Column, strconv.Itoa(f.Weight)
		weighted = weighted || f.Weight != 1
	}
	// Typesense lists every document for the query *.
	params := url.Values{"q": {cmp.Or(request.Terms, "*")}, "query_by": {strings.Join(columns, ",")}}
	if weighted {
		params.Set("query_by_weights", strings.Join(weights, ","))
	}

	var conditions []string
	for _, f := range request.Filters {
		condition, err := filter(index, f)
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, condition)
	}
	if len(conditions) > 0 {
		params.Set("filter_by", strings.Join(conditions, " && "))
	}

	var orders []string
	for _, o := range request.Orders {
		if o.Column == index.Key.Column {
			return nil, fmt.Errorf("search: Typesense keeps the key of collection %s as each document's id, which it can't sort by; sort by a field tagged `sortable`, such as `created_at`", index.Name)
		}
		orders = append(orders, o.Column+":"+direction(o.Desc))
	}
	if len(orders) > 0 {
		params.Set("sort_by", strings.Join(orders, ","))
	}

	return params, nil
}

func direction(desc bool) string {
	if desc {
		return "desc"
	}

	return "asc"
}

// searched returns the fields that a search queries, and that Typesense
// embeds, with the heaviest first.
func searched(index *search.Index) []search.Field {
	text := index.Text()
	slices.SortStableFunc(text, func(a, b search.Field) int { return b.Weight - a.Weight })

	return text
}

// filter returns the Typesense filter expression of f. A filter on the key
// compares the documents' ids.
func filter(index *search.Index, f search.Filter) (string, error) {
	column := f.Column
	field, _ := index.Field(column)
	key := column == index.Key.Column
	literal := func(v any) (string, error) {
		if s, ok := v.(string); ok || key {
			return quote(cmp.Or(s, text(v)))
		}
		return text(v), nil
	}
	if key {
		column = "id"
	}

	if f.Op == search.In || f.Op == search.NotIn {
		op := "="
		if f.Op == search.NotIn {
			op = "!="
		}
		list := make([]string, len(f.Values))
		for i, v := range f.Values {
			l, err := literal(v)
			if err != nil {
				return "", err
			}
			list[i] = l
		}
		return fmt.Sprintf("%s:%s[%s]", column, op, strings.Join(list, ", ")), nil
	}
	if f.Op != search.Equal && f.Op != search.NotEqual {
		switch {
		case key:
			return "", fmt.Errorf("search: Typesense keeps the key of collection %s as each document's id, which it compares only as text; filter the key with WhereEq, WhereNe, WhereIn, or WhereNotIn", index.Name)
		case field.Kind == search.String:
			return "", fmt.Errorf("search: Typesense compares the text of `%s` in collection %s only for equality, so it can't filter it by %s; filter it with WhereEq, WhereNe, WhereIn, or WhereNotIn", field.Column, index.Name, f.Op)
		}
	}
	l, err := literal(f.Value)
	if err != nil {
		return "", err
	}

	return column + ":" + f.Op.String() + l, nil
}

// quote returns s as a Typesense string literal, in backticks. Typesense
// can't escape a backtick, so a string with one is an error.
func quote(s string) (string, error) {
	if strings.Contains(s, "`") {
		return "", fmt.Errorf("search: Typesense can't filter by %q, because it has no way to escape its backtick", s)
	}

	return "`" + s + "`", nil
}

// text returns v, as documents hold it, as text, such as 1042 for 1042.
func text(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}

	return fmt.Sprint(v)
}

// option returns v, an option's value, as a query parameter: a string as
// itself, a list as its elements joined with commas, and anything else as
// JSON.
func option(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case []string:
		return strings.Join(v, ",")
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}

	return string(encoded)
}

// Flush deletes every document of the collection, and keeps the collection
// with its schema. A missing collection isn't an error.
func (e *Engine) Flush(ctx context.Context, index *search.Index) error {
	if e.settings.APIKey == "" {
		return errNoKey
	}
	return e.delete(ctx, path(index.Name, "/documents?truncate=true"))
}

// SyncIndex creates the collection when it's missing. When it exists, it
// adds the fields of the schema the tags derive that the collection doesn't
// have, as optional fields, since the documents it holds lack them, and
// leaves the others as they are, so a field whose type changed fails
// Typesense's next write of it.
func (e *Engine) SyncIndex(ctx context.Context, index *search.Index) error {
	if e.settings.APIKey == "" {
		return errNoKey
	}
	route := path(index.Name, "")
	res, err := e.client().Get(ctx, route)
	if err == nil && res.Status == 404 {
		return e.create(ctx, index)
	}
	if err := answered(res, err, "GET", route); err != nil {
		return err
	}
	var existing struct {
		Fields []field `json:"fields"`
	}
	if err := json.Unmarshal(res.Body, &existing); err != nil {
		return fmt.Errorf("search: Typesense's answer to `GET %s` isn't a collection: %w", route, err)
	}

	var missing []field
	for _, f := range e.fields(index) {
		if !slices.ContainsFunc(existing.Fields, func(e field) bool { return e.Name == f.Name }) {
			// Typesense computes a field it embeds for every document, so only
			// the other new fields are optional.
			f.Optional = f.Optional || f.Embed == nil
			missing = append(missing, f)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	res, err = e.client().JSON(map[string]any{"fields": missing}).Patch(ctx, route)

	return answered(res, err, "PATCH", route)
}

// create creates the collection with the schema the tags derive.
func (e *Engine) create(ctx context.Context, index *search.Index) error {
	res, err := e.client().JSON(map[string]any{"name": index.Name, "fields": e.fields(index)}).Post(ctx, "/collections")
	if err == nil && res.Status == 409 {
		return nil
	}

	return answered(res, err, "POST", "/collections")
}

// field is a field of a collection's schema.
type field struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Facet    bool   `json:"facet"`
	Sort     bool   `json:"sort"`
	Optional bool   `json:"optional"`
	// NumDim is a vector field's dimensions, which Typesense works out
	// for a field it embeds.
	NumDim int `json:"num_dim,omitzero"`
	// Embed says how Typesense embeds the field, or is nil.
	Embed *embed `json:"embed,omitzero"`
}

// embed configures a field that Typesense embeds from other fields.
type embed struct {
	From        []string `json:"from"`
	ModelConfig struct {
		ModelName string `json:"model_name"`
	} `json:"model_config"`
}

// fields returns the fields of the collection's schema: one for each tagged
// field other than the key, with its Typesense type, string, int64, float,
// bool, or float[], a facet when it's tagged filterable, sort when it's
// tagged sortable, and optional when it's a pointer or an embedding. With
// TYPESENSE_EMBEDDING_MODEL, a model that Laravel doesn't embed gets an
// embedding field that Typesense embeds from the text fields.
func (e *Engine) fields(index *search.Index) []field {
	var fields []field
	for _, f := range index.Fields {
		if f.Column == index.Key.Column || f.Column == "id" {
			continue
		}
		kind := [...]string{search.String: "string", search.Int: "int64", search.Float: "float", search.Bool: "bool"}[f.Kind]
		fields = append(fields, field{Name: f.Column, Type: kind, Facet: f.Filter, Sort: f.Sort, Optional: f.Optional})
	}
	if index.Dimensions > 0 {
		fields = append(fields, field{Name: search.EmbeddingColumn, Type: "float[]", Optional: true, NumDim: index.Dimensions})
	} else if e.settings.EmbeddingModel != "" {
		from := &embed{}
		for _, f := range searched(index) {
			from.From = append(from.From, f.Column)
		}
		from.ModelConfig.ModelName = e.settings.EmbeddingModel
		fields = append(fields, field{Name: search.EmbeddingColumn, Type: "float[]", Embed: from})
	}

	return fields
}

// DeleteIndex deletes the collection called name, and reports whether it
// existed. A missing collection isn't an error.
func (e *Engine) DeleteIndex(ctx context.Context, name string) (bool, error) {
	if e.settings.APIKey == "" {
		return false, errNoKey
	}
	route := path(name, "")
	res, err := e.client().Delete(ctx, route)
	if err == nil && res.Status == 404 {
		return false, nil
	}

	return true, answered(res, err, "DELETE", route)
}

// delete sends a DELETE request to route. A missing collection isn't an
// error.
func (e *Engine) delete(ctx context.Context, route string) error {
	res, err := e.client().Delete(ctx, route)
	if err == nil && res.Status == 404 {
		return nil
	}

	return answered(res, err, "DELETE", route)
}

// answered returns the error of the request to route, or of Typesense's
// answer when it isn't a success.
func answered(res *httpclient.Response, err error, method, route string) error {
	if err != nil {
		return fmt.Errorf("search: couldn't reach Typesense for `%s %s`: %w", method, route, err)
	}
	if res.Successful() {
		return nil
	}
	return fmt.Errorf("search: Typesense answered `%s %s` with HTTP %d: %s", method, route, res.Status, refusal.Message(res))
}
