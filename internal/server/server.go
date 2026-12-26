// Package server offers a database over HTTP with JSON.
package server

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"

	"github.com/i-redspector/neargraph"
)

// maxBody is the largest request, about 10000 vectors with 768 elements.
const maxBody = 64 << 20

type server struct {
	db *neargraph.DB
}

// New returns a handler for db. If local is set, it answers only requests that
// are for this machine by name. Otherwise a web page could use a domain that
// points to 127.0.0.1 to get to the data (DNS rebinding).
func New(db *neargraph.DB, local bool) http.Handler {
	s := &server{db}
	mux := http.NewServeMux()
	handle := func(pattern string, f func(r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			res, err := f(r)
			if err != nil {
				reply(w, status(err), map[string]string{"error": err.Error()})
				return
			}
			reply(w, http.StatusOK, res)
		})
	}
	handle("GET /collections", s.list)
	handle("PUT /collections/{name}", s.create)
	handle("GET /collections/{name}", s.info)
	handle("DELETE /collections/{name}", s.drop)
	handle("POST /collections/{name}/points", s.upsert)
	handle("GET /collections/{name}/points/{id...}", s.get)
	handle("DELETE /collections/{name}/points/{id...}", s.remove)
	handle("POST /collections/{name}/delete", s.removeMany)
	handle("POST /collections/{name}/search", s.search)

	// Web pages from elsewhere must not change anything either.
	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusForbidden, map[string]string{"error": "requests from other web pages are not allowed"})
	}))
	h := protection.Handler(mux)
	if !local {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLocal(r.Host) {
			reply(w, http.StatusForbidden, map[string]string{"error": "this server is only for localhost"})
			return
		}
		h.ServeHTTP(w, r)
	})
}

func isLocal(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

func reply(w http.ResponseWriter, code int, body any) {
	b, err := json.Marshal(body)
	if err != nil {
		slog.Error("reply", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	w.Write(append(b, '\n'))
}

var (
	errType     = errors.New("Content-Type must be application/json")
	errNotFound = errors.New("no such point")
)

func status(err error) int {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, neargraph.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, neargraph.ErrNotFound), errors.Is(err, errNotFound):
		return http.StatusNotFound
	case errors.Is(err, neargraph.ErrExists):
		return http.StatusConflict
	case errors.Is(err, errType):
		return http.StatusUnsupportedMediaType
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, neargraph.ErrClosed):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

type badRequest struct{ error }

func (badRequest) Is(target error) bool { return target == neargraph.ErrInvalid }
func (b badRequest) Unwrap() error      { return b.error }

func body(r *http.Request, v any) error {
	if t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || t != "application/json" {
		return errType
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	err := d.Decode(v)
	if err == nil {
		if _, err = d.Token(); err == io.EOF {
			return nil
		}
		err = errors.New("more than one value in the body")
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return err
	}
	return badRequest{err}
}

type info struct {
	Name   string           `json:"name"`
	Config neargraph.Config `json:"config"`
	Stats  neargraph.Stats  `json:"stats"`
	Error  string           `json:"error,omitempty"`
}

func describe(c *neargraph.Collection) (info, error) {
	stats, err := c.Stats()
	i := info{Name: c.Name(), Config: c.Config(), Stats: stats}
	if e := c.Err(); e != nil {
		i.Error = e.Error()
	}
	return i, err
}

func (s *server) list(r *http.Request) (any, error) {
	list := []info{}
	for _, c := range s.db.Collections() {
		if i, err := describe(c); err == nil {
			list = append(list, i)
		}
	}
	return map[string]any{"collections": list}, nil
}

func (s *server) create(r *http.Request) (any, error) {
	var cfg neargraph.Config
	if err := body(r, &cfg); err != nil {
		return nil, err
	}
	c, err := s.db.Create(r.PathValue("name"), cfg)
	if err != nil {
		return nil, err
	}
	return describe(c)
}

func (s *server) info(r *http.Request) (any, error) {
	c, err := s.db.Collection(r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	return describe(c)
}

func (s *server) drop(r *http.Request) (any, error) {
	return struct{}{}, s.db.Drop(r.PathValue("name"))
}

func (s *server) upsert(r *http.Request) (any, error) {
	c, err := s.db.Collection(r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	var req struct {
		Points []neargraph.Point `json:"points"`
	}
	if err := body(r, &req); err != nil {
		return nil, err
	}
	return map[string]int{"stored": len(req.Points)}, c.Upsert(req.Points...)
}

func (s *server) get(r *http.Request) (any, error) {
	c, err := s.db.Collection(r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	p, ok, err := c.Get(r.PathValue("id"))
	if err == nil && !ok {
		err = errNotFound
	}
	return p, err
}

func (s *server) remove(r *http.Request) (any, error) {
	c, err := s.db.Collection(r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	return struct{}{}, c.Delete(r.PathValue("id"))
}

func (s *server) removeMany(r *http.Request) (any, error) {
	c, err := s.db.Collection(r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := body(r, &req); err != nil {
		return nil, err
	}
	return struct{}{}, c.Delete(req.IDs...)
}

func (s *server) search(r *http.Request) (any, error) {
	c, err := s.db.Collection(r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	var q neargraph.Query
	if err := body(r, &q); err != nil {
		return nil, err
	}
	hits, plan, err := c.Explain(q)
	return map[string]any{"hits": hits, "plan": plan}, err
}
