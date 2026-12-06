package view_test

import (
	"html"
	"html/template"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/date"
	"go.laravel.com/laraveltest"
	"go.laravel.com/numeric"
	"go.laravel.com/view"
)

type status string

type author struct {
	Name string
}

type order struct {
	Number int
	Status status
	Total  float64
	Author *author
	PaidAt *time.Time
}

func render(t *testing.T, debug bool, source string, data any) (string, error) {
	t.Helper()
	cfg := laraveltest.Config()
	cfg.App.Debug = debug
	client := laraveltest.New(t, laravel.Options{
		Config: cfg,
		Views:  fstest.MapFS{"page.html": {Data: []byte(source)}},
	})

	html, err := view.Render(client.Context(), "page", data)

	return string(html), err
}

func TestFormattingFunctions(t *testing.T) {
	createdAt := time.Date(2026, 10, 5, 2, 30, 0, 0, time.UTC)
	tests := []struct {
		name, source string
		data         any
		want         string
	}{
		{"upper of a named string", `{{upper .}}`, status("paid"), "PAID"},
		{"lower", `{{. | lower}}`, "PAID", "paid"},
		{"title", `{{title .}}`, "a nice title", "A Nice Title"},
		{"date in its default layout", `{{date .}}`, createdAt, "October 5, 2026"},
		{"date in a layout", `{{. | date "Jan 2, 15:04"}}`, createdAt, "Oct 5, 02:30"},
		{"date in a location", `{{date "Jan 2, 15:04" "America/Chicago" .}}`, createdAt, "Oct 4, 21:30"},
		{"date of a nil time", `[{{date .}}]`, (*time.Time)(nil), "[]"},
		{"date of a time's pointer", `{{date .}}`, &createdAt, "October 5, 2026"},
		{"forHumans", `{{forHumans .}}`, time.Now().Add(-3*time.Minute - time.Second), "3 minutes ago"},
		{"date of a calendar date", `{{date .}}`, date.Of(createdAt), "October 5, 2026"},
		{"date of a nil calendar date", `[{{date .}}]`, (*date.Date)(nil), "[]"},
		{"date of a zero calendar date", `[{{date "2006-01-02" .}}]`, date.Date{}, "[]"},
		{"date of a zero calendar date pointer", `[{{date "2006-01-02" .}}]`, &date.Date{}, "[]"},
		{"date of a zero time", `[{{date "2006-01-02" .}}]`, time.Time{}, "[]"},
		{"date of a zero time pointer", `[{{date "2006-01-02" .}}]`, &time.Time{}, "[]"},
		{"forHumans of a calendar date", `{{forHumans .}}`, date.Of(time.Now().UTC().AddDate(0, 0, 3)), "in 3 days"},
		{"forHumans of a zero calendar date", `[{{forHumans .}}]`, date.Date{}, "[]"},
		{"forHumans of a zero time", `[{{forHumans .}}]`, time.Time{}, "[]"},
		{"compactForHumans of a zero calendar date", `[{{compactForHumans .}}]`, date.Date{}, "[]"},
		{"default replaces an empty string", `{{. | default "Untitled"}}`, "", "Untitled"},
		{"default replaces zero", `{{default "none" .}}`, 0, "none"},
		{"default keeps a value", `{{. | default "Untitled"}}`, "Hello", "Hello"},
		{"default replaces a zero time", `{{default "never" .}}`, time.Time{}, "never"},
		{"default replaces a zero calendar date", `{{default "TBD" .}}`, date.Date{}, "TBD"},
		{"round to a whole number", `{{round .}}`, 2.5, "3"},
		{"round away from zero", `{{. | round 1}}`, -2.25, "-2.3"},
		{"round an integer", `{{round 2 .}}`, 7, "7"},
		{"round drops the sign of what rounds to zero", `{{round .}}`, -0.4, "0"},
		{"round drops the sign of what rounds to zero with decimals", `{{round 1 .}}`, -0.04, "0"},
	}
	for _, test := range tests {
		got, err := render(t, false, test.source, test.data)
		if err != nil || got != test.want {
			t.Errorf("%s: %s rendered %q, %v, want %q", test.name, test.source, got, err, test.want)
		}
	}
}

