// Package meilisearch provides the meilisearch [search.Engine], which keeps
// each searchable model's documents in a Meilisearch index.
//
// SEARCH_ENGINE=meilisearch selects it, and it reads MEILISEARCH_HOST and
// MEILISEARCH_KEY:
//
//	SEARCH_ENGINE=meilisearch
//	MEILISEARCH_HOST=http://127.0.0.1:7700
//	MEILISEARCH_KEY=masterKey
//
// Run search:index after deploying, which creates each index and sets its
// searchable, filterable, and sortable attributes from the model's search
// tags. Meilisearch rejects a filter or a sort on an attribute it wasn't told
// about. The engine sends its requests through package httpclient, so
// httpclienttest records them in tests.
//
// A model that Laravel embeds gets a userProvided embedder called embedding,
// which search:index adds to the index, and documents hold their embedding
// under _vectors. A semantic or hybrid search sends the terms' embedding with
// Meilisearch's hybrid parameter, whose semanticRatio is 1 for a semantic
// search and the semantic weight's share of both weights for a hybrid one,
// and MinSimilarity as the rankingScoreThreshold.
//
// Options merge into each search, replacing Laravel's parameters of the same
// name. Meilisearch adds documents to an index in the background, so a
// search may not find a write for a moment.
//
// For a model that Laravel doesn't embed, Meilisearch embeds the documents
// and the terms itself. With MEILISEARCH_EMBEDDING_SOURCE set to huggingFace
// or openAi, search:index sets up an embedder named laravel, whose
// documentTemplate joins the model's text fields with blank lines. It
// compares every setting but the API key, which Meilisearch masks, and
// sends the embedder only when one differs. MEILISEARCH_EMBEDDER instead
// names an embedder that the application set up in the index's settings.
package meilisearch

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/httpclient"
	"go.laravel.com/internal/refusal"
	"go.laravel.com/search"
)

// Engine is the meilisearch [search.Engine].
type Engine struct {
	settings config.Meilisearch
}

// New returns the meilisearch engine for settings.
func New(settings config.Meilisearch) *Engine {
	return &Engine{settings: settings}
}

// client returns a client of the Meilisearch API.
func (e *Engine) client() *httpclient.Client {
	c := httpclient.BaseURL(strings.TrimRight(cmp.Or(e.settings.Host, "http://localhost:7700"), "/")).AcceptJSON()
	if e.settings.Key != "" {
		c = c.Token(e.settings.Key)
	}

	return c
}

// path returns the API path of the index called name, followed by rest.
func path(name, rest string) string {
	return "/indexes/" + url.PathEscape(name) + rest
}

// Upsert adds documents to the index, replacing the documents with their
// keys. Meilisearch creates a missing index.
func (e *Engine) Upsert(ctx context.Context, index *search.Index, documents []search.Document) error {
	body := make([]map[string]any, len(documents))
	for i, d := range documents {
		body[i] = d.Values
		if index.Dimensions > 0 {
			body[i] = maps.Clone(d.Values)
			delete(body[i], search.EmbeddingColumn)
			body[i]["_vectors"] = map[string]any{search.EmbeddingColumn: d.Values[search.EmbeddingColumn]}
		}
	}
	route := path(index.Name, "/documents?primaryKey="+url.QueryEscape(index.Key.Column))
	res, err := e.client().JSON(body).Post(ctx, route)

	return answered(res, err, "POST", route)
}

// Delete removes the documents with keys from the index.
func (e *Engine) Delete(ctx context.Context, index *search.Index, keys []any) error {
	route := path(index.Name, "/documents/delete-batch")
	res, err := e.client().JSON(keys).Post(ctx, route)

	return answered(res, err, "POST", route)
}

