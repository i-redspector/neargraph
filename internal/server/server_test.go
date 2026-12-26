package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/i-redspector/neargraph"
)

func start(t *testing.T) *httptest.Server {
	db, err := neargraph.Open(t.TempDir(), &neargraph.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(New(db, true))
	t.Cleanup(func() {
		s.Close()
		db.Close()
	})
	return s
}

func call(t *testing.T, method, url, body string, change ...func(*http.Request)) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for _, f := range change {
		f(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if !json.Valid(b) {
		t.Errorf("%s %s: answer is not JSON: %s", method, url, b)
	}
	return res.StatusCode, strings.TrimSpace(string(b))
}

func TestServer(t *testing.T) {
	url := start(t).URL
	for _, c := range []struct {
		method, path, body string
		code               int
		answer             string // must be part of it
	}{
		{"GET", "/collections", "", 200, `{"collections":[]}`},
		{"PUT", "/collections/docs", `{"dim": 2, "metric": "l2", "fields": {"lang": "string", "year": "number"}}`, 200, `"m":16`},
		{"PUT", "/collections/docs", `{"dim": 2}`, 409, "exists"},
		{"PUT", "/collections/..%2Fx", `{"dim": 2}`, 400, "name"},
		{"PUT", "/collections/x", `{"dim": 0}`, 400, "dim"},
		{"PUT", "/collections/x", `{"dim": 2, "size": 3}`, 400, "size"},
		{"POST", "/collections/docs/points", `{"points": [
			{"id": "a", "vector": [0, 0], "data": {"lang": "en", "year": 2020}},
			{"id": "b/c", "vector": [3, 4], "data": {"lang": "de", "year": 2024}},
			{"id": "c", "vector": [0, 1]}]}`, 200, `{"stored":3}`},
		{"POST", "/collections/docs/points", `{"points": [{"id": "d", "vector": [0]}]}`, 400, "1 elements"},
		{"POST", "/collections/docs/points", `{"points": [{"id": "d", "vector": [0, 1e39]}]}`, 400, "error"},
		{"POST", "/collections/docs/points", `{"points": [{"id": "d", "vector": [0, 1], "data": {"year": "x"}}]}`, 400, "year"},
		{"POST", "/collections/docs/points", `{"points": []} x`, 400, "error"},
		{"POST", "/collections/none/points", `{"points": []}`, 404, "no such collection"},
		{"GET", "/collections/docs/points/b%2Fc", "", 200, `{"id":"b/c","vector":[3,4],"data":{"lang":"de","year":2024}}`},
		{"GET", "/collections/docs/points/x", "", 404, "no such point"},
		{"POST", "/collections/docs/search", `{"vector": [0, 0], "k": 2}`, 200, `{"hits":[{"id":"a","distance":0,"data":{"lang":"en","year":2020}},{"id":"c","distance":1}]`},
		{"POST", "/collections/docs/search", `{"vector": [0, 0], "filter": {"year": {"gt": 2020}, "lang": {"in": ["de", "fr"]}}}`, 200, `{"hits":[{"id":"b/c","distance":5,`},
		{"POST", "/collections/docs/search", `{"vector": [0, 0], "filter": {"lang": "xx"}}`, 200, `{"hits":[],`},
		{"POST", "/collections/docs/search", `{"vector": [0, 0], "filter": {"color": "red"}}`, 400, "color"},
		{"POST", "/collections/docs/search", `{"vector": [0, 0], "filter": {"lang": {"like": "x"}}}`, 400, "like"},
		{"DELETE", "/collections/docs/points/a", "", 200, `{}`},
		{"POST", "/collections/docs/delete", `{"ids": ["c", "zzz"]}`, 200, `{}`},
		{"GET", "/collections/docs", "", 200, `"points":1,"dead":2`},
		{"DELETE", "/collections/docs", "", 200, `{}`},
		{"GET", "/collections/docs", "", 404, "no such collection"},
		{"DELETE", "/collections/docs", "", 404, "no such collection"},
	} {
		code, answer := call(t, c.method, url+c.path, c.body)
		if code != c.code || !strings.Contains(answer, c.answer) {
			t.Errorf("%s %s %s: got %d %s, want %d %s", c.method, c.path, c.body, code, answer, c.code, c.answer)
		}
	}
}

func TestForeignPages(t *testing.T) {
	url := start(t).URL
	for name, c := range map[string]struct {
		change func(*http.Request)
		code   int
	}{
		"plain":       {func(r *http.Request) {}, 200},
		"localhost":   {func(r *http.Request) { r.Host = "localhost:80" }, 200},
		"ipv6":        {func(r *http.Request) { r.Host = "[::1]:80" }, 200},
		"rebinding":   {func(r *http.Request) { r.Host = "evil.example:80" }, 403},
		"other site":  {func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, 403},
		"origin":      {func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, 403},
		"simple form": {func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, 415},
	} {
		call(t, "DELETE", url+"/collections/x", "")
		if code, answer := call(t, "PUT", url+"/collections/x", `{"dim": 3}`, c.change); code != c.code {
			t.Errorf("%s: got %d %s, want %d", name, code, answer, c.code)
		}
	}
}

func TestTooLarge(t *testing.T) {
	url := start(t).URL
	call(t, "PUT", url+"/collections/x", `{"dim": 3}`)
	body := `{"points": [{"id": "` + strings.Repeat("x", maxBody) + `"}]}`
	if code, answer := call(t, "POST", url+"/collections/x/points", body); code != http.StatusRequestEntityTooLarge {
		t.Error(code, answer)
	}
}