func TestNowReadsTheApplicationsClock(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Views: fstest.MapFS{"page.html": {Data: []byte(`{{date "2006-01" now}} · {{forHumans now}}`)}},
	}).TravelTo(time.Date(2031, 7, 4, 12, 0, 0, 0, time.UTC))

	html, err := view.Render(client.Context(), "page", nil)
	if want := "2031-07 · just now"; err != nil || string(html) != want {
		t.Errorf("rendered %q, %v, want %q", html, err, want)
	}
}

func TestCompactForHumansRendersTimestampsAndCalendarDates(t *testing.T) {
	now := time.Date(2026, 10, 5, 18, 0, 0, 0, time.UTC)
	due := date.Of(now.AddDate(0, 0, 15))
	client := laraveltest.New(t, laravel.Options{
		Views: fstest.MapFS{"page.html": {Data: []byte(`{{compactForHumans .Posted}} · {{compactForHumans .Due}} · {{compactForHumans .Today}} · [{{compactForHumans .Missing}}]`)}},
	}).TravelTo(now)

	html, err := view.Render(client.Context(), "page", map[string]any{
		"Posted":  now.Add(-4*time.Minute - 30*time.Second),
		"Due":     &due,
		"Today":   date.Of(now),
		"Missing": (*date.Date)(nil),
	})
	if want := "4m ago · in 2w · today · []"; err != nil || string(html) != want {
		t.Errorf("rendered %q, %v, want %q", html, err, want)
	}
}

func TestListFunctions(t *testing.T) {
	ada, grace := &author{"Ada"}, &author{"Grace"}
	paidAt := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	orders := []order{
		{Number: 1, Status: "paid", Total: 10.5, Author: grace, PaidAt: &paidAt},
		{Number: 2, Status: "open", Total: 4, Author: ada},
		{Number: 3, Status: "paid", Total: 1.25},
	}
	tests := []struct {
		name, source string
		data         any
		want         string
	}{
		{"list", `{{range list "UTC" "America/Chicago" .}}[{{.}}]{{end}}`, "Europe/Paris", "[UTC][America/Chicago][Europe/Paris]"},
		{"join", `{{. | join ", "}}`, []int{1, 2, 3}, "1, 2, 3"},
		{"join a nil list", `[{{join ", " .}}]`, []string(nil), "[]"},
		{"first", `{{first .}}`, []string{"a", "b"}, "a"},
		{"last", `{{last .}}`, []string{"a", "b"}, "b"},
		{"first of an empty list", `{{with first .}}{{.}}{{else}}none{{end}}`, []string{}, "none"},
		{"sort numbers as numbers", `{{sort . | join " "}}`, []int{10, 9, 100}, "9 10 100"},
		{"sort by a field, nil first", `{{range sort "Author.Name" .}}{{.Number}}{{end}}`, orders, "321"},
		{"sort keeps equal items in order", `{{range sort "Status" .}}{{.Number}}{{end}}`, orders, "213"},
		{"sort keeps the list's type", `{{range sort "Total" .}}{{.Status}} {{end}}`, orders, "paid open paid "},
		{"reverse", `{{reverse . | join ""}}`, []string{"a", "b", "c"}, "cba"},
		{"unique", `{{unique . | join ""}}`, []string{"a", "b", "a", "c", "b"}, "abc"},
		{"pluck through a nil pointer", `{{pluck "Author.Name" . | join ","}}`, orders, "Grace,Ada,"},
		{"pluck a promoted field", `{{pluck "Name" . | join ","}}`, []struct{ *author }{{ada}, {}, {grace}}, "Ada,,Grace"},
		{"pluck from maps", `{{pluck "name" . | join ","}}`, []map[string]any{{"name": "a"}, {"name": "b"}}, "a,b"},
		{"groupBy in order of first appearance", `{{range groupBy "Status" .}}{{.Key}}:{{len .Items}} {{end}}`, orders, "paid:2 open:1 "},
		{"groupBy keeps the items", `{{range groupBy "Status" .}}{{range .Items}}{{.Number}}{{end}} {{end}}`, orders, "13 2 "},
		{"batch", `{{range batch 2 .}}[{{join "" .}}]{{end}}`, []string{"a", "b", "c", "d", "e"}, "[ab][cd][e]"},
		{"sum integers", `{{sum .}}`, []int{1, 2, 3}, "6"},
		{"sum a field of floats", `{{sum "Total" .}}`, orders, "15.75"},
		{"sum an empty list", `{{sum .}}`, []float64{}, "0"},
		{"min", `{{min .}}`, []int{3, -1, 2}, "-1"},
		{"max of a field", `{{max "Number" .}}`, orders, "3"},
		{"min skips nil", `{{min "PaidAt" . | date}}`, orders, "January 2, 2026"},
		{"max of an empty list", `{{with max .}}{{.}}{{else}}none{{end}}`, []int{}, "none"},
		{"seq to a last number", `{{seq 3 | join ","}}`, nil, "1,2,3"},
		{"seq from a first number", `{{seq 2 4 | join ","}}`, nil, "2,3,4"},
		{"seq with a step", `{{seq 10 -5 0 | join ","}}`, nil, "10,5,0"},
	}
	for _, test := range tests {
		got, err := render(t, false, test.source, test.data)
		if err != nil || got != test.want {
			t.Errorf("%s: %s rendered %q, %v, want %q", test.name, test.source, got, err, test.want)
		}
	}
}

