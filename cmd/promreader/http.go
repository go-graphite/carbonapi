package main

import (
	"net/http"

	"github.com/go-graphite/carbonapi/promapi"
	"github.com/gorilla/handlers"
)

func readerHandler(api *promapi.API, prefix string) http.Handler {
	mux := http.NewServeMux()
	api.RegisterQueries(mux, prefix)
	api.RegisterDiscovery(mux, prefix)
	api.RegisterControl(mux, prefix)
	mux.HandleFunc("GET "+prefix+"/ready", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return handlers.ProxyHeaders(mux)
}