// Search returns the keys of the documents that match request, best match
// first, or in request's order.
func (e *Engine) Search(ctx context.Context, index *search.Index, request search.Request) (search.Hits, error) {
	body := map[string]any{"q": request.Terms}
	if filter := filters(request.Filters); filter != "" {
		body["filter"] = filter
	}
	if len(request.Orders) > 0 {
		sort := make([]string, len(request.Orders))
		for i, o := range request.Orders {
			sort[i] = o.Column + ":" + direction(o.Desc)
		}
		// Meilisearch breaks ties oldest key first, and Laravel newest.
		if !slices.ContainsFunc(request.Orders, func(o search.Order) bool { return o.Column == index.Key.Column }) {
			sort = append(sort, index.Key.Column+":desc")
		}
		body["sort"] = sort
	}
	if request.Mode != search.TextSearch {
		if err := e.semantic(index, request, body); err != nil {
			return search.Hits{}, err
		}
	}
	// Pages count every match, which offset and limit only estimate.
	if request.Offset%request.Limit == 0 {
		body["page"], body["hitsPerPage"] = request.Offset/request.Limit+1, request.Limit
	} else {
		body["offset"], body["limit"] = request.Offset, request.Limit
	}
	maps.Copy(body, request.Options)

	route := path(index.Name, "/search")
	res, err := e.client().JSON(body).Post(ctx, route)
	if err == nil && res.Status == 404 && code(res) == "index_not_found" {
		return search.Hits{Keys: []string{}}, nil
	}
	if err := answered(res, err, "POST", route); err != nil {
		return search.Hits{}, err
	}

	var found struct {
		Hits               []map[string]jsontext.Value `json:"hits"`
		TotalHits          *int                        `json:"totalHits"`
		EstimatedTotalHits int                         `json:"estimatedTotalHits"`
	}
	raw := map[string]any{}
	if err := json.Unmarshal(res.Body, &found); err != nil {
		return search.Hits{}, fmt.Errorf("search: Meilisearch's answer to `POST %s` isn't a search result: %w", route, err)
	}
	if err := json.Unmarshal(res.Body, &raw); err != nil {
		return search.Hits{}, err
	}
	hits := search.Hits{Keys: make([]string, 0, len(found.Hits)), Total: found.EstimatedTotalHits, Raw: raw}
	if found.TotalHits != nil {
		hits.Total = *found.TotalHits
	}
	for _, hit := range found.Hits {
		hits.Keys = append(hits.Keys, keyText(hit[index.Key.Column]))
	}

	return hits, nil
}

// semantic adds the parameters of a semantic or hybrid search to body: the
// embedder with its semantic ratio, 1 for a semantic search and the semantic
// weight's share for a hybrid one, the terms' embedding when the application
// embeds, and the search's least similarity as a ranking score threshold.
func (e *Engine) semantic(index *search.Index, request search.Request, body map[string]any) error {
	var embedder string
	switch configured := e.settings.Embedder.(type) {
	case config.HuggingFaceEmbedder, config.OpenAIEmbedder:
		embedder = laravelEmbedder
	case config.NamedEmbedder:
		embedder = configured.Name
	}
	if index.Dimensions > 0 {
		embedder = search.EmbeddingColumn
		body["vector"] = request.Vector
	} else if embedder == "" {
		return fmt.Errorf("search: a semantic or hybrid search of index %s needs embeddings; give %s a SearchEmbeddingDimensions method and set laravel.Options.SearchEmbedder, or set MEILISEARCH_EMBEDDING_SOURCE to huggingFace or openAi so search:index sets up an embedder, or MEILISEARCH_EMBEDDER to an embedder in the index's settings", index.Name, index.Model)
	}
	ratio := 1.0
	if request.Mode == search.HybridSearch {
		ratio = request.SemanticWeight / (request.TextWeight + request.SemanticWeight)
	}
	body["hybrid"] = map[string]any{"embedder": embedder, "semanticRatio": ratio}
	if request.MinSimilarity != nil {
		body["rankingScoreThreshold"] = *request.MinSimilarity
	}

	return nil
}

// Flush removes every document from the index. Meilisearch deletes them in
// a task, which fails without harm when the index is missing.
func (e *Engine) Flush(ctx context.Context, index *search.Index) error {
	return e.delete(ctx, path(index.Name, "/documents"))
}