type invoice struct {
	Number  string
	Total   numeric.Decimal
	TaxRate numeric.Decimal
	Tip     *numeric.Decimal
}

func TestFunctionsWorkWithDecimals(t *testing.T) {
	d := numeric.MustParse
	tip := d("2.50")
	invoices := []invoice{
		{Number: "A", Total: d("10.10"), TaxRate: d("8.25"), Tip: &tip},
		{Number: "B", Total: d("9.75"), TaxRate: d("20")},
		{Number: "C", Total: d("100.20"), TaxRate: d("8.250")},
	}
	tests := []struct {
		name, source string
		data         any
		want         string
	}{
		{"sum adds exactly", `{{sum "Total" .}}`, invoices, "120.05"},
		{"sum skips nil", `{{sum "Tip" .}}`, invoices, "2.50"},
		{"sum of decimals and integers", `{{sum .}}`, []any{d("0.10"), 2, d("0.20")}, "2.30"},
		{"sum of no decimals is a decimal", `{{printf "%T %v" (sum "Total" .) (sum "Total" .)}}`, []invoice{}, "numeric.Decimal 0"},
		{"sum of no decimal pointers is a decimal", `{{printf "%T" (sum "Tip" .)}}`, []*invoice{}, "numeric.Decimal"},
		{"min compares numbers, not text", `{{min "Total" .}}`, invoices, "9.75"},
		{"max", `{{max "Total" .}}`, invoices, "100.20"},
		{"sort by a decimal", `{{range sort "Total" .}}{{.Number}}{{end}}`, invoices, "BAC"},
		{"sort decimals and integers", `{{sort . | join " "}}`, []any{d("10.5"), 9, d("9.25")}, "9 9.25 10.5"},
		{"unique ignores the scale", `{{pluck "TaxRate" . | unique | join " "}}`, invoices, "8.25 20"},
		{"groupBy ignores the scale", `{{range groupBy "TaxRate" .}}{{.Key}}:{{len .Items}} {{end}}`, invoices, "8.25:2 20:1 "},
		{"round half away from zero, exactly", `{{round 2 .}}`, d("1.005"), "1.01"},
		{"round a sum", `{{sum "Total" . | round 1}}`, invoices, "120.1"},
		{"round to a whole number", `{{round .}}`, d("-2.5"), "-3"},
		{"default replaces zero", `{{default "none" .}}`, numeric.Decimal{}, "none"},
		{"default keeps a value", `{{default "none" .}}`, d("0.01"), "0.01"},
	}
	for _, test := range tests {
		got, err := render(t, false, test.source, test.data)
		if err != nil || got != test.want {
			t.Errorf("%s: %s rendered %q, %v, want %q", test.name, test.source, got, err, test.want)
		}
	}
}

