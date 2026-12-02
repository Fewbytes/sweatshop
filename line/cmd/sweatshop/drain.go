package main

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"
)

// mustFinishRoutes are the requests shutdown waits for: they run the line's
// checks and may move master, so cutting them off wastes work or strands a
// merge. Every other route is cancelled when shutdown starts.
var mustFinishRoutes = map[string]bool{
	"/v1/attest":      true,
	"/v1/merge":       true,
	"/v1/attest-line": true,
}

// stationHTTPServer is the station API server. Shutdown cancels the context of
// every request outside mustFinishRoutes, because long polls (channel inbox
// --wait, controller and viceroy polls, held-open requests) never finish on
// their own and would otherwise pin Shutdown to its deadline.
type stationHTTPServer struct {
	*http.Server
	shutdownTimeout time.Duration

	// draining is cancelled when Shutdown starts.
	draining context.Context

	mu       sync.Mutex
	inFlight map[*http.Request]string
}

// newStationHTTPServer returns the station API server. It sets no write
// timeout: attest and merge run the line's checks synchronously.
func newStationHTTPServer(addr string, handler http.Handler) *stationHTTPServer {
	draining, startDraining := context.WithCancel(context.Background())
	hs := &stationHTTPServer{shutdownTimeout: stationShutdownTimeout, draining: draining, inFlight: map[*http.Request]string{}}
	hs.Server = &http.Server{Addr: addr, Handler: hs.track(handler), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: stationReadTimeout}
	hs.RegisterOnShutdown(startDraining)
	return hs
}

// track records each request while it runs and ties non-essential ones to
// the draining context.
func (hs *stationHTTPServer) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + r.URL.Path
		key := r
		hs.mu.Lock()
		hs.inFlight[key] = route
		hs.mu.Unlock()
		defer func() {
			hs.mu.Lock()
			delete(hs.inFlight, key)
			hs.mu.Unlock()
		}()
		if !mustFinishRoutes[r.URL.Path] {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(hs.draining, cancel)()
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// inFlightRoutes lists the routes still running, sorted, for the shutdown log.
func (hs *stationHTTPServer) inFlightRoutes() []string {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	routes := make([]string, 0, len(hs.inFlight))
	for _, route := range hs.inFlight {
		routes = append(routes, route)
	}
	slices.Sort(routes)
	return routes
}