// SyncIndex creates the index when it's missing, with the model's key as
// its primary key, and sends its searchable attributes, heaviest first, and
// its filterable and sortable attributes, each with the key. It moves sort
// to the front of the index's ranking rules, so an order replaces relevance
// rather than breaking its ties. It sends the embedders only when they
// differ, so Meilisearch doesn't embed every document again. It waits for
// the tasks it queues to finish, so a search after it uses the new settings.
func (e *Engine) SyncIndex(ctx context.Context, index *search.Index) error {
	route := path(index.Name, "")
	res, err := e.client().Get(ctx, route)
	if err == nil && res.Status == 404 {
		res, err = e.client().JSON(map[string]any{"uid": index.Name, "primaryKey": index.Key.Column}).Post(ctx, "/indexes")
		if err := answered(res, err, "POST", "/indexes"); err != nil {
			return err
		}
		// The index exists once Meilisearch runs the task that creates it,
		// and its settings come from it.
		if err := e.await(ctx, index, res.Body, "create"); err != nil {
			return err
		}
	} else if err := answered(res, err, "GET", route); err != nil {
		return err
	}

	route = path(index.Name, "/settings")
	res, err = e.client().Get(ctx, route)
	if err := answered(res, err, "GET", route); err != nil {
		return err
	}
	var current struct {
		RankingRules []string                  `json:"rankingRules"`
		Embedders    map[string]map[string]any `json:"embedders"`
	}
	if err := json.Unmarshal(res.Body, &current); err != nil {
		return fmt.Errorf("search: Meilisearch's answer to `GET %s` isn't an index's settings: %w", route, err)
	}

	want := settings(index)
	// Meilisearch ranks by relevance before it sorts, and an order replaces
	// relevance, so sort goes first among the index's ranking rules.
	want["rankingRules"] = append([]string{"sort"}, slices.DeleteFunc(slices.Clone(current.RankingRules), func(rule string) bool { return rule == "sort" })...)
	if changed := changedEmbedders(current.Embedders, desiredEmbedders(index, e.settings.Embedder)); len(changed) > 0 {
		want["embedders"] = changed
	}
	res, err = e.client().JSON(want).Patch(ctx, route)
	if err := answered(res, err, "PATCH", route); err != nil {
		return err
	}

	return e.await(ctx, index, res.Body, "update the settings of")
}

// changedEmbedders returns the embedders of want that differ from the
// index's current ones, and nil for the embedder search:index set up when
// MEILISEARCH_EMBEDDING_SOURCE is no longer set, so it goes.
func changedEmbedders(current, want map[string]map[string]any) map[string]any {
	changed := map[string]any{}
	if _, ok := current[laravelEmbedder]; ok && want[laravelEmbedder] == nil {
		changed[laravelEmbedder] = nil
	}
	for name, embedder := range want {
		for field, value := range embedder {
			// Meilisearch masks the API key it answers with.
			if field == "apiKey" {
				continue
			}
			if have, ok := current[name][field]; !ok || fmt.Sprint(have) != fmt.Sprint(value) {
				changed[name] = embedder
				break
			}
		}
	}

	return changed
}