func TestListFunctionsExplainMistakes(t *testing.T) {
	tests := []struct {
		name, source string
		data         any
		want         string
	}{
		{"sort of mixed values", `{{sort .}}`, []any{1, "a"}, "can't be compared"},
		{"a field that doesn't exist", `{{pluck "Nope" .}}`, []author{{"Ada"}}, "view_test.author has no exported field Nope"},
		{"a list that isn't one", `{{first .}}`, "text", "a list is needed, not string"},
		{"seq with no step", `{{seq 1 0 5}}`, nil, "seq's step can't be 0"},
		{"date of text", `{{date .}}`, "2026-10-05", "a time.Time or date.Date is needed, not string"},
		{"sum of a decimal and a float", `{{sum .}}`, []any{numeric.MustParse("1.5"), 0.25}, "sum can't add a float to a numeric.Decimal exactly"},
	}
	for _, test := range tests {
		_, err := render(t, false, test.source, test.data)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %s failed with %v, want %q", test.name, test.source, err, test.want)
		}
	}
}

func TestDumpShowsOnlyInDebugMode(t *testing.T) {
	data := author{Name: `<b>Ada</b>`}

	got, err := render(t, true, `{{dump .}}`, data)
	if want := "<pre class=\"dump\">view_test.author{\n  Name: &#34;&lt;b&gt;Ada&lt;/b&gt;&#34;,\n}</pre>"; err != nil || got != want {
		t.Errorf("in debug mode, dump rendered %q, %v, want %q", got, err, want)
	}

	notes := "Pays by ACH"
	paidAt := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	type client struct {
		Name    string
		Notes   *string
		Phone   *string
		PaidAt  *time.Time
		Balance numeric.Decimal
		Tags    map[string]*string
		Next    *client
	}
	ada := &client{Name: "Ada", Notes: &notes, PaidAt: &paidAt, Balance: numeric.MustParse("12.50"), Tags: map[string]*string{"vip": &notes}}
	ada.Next = ada
	got, err = render(t, true, `{{dump .}}`, []*client{ada})
	got = html.UnescapeString(got)
	want := `<pre class="dump">[]*view_test.client{
  &view_test.client{
    Name: "Ada",
    Notes: &"Pays by ACH",
    Phone: (*string)(nil),
    PaidAt: &time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC),
    Balance: numeric.MustParse("12.50"),
    Tags: map[string]*string{
      "vip": &"Pays by ACH",
    },
    Next: (*view_test.client)(0x`
	if err != nil || !strings.Contains(got, want) {
		t.Errorf("dump of pointers rendered %q, %v, want it to contain %q", got, err, want)
	}

	got, err = render(t, false, `[{{dump .}}]`, data)
	if err != nil || got != "[]" {
		t.Errorf("outside debug mode, dump rendered %q, %v, want nothing", got, err)
	}
}

func TestExists(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Views: fstest.MapFS{"plans/pro.html": {Data: []byte(`Pro`)}},
	})

	if !view.Exists(client.Context(), "plans.pro") {
		t.Error("plans.pro doesn't exist")
	}
	if view.Exists(client.Context(), "plans.free") {
		t.Error("plans.free exists")
	}
	if !view.Exists(client.Context(), "mail::button") {
		t.Error("mail's button doesn't exist")
	}
}

func TestMergeEscapesValuesForTheirAttribute(t *testing.T) {
	tests := []struct {
		name            string
		attrs, defaults map[string]any
		want            string
	}{
		{"class and style add to the defaults", map[string]any{"class": "mr-2", "style": "color: red"}, map[string]any{"class": "btn", "style": "display: flex;", "type": "button"}, `class="btn mr-2" style="display: flex; color: red" type="button"`},
		{"the templates guide's button", map[string]any{"type": "submit", "class": "mr-2", "data-order": 42, "disabled": true}, map[string]any{"type": "button", "class": "btn"}, `class="btn mr-2" data-order="42" disabled type="submit"`},
		{"true and false", map[string]any{"disabled": true, "hidden": false}, nil, `disabled`},
		{"text", map[string]any{"title": `"><script>`}, nil, `title="&#34;&gt;&lt;script&gt;"`},
		{"a web URL", map[string]any{"href": "https://example.com/?a=1&b=2"}, nil, `href="https://example.com/?a=1&amp;b=2"`},
		{"a relative URL", map[string]any{"href": "/orders/42"}, nil, `href="/orders/42"`},
		{"a script URL", map[string]any{"href": "javascript:alert(document.cookie)"}, nil, `href="#ZgotmplZ"`},
		{"a script URL in a default", nil, map[string]any{"src": " JavaScript:alert(1)"}, `src="#ZgotmplZ"`},
		{"a script URL in a form action", map[string]any{"formaction": "javascript:alert(1)"}, nil, `formaction="#ZgotmplZ"`},
		{"a script URL in an xlink:href", map[string]any{"xlink:href": "javascript:alert(1)"}, nil, `xlink:href="#ZgotmplZ"`},
		{"a script URL in a data URL attribute", map[string]any{"data-url": "javascript:alert(1)"}, nil, `data-url="#ZgotmplZ"`},
		{"a script URL in a srcset", map[string]any{"srcset": "javascript:alert(1) 2x, /a.png 1x"}, nil, `srcset="#ZgotmplZ, /a.png 1x"`},
		{"a URL in another scheme", map[string]any{"href": "tel:+15550100"}, nil, `href="#ZgotmplZ"`},
		{"a trusted URL", map[string]any{"href": template.URL("tel:+15550100")}, nil, `href="tel:&#43;15550100"`},
		{"an event handler", map[string]any{"onclick": "alert(1)"}, nil, `onclick="&#34;alert(1)&#34;"`},
		{"a trusted event handler", map[string]any{"onclick": template.JS("save()")}, nil, `onclick="save()"`},
		{"a style that breaks out", map[string]any{"style": "background: url(javascript:alert(1))"}, nil, `style="ZgotmplZ"`},
		{"a style that breaks out after a default", map[string]any{"style": "x: expression(alert(1))"}, map[string]any{"style": "color: red"}, `style="color: red; ZgotmplZ"`},
		{"styles with several declarations", map[string]any{"style": "color: red; margin: 0;"}, map[string]any{"style": "display: flex; gap: 1rem"}, `style="display: flex; gap: 1rem; color: red; margin: 0"`},
		{"a declaration that breaks out", map[string]any{"style": `color: red; content: "a;b"`}, nil, `style="color: red; ZgotmplZ; ZgotmplZ"`},
		{"a trusted style", map[string]any{"style": template.CSS("background: url(/a.png)")}, nil, `style="background: url(/a.png)"`},
	}
	for _, test := range tests {
		got, err := render(t, false, `<a {{merge .attrs .defaults}}>`, map[string]any{"attrs": test.attrs, "defaults": test.defaults})
		if want := "<a " + test.want + ">"; err != nil || got != want {
			t.Errorf("%s: got %s, %v, want %s", test.name, got, err, want)
		}
	}
}

func TestMergeRejectsInvalidAttributeNames(t *testing.T) {
	for _, name := range []string{"", "title onclick", `x="y"`, "a=b", "a>b", "a/b", "a'b", "a<b", "a\x00b", "a\tb"} {
		_, err := render(t, false, `<a {{merge .attrs nil}}>`, map[string]any{"attrs": map[string]any{name: "x"}})
		if err == nil || !strings.Contains(err.Error(), "isn't a valid attribute name") {
			t.Errorf("merge of an attribute named %q failed with %v, want an invalid name error", name, err)
		}
	}
}