// await waits for the task whose taskUid answer holds, which does what to
// the index, such as "create", to finish. Another process creating the
// index first counts as created.
func (e *Engine) await(ctx context.Context, index *search.Index, answer []byte, what string) error {
	var enqueued struct {
		TaskUID int `json:"taskUid"`
	}
	if err := json.Unmarshal(answer, &enqueued); err != nil {
		return fmt.Errorf("search: Meilisearch's answer to the request to %s index %s isn't a task: %w", what, index.Name, err)
	}
	route := "/tasks/" + strconv.Itoa(enqueued.TaskUID)
	for {
		res, err := e.client().Get(ctx, route)
		if err := answered(res, err, "GET", route); err != nil {
			return err
		}
		var task struct {
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(res.Body, &task); err != nil {
			return fmt.Errorf("search: Meilisearch's answer to `GET %s` isn't a task: %w", route, err)
		}
		switch task.Status {
		case "succeeded":
			return nil
		case "failed", "canceled":
			if task.Error != nil && task.Error.Code == "index_already_exists" {
				return nil
			}
			message := task.Status
			if task.Error != nil {
				message = task.Error.Message
			}
			return fmt.Errorf("search: Meilisearch didn't %s index %s: %s", what, index.Name, message)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// settings returns the attributes that SyncIndex sets: the
// searchableAttributes, the text fields with the heaviest first; the
// filterableAttributes, the key and the fields tagged filterable; and the
// sortableAttributes, the key and the fields tagged sortable.
func settings(index *search.Index) map[string]any {
	text := index.Text()
	slices.SortStableFunc(text, func(a, b search.Field) int { return b.Weight - a.Weight })
	searchable := make([]string, len(text))
	for i, f := range text {
		searchable[i] = f.Column
	}
	filterable, sortable := []string{index.Key.Column}, []string{index.Key.Column}
	for _, f := range index.Fields {
		if f.Filter && f.Column != index.Key.Column {
			filterable = append(filterable, f.Column)
		}
		if f.Sort && f.Column != index.Key.Column {
			sortable = append(sortable, f.Column)
		}
	}

	return map[string]any{"searchableAttributes": searchable, "filterableAttributes": filterable, "sortableAttributes": sortable}
}

// desiredEmbedders returns the embedders that SyncIndex manages for index:
// a userProvided embedder called embedding when Laravel embeds the model, or
// the embedder that search:index sets up from embedder.
func desiredEmbedders(index *search.Index, embedder config.MeilisearchEmbedder) map[string]map[string]any {
	if index.Dimensions > 0 {
		return map[string]map[string]any{search.EmbeddingColumn: {"source": "userProvided", "dimensions": index.Dimensions}}
	}
	if native := nativeEmbedder(index, embedder); native != nil {
		return map[string]map[string]any{laravelEmbedder: native}
	}

	return nil
}

// laravelEmbedder names the embedder that search:index sets up from a
// [config.HuggingFaceEmbedder] or a [config.OpenAIEmbedder].
const laravelEmbedder = "laravel"

// nativeEmbedder returns the settings of the embedder that search:index sets
// up for index from embedder, or nil when the application sets up its own,
// or has none. Its documentTemplate holds the index's text fields, in
// order, joined with blank lines.
func nativeEmbedder(index *search.Index, embedder config.MeilisearchEmbedder) map[string]any {
	var settings map[string]any
	switch embedder := embedder.(type) {
	case config.HuggingFaceEmbedder:
		settings = map[string]any{"source": "huggingFace", "model": embedder.Model}
	case config.OpenAIEmbedder:
		settings = map[string]any{"source": "openAi", "model": embedder.Model, "apiKey": embedder.APIKey}
	default:
		return nil
	}
	var fields []string
	for _, f := range index.Text() {
		fields = append(fields, "{{doc."+f.Column+"}}")
	}
	settings["documentTemplate"] = strings.Join(fields, "\n\n")

	return settings
}

// DeleteIndex deletes the index called name. Meilisearch accepts the
// deletion of a missing index as a task that fails later, so DeleteIndex
// first asks whether the index exists.
func (e *Engine) DeleteIndex(ctx context.Context, name string) (bool, error) {
	route := path(name, "")
	res, err := e.client().Get(ctx, route)
	if err == nil && res.Status == 404 {
		return false, nil
	}
	if err := answered(res, err, "GET", route); err != nil {
		return false, err
	}

	return true, e.delete(ctx, route)
}

// delete sends a DELETE request to route. Meilisearch deletes in a task,
// and answers 404 for a missing index, which isn't an error.
func (e *Engine) delete(ctx context.Context, route string) error {
	res, err := e.client().Delete(ctx, route)
	if err == nil && res.Status == 404 {
		return nil
	}

	return answered(res, err, "DELETE", route)
}

// filters returns the Meilisearch filter expression that keeps the
// documents passing every filter, or "" without any.
func filters(filters []search.Filter) string {
	conditions := make([]string, len(filters))
	for i, f := range filters {
		if f.Op == search.In || f.Op == search.NotIn {
			list := make([]string, len(f.Values))
			for j, v := range f.Values {
				list[j] = literal(v)
			}
			conditions[i] = fmt.Sprintf("%s %s [%s]", f.Column, strings.ToUpper(f.Op.String()), strings.Join(list, ", "))
			continue
		}
		conditions[i] = f.Column + f.Op.String() + literal(f.Value)
	}

	return strings.Join(conditions, " AND ")
}

var stringEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// literal returns v, as documents hold it, as a Meilisearch filter value:
// a quoted string with its quotes and backslashes escaped, or a number or a
// boolean as itself.
func literal(v any) string {
	switch v := v.(type) {
	case string:
		return `"` + stringEscaper.Replace(v) + `"`
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}

	return fmt.Sprint(v)
}

func direction(desc bool) string {
	if desc {
		return "desc"
	}

	return "asc"
}

// keyText returns a document's key, as Meilisearch's answer holds it, as
// text: a string without its quotes, or a number as written.
func keyText(raw jsontext.Value) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}

	return string(raw)
}

// code returns the code of a Meilisearch error, such as index_not_found.
func code(res *httpclient.Response) string {
	var failure struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(res.Body, &failure)

	return failure.Code
}

// answered returns the error of the request to route, or of Meilisearch's
// answer when it isn't a success.
func answered(res *httpclient.Response, err error, method, route string) error {
	if err != nil {
		return fmt.Errorf("search: couldn't reach Meilisearch for `%s %s`: %w", method, route, err)
	}
	if res.Successful() {
		return nil
	}
	return fmt.Errorf("search: Meilisearch answered `%s %s` with HTTP %d: %s", method, route, res.Status, refusal.Message(res))
}
